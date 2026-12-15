package openairesponses_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/openairesponses"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// Invariant (fix-steering-tool-adjacency, #1102 follow-up): an AfterMessage
// steering overlay anchored to an assistant tool-call message must be projected
// AFTER the contiguous tool-result messages answering that call, never between
// the call and its result. Chat-family, Anthropic-messages and strict Responses
// upstreams reject a split pair, and this test drives the strict-Responses wire
// shape (function_call immediately followed by function_call_output) through the
// real ParamsForCall projection.
//
// #1102 kept the inverted order as a characterization while production anchors
// observed were StablePrefix / terminal-user only. Projection now owns the
// invariant for every anchor a pkg/aipsdk/steering producer may store.
func TestSteeringAnchoredToToolCallNeverSplitsCallFromResult(t *testing.T) {
	t.Parallel()
	assistantMsg := aipapi.Message{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartJSON, ToolCallID: "c1", ToolName: "w", Content: []byte(`{"type":"function_call","call_id":"c1","name":"w","arguments":"{}"}`)}}}
	call := aipapi.Call{
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "go"}}},
			{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "c1", Name: "w", Arguments: string(assistantMsg.Parts[0].Content)}},
			{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "c1", Output: `"ok"`, RawOutput: true}},
		},
		Tools: []aipapi.ToolDef{{Name: "w", Parameters: []byte(`{}`)}},
	}
	aipapi.SetMessageEnvelopes(call.Items[1:2], assistantMsg, aipapi.MessageOriginMessages)
	anchorID, err := conversationprojection.MessageIdentityOf(assistantMsg)
	if err != nil {
		t.Fatalf("anchor identity: %v", err)
	}
	snap := conversationprojection.Snapshot{
		StateRevision: 1,
		Steering: []conversationprojection.Overlay{
			{
				OverlayID:   "tool-adjacency-probe",
				Active:      true,
				Revision:    1,
				SlotOrdinal: 1,
				Placement: conversationprojection.Placement{
					Kind:   conversationprojection.PlacementAfterMessage,
					Anchor: &conversationprojection.MessageAnchor{Identity: anchorID, Occurrence: 1},
				},
				AnchorMissingPolicy: conversationprojection.AnchorFailClosed,
				Message:             conversationprojection.OverlayMessage{Role: aipapi.RoleDeveloper, Text: "tool-adjacency-steering"},
			},
		},
	}
	projected, _, err := conversationprojection.Project(call, snap)
	if err != nil {
		t.Fatalf("project: %v", err)
	}
	// The tool result stays adjacent to its call (index 2) and steering lands after it.
	// Projection emits item authority; the wire assertions below are the oracle.
	if len(projected.Items) != 4 {
		t.Fatalf("projected items=%d, want 4", len(projected.Items))
	}
	if projected.Items[2].Kind != aipapi.ItemKindToolResult || projected.Items[2].ToolResult == nil || projected.Items[2].ToolResult.CallID != "c1" {
		t.Fatalf("tool result must immediately follow its call: %+v", projected.Items)
	}
	if projected.Items[3].Kind != aipapi.ItemKindMessage || projected.Items[3].Role != aipapi.RoleDeveloper {
		t.Fatalf("steering must land after the tool result: %+v", projected.Items)
	}
	// And the wire must reflect it: user, function_call, function_call_output, trapped.
	params, err := backend.ParamsForCall(&projected, routing.AttemptCandidate{Primary: routing.Primary{Model: "m"}})
	if err != nil {
		t.Fatalf("ParamsForCall: %v", err)
	}
	items := params.Input.OfInputItemList
	if len(items) != 4 {
		t.Fatalf("input items=%d, want 4 (user, call, output, trapped)", len(items))
	}
	if items[1].OfFunctionCall == nil || items[2].OfFunctionCallOutput == nil {
		t.Fatalf("function_call and its output must stay adjacent on the wire")
	}
	if items[3].OfFunctionCall != nil || items[3].OfFunctionCallOutput != nil {
		t.Fatalf("steering must never occupy a call/output slot, got %+v", items[3])
	}
	if items[3].OfMessage == nil || string(items[3].OfMessage.Role) != "developer" {
		t.Fatalf("trailing item must be the trapped developer steering, got %+v", items[3])
	}
}
