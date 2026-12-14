package geminigenerate_test

import (
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/geminigenerate"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestStreamParamsForCall_textOnly(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		ID:    "t1",
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}}}},
	}
	cand := routing.AttemptCandidate{
		Primary: routing.Primary{Backend: "gemini", Model: "gemini-2.0-flash"},
	}
	sp, err := geminigenerate.StreamParamsForCall(&call, cand)
	if err != nil {
		t.Fatal(err)
	}
	if sp.Model != "gemini-2.0-flash" {
		t.Fatalf("model: %s", sp.Model)
	}
	if len(sp.Contents) != 1 || sp.Contents[0].Parts[0].Text != "hello" {
		t.Fatalf("contents: %+v", sp.Contents)
	}
}

func TestStreamParamsForCall_validateRejectsInvalidCall(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{ID: "bad", Items: nil}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.0-flash"}}
	_, err := geminigenerate.StreamParamsForCall(&call, cand)
	if err == nil {
		t.Fatal("expected validation error")
	}
}

func TestStreamParamsForCall_modelFromExtensions(t *testing.T) {
	t.Parallel()
	rawModel, _ := json.Marshal("gemini-2.0-flash")
	call := aipapi.Call{
		ID:         "t2",
		Items:      []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "x"}}}},
		Extensions: map[string]json.RawMessage{"gemini.model": rawModel},
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Backend: "gemini"}}
	sp, err := geminigenerate.StreamParamsForCall(&call, cand)
	if err != nil {
		t.Fatal(err)
	}
	if sp.Model != "gemini-2.0-flash" {
		t.Fatalf("model: %s", sp.Model)
	}
}

func TestStreamParamsForCall_systemInstruction(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		ID: "t3",
		Instructions: []aipapi.Message{{
			Role:  aipapi.RoleUser,
			Parts: []aipapi.Part{aipapi.TextPart("Be brief.")},
		}},
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}},
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.0-flash"}}
	sp, err := geminigenerate.StreamParamsForCall(&call, cand)
	if err != nil {
		t.Fatal(err)
	}
	if sp.Config.SystemInstruction == nil || sp.Config.SystemInstruction.Parts[0].Text != "Be brief." {
		t.Fatalf("system: %+v", sp.Config.SystemInstruction)
	}
}

func TestStreamParamsForCall_maxOutputTokensInt32Bound(t *testing.T) {
	t.Parallel()
	maxTok := math.MaxInt32
	call := aipapi.Call{
		ID:      "mt",
		Items:   []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}},
		Options: aipapi.GenerationOptions{MaxOutputTokens: &maxTok},
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.0-flash"}}
	sp, err := geminigenerate.StreamParamsForCall(&call, cand)
	if err != nil {
		t.Fatal(err)
	}
	if sp.Config.MaxOutputTokens != math.MaxInt32 {
		t.Fatalf("MaxOutputTokens: %d", sp.Config.MaxOutputTokens)
	}
}

func TestStreamParamsForCall_toolsAndChoice(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		ID:    "t4",
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "x"}}}},
		Tools: []aipapi.ToolDef{{
			Name:        "do_thing",
			Description: "d",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}}}`),
		}},
		ToolChoice: aipapi.ToolChoice{Mode: aipapi.ToolChoiceRequired, Name: "do_thing"},
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.0-flash"}}
	sp, err := geminigenerate.StreamParamsForCall(&call, cand)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(sp.Config)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if !strings.Contains(s, "do_thing") {
		t.Fatalf("expected tool name in config: %s", s)
	}
	if sp.Config.ToolConfig == nil || sp.Config.ToolConfig.FunctionCallingConfig == nil {
		t.Fatal("missing toolConfig")
	}
	if len(sp.Config.ToolConfig.FunctionCallingConfig.AllowedFunctionNames) != 1 ||
		sp.Config.ToolConfig.FunctionCallingConfig.AllowedFunctionNames[0] != "do_thing" {
		t.Fatalf("allowed names: %+v", sp.Config.ToolConfig.FunctionCallingConfig.AllowedFunctionNames)
	}
}

func TestStreamParamsForCall_toolParametersEdgeCases(t *testing.T) {
	t.Parallel()
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.0-flash"}}
	build := func(params string) (geminigenerate.StreamParams, error) {
		call := aipapi.Call{
			ID:    "t4-edge",
			Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "x"}}}},
			Tools: []aipapi.ToolDef{{Name: "do_thing", Parameters: json.RawMessage(params)}},
		}
		return geminigenerate.StreamParamsForCall(&call, cand)
	}
	if _, err := build(`{"type":"object","x":1e999}`); err == nil || !strings.Contains(err.Error(), "parameters") {
		t.Fatalf("float64-overflow parameters: err = %v, want parameters rejection", err)
	}
	sp, err := build(" null ")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(sp.Config)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "parametersJsonSchema") {
		t.Fatalf("null parameters must omit parametersJsonSchema, got %s", raw)
	}
	sp, err = build(`{"type":"object","properties":{"q":{"type":"string","default":"1e999"}}}`)
	if err != nil {
		t.Fatalf("digits inside strings are not numbers: %v", err)
	}
	_ = sp
}

// TestStreamParamsForCall_developerRoleCoercedToUserKeepingPosition pins the
// modeled downgrade for the canonical developer role on the Gemini wire, whose
// Content.role is a closed user|model enum with no developer value.
//
// aipapi.RoleDeveloper carries proxy-owned continuation steering text
// (internal/core/runtime/terminal_decision_continuation.go places it at
// AfterIngressTail). Because the enum has no room for it, the message is
// deliberately coerced to a user turn rather than rejected: the loss is that the
// provider reads proxy-owned instruction text as a client utterance, and the
// canonical role survives only in the proxy's own record, never on the wire.
//
// The downgrade is bounded on purpose. The steering message is never hoisted into
// systemInstruction: that is the top-level instruction slot, and hoisting a
// mid-conversation message there would destroy the trajectory ordering the
// generic runtime depends on. The message therefore keeps its ordered position
// in Contents, which this test pins together with the exact coerced wire role.
func TestStreamParamsForCall_developerRoleCoercedToUserKeepingPosition(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		ID: "dev-role",
		Instructions: []aipapi.Message{{
			Role:  aipapi.RoleSystem,
			Parts: []aipapi.Part{aipapi.TextPart("stable instruction")},
		}},
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "U1"}}}, {Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "A1"}}}, {Kind: aipapi.ItemKindMessage, ID: "m3", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleDeveloper, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "STEER-NOW"}}}},
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Backend: "gemini", Model: "gemini-2.0-flash"}}
	sp, err := geminigenerate.StreamParamsForCall(&call, cand)
	if err != nil {
		t.Fatalf("canonical developer role must be encodable on the Gemini wire, got error: %v", err)
	}

	// The coerced wire role, pinned exactly: no developer role reaches the wire.
	wantRoles := []string{"user", "model", "user"}
	if len(sp.Contents) != len(wantRoles) {
		t.Fatalf("wire contents len %d, want %d (steering must keep its own content)", len(sp.Contents), len(wantRoles))
	}
	for i, want := range wantRoles {
		if got := string(sp.Contents[i].Role); got != want {
			t.Fatalf("wire content %d role %q, want %q", i, got, want)
		}
	}

	// Position preservation: the steering text is still the last trajectory turn.
	last := sp.Contents[len(sp.Contents)-1]
	if len(last.Parts) != 1 || last.Parts[0].Text != "STEER-NOW" {
		t.Fatalf("steering text not preserved at its ordered position: %+v", last)
	}

	// Position preservation, negatively: steering text must not be hoisted into systemInstruction.
	if sp.Config.SystemInstruction == nil {
		t.Fatal("system instruction nil")
	}
	for i, part := range sp.Config.SystemInstruction.Parts {
		if strings.Contains(part.Text, "STEER-NOW") {
			t.Fatalf("systemInstruction part %d hoisted mid-conversation steering text: %q", i, part.Text)
		}
	}
	if len(sp.Config.SystemInstruction.Parts) != 1 || sp.Config.SystemInstruction.Parts[0].Text != "stable instruction" {
		t.Fatalf("systemInstruction must stay top-level instructions only, got %+v", sp.Config.SystemInstruction.Parts)
	}
}

// TestStreamParamsForCall_everyCanonicalRoleMapsToItsWireRole pins the complete
// canonical-role translation on this adapter's wire, one canonical message per
// role, because the role vocabulary is Gemini's provider contract rather than a
// canonical one. Every previously mapped role keeps its exact wire role, and the
// default arm keeps rejecting what it rejected.
func TestStreamParamsForCall_everyCanonicalRoleMapsToItsWireRole(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		items     []aipapi.Item
		wantRole  string
		wantError string
	}{
		{
			name:     "user",
			items:    []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "U"}}}},
			wantRole: "user",
		},
		{
			name:     "assistant",
			items:    []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "A"}}}},
			wantRole: "model",
		},
		{
			name:     "developer",
			items:    []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleDeveloper, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "D"}}}},
			wantRole: "user",
		},
		{
			name:     "tool",
			items:    []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ID: "m1", Status: aipapi.ItemStatusCompleted, MessageEnvelope: &aipapi.MessageEnvelope{GroupID: "role-map-tool", Index: 0, Count: 1, Origin: aipapi.MessageOriginMessages, Role: aipapi.RoleTool, ToolCorrelationUnavailable: true}, ToolResult: &aipapi.ToolResultItem{CallID: "call_role_map", Name: "get_weather", Output: string(json.RawMessage(`{"ok":true}`)), RawOutput: true}}},
			wantRole: "user",
		},
		{
			name:      "system mid-conversation still rejected",
			items:     []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleSystem, MessageEnvelope: &aipapi.MessageEnvelope{GroupID: "role-map-system", Index: 0, Count: 1, Origin: aipapi.MessageOriginMessages, Role: aipapi.RoleSystem}, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "S"}}}},
			wantError: `gemini: unsupported message role "system"`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			call := aipapi.Call{
				ID:    "role-map-" + tc.name,
				Items: tc.items,
			}
			cand := routing.AttemptCandidate{Primary: routing.Primary{Backend: "gemini", Model: "gemini-2.0-flash"}}
			sp, err := geminigenerate.StreamParamsForCall(&call, cand)
			if tc.wantError != "" {
				if err == nil {
					t.Fatalf("canonical role %q must still fail, got contents %+v", tc.items[0].Role, sp.Contents)
				}
				if !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("canonical role %q error %q, want it to contain %q", tc.items[0].Role, err.Error(), tc.wantError)
				}
				return
			}
			if err != nil {
				t.Fatalf("canonical role %q must be encodable, got error: %v", tc.wantRole, err)
			}
			if len(sp.Contents) != 1 {
				t.Fatalf("canonical role %q produced %d wire contents, want 1", tc.wantRole, len(sp.Contents))
			}
			if got := string(sp.Contents[0].Role); got != tc.wantRole {
				t.Fatalf("canonical role %q mapped to wire role %q, want %q", tc.wantRole, got, tc.wantRole)
			}
		})
	}
}

func TestStreamParamsForCall_toolResultMessage(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		ID:    "tool-res",
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "call the tool"}}}, {Kind: aipapi.ItemKindToolCall, ID: "m2", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "call_gem_1", Name: "get_weather", Arguments: string(json.RawMessage(`{}`))}}, {Kind: aipapi.ItemKindToolResult, ID: "m3", Status: aipapi.ItemStatusCompleted, ToolResult: &aipapi.ToolResultItem{CallID: "call_gem_1", Name: "get_weather", Output: string(json.RawMessage(`{"ok":true}`)), RawOutput: true}}},
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.0-flash"}}
	sp, err := geminigenerate.StreamParamsForCall(&call, cand)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(sp.Contents)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if !strings.Contains(s, "functionResponse") || !strings.Contains(s, "get_weather") || !strings.Contains(s, "call_gem_1") {
		t.Fatalf("expected functionResponse tool result mapping, got: %s", s)
	}
}

// TestStreamParamsForCall_mergesConsecutiveSameRoleContents pins Gemini's
// strict user/model alternation rule: reverse projection of split items can
// hand this encoder consecutive same-role messages (one per parallel call or
// result), and the wire must merge them into single contents preserving part
// order instead of emitting consecutive same-role contents the API rejects.
func TestStreamParamsForCall_mergesConsecutiveSameRoleContents(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		ID: "merge-same-role",
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "prompt"}}},
			{Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "let me look"}}},
			{Kind: aipapi.ItemKindToolCall, ID: "m3", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "call_f", Name: "lookup_f", Arguments: string(json.RawMessage(`{"q":"f"}`))}},
			{Kind: aipapi.ItemKindToolCall, ID: "m4", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "call_g", Name: "lookup_g", Arguments: string(json.RawMessage(`{"q":"g"}`))}},
			{Kind: aipapi.ItemKindToolResult, ID: "m5", Status: aipapi.ItemStatusCompleted, ToolResult: &aipapi.ToolResultItem{CallID: "call_g", Name: "lookup_g", Output: string(json.RawMessage(`{"output":"g"}`)), RawOutput: true}},
			{Kind: aipapi.ItemKindToolResult, ID: "m6", Status: aipapi.ItemStatusCompleted, ToolResult: &aipapi.ToolResultItem{CallID: "call_f", Name: "lookup_f", Output: string(json.RawMessage(`{"output":"f"}`)), RawOutput: true}},
		},
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.0-flash"}}
	sp, err := geminigenerate.StreamParamsForCall(&call, cand)
	if err != nil {
		t.Fatal(err)
	}
	wantRoles := []string{"user", "model", "user"}
	if len(sp.Contents) != len(wantRoles) {
		t.Fatalf("contents len %d, want %d merged alternating contents: %+v", len(sp.Contents), len(wantRoles), sp.Contents)
	}
	for i, want := range wantRoles {
		if got := string(sp.Contents[i].Role); got != want {
			t.Fatalf("content %d role %q, want %q", i, got, want)
		}
	}
	modelParts := sp.Contents[1].Parts
	if len(modelParts) != 3 || modelParts[0].Text != "let me look" ||
		modelParts[1].FunctionCall == nil || modelParts[1].FunctionCall.Name != "lookup_f" || modelParts[1].FunctionCall.ID != "call_f" ||
		modelParts[2].FunctionCall == nil || modelParts[2].FunctionCall.Name != "lookup_g" || modelParts[2].FunctionCall.ID != "call_g" {
		t.Fatalf("model parts not merged in order: %+v", modelParts)
	}
	userParts := sp.Contents[2].Parts
	if len(userParts) != 2 || userParts[0].FunctionResponse == nil || userParts[0].FunctionResponse.Name != "lookup_g" ||
		userParts[1].FunctionResponse == nil || userParts[1].FunctionResponse.Name != "lookup_f" {
		t.Fatalf("result parts not merged in order: %+v", userParts)
	}
}
