package codex

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestBuildInputItems_preservesActionTrajectoryOrder(t *testing.T) {
	t.Parallel()
	reasoning := func(id string) aipapi.Item {
		return aipapi.Item{Kind: aipapi.ItemKindReasoning, Status: aipapi.ItemStatusCompleted, Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
			Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1,
			Opaque:  json.RawMessage(`{"id":"` + id + `","type":"reasoning","summary":[],"encrypted_content":"opaque-` + id + `"}`),
		}}}
	}
	call := &aipapi.Call{
		Tools: []aipapi.ToolDef{{Name: "lookup", Parameters: json.RawMessage(`{"type":"object"}`)}},
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "use lookup"}}},
			reasoning("r1"),
			{Kind: aipapi.ItemKindToolCall, ID: "m3", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "call-1", Name: "lookup", Arguments: string(json.RawMessage(`{"q":"x"}`))}},
			{Kind: aipapi.ItemKindToolResult, ID: "m4", Status: aipapi.ItemStatusCompleted, ToolResult: &aipapi.ToolResultItem{CallID: "call-1", Output: string(json.RawMessage(`{"answer":"y"}`)), RawOutput: true}},
			reasoning("r2"),
			{Kind: aipapi.ItemKindMessage, ID: "m6", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "done"}}},
		},
	}
	items, err := buildInputItems(call)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 6 {
		t.Fatalf("input items = %d, want 6", len(items))
	}
	wantTypes := []string{"message", "reasoning", "function_call", "function_call_output", "reasoning", "message"}
	for i, want := range wantTypes {
		body, err := json.Marshal(items[i])
		if err != nil {
			t.Fatal(err)
		}
		var got struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatal(err)
		}
		if got.Type != want {
			t.Fatalf("item[%d] type = %q, want %q; body=%s", i, got.Type, want, body)
		}
	}
}

// TestBuildInputItems_canonicalFunctionCallPartPreservesArguments proves the
// Codex connector reads the canonical top-level tool identity and replays its
// argument document verbatim, instead of looking for the old envelope.
func TestBuildInputItems_canonicalFunctionCallPartPreservesArguments(t *testing.T) {
	t.Parallel()
	call := &aipapi.Call{
		Tools: []aipapi.ToolDef{{Name: "lookup", Parameters: json.RawMessage(`{"type":"object"}`)}},
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "use lookup"}}}, {Kind: aipapi.ItemKindToolCall, ID: "m2", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "call-1", Name: "lookup", Arguments: string(json.RawMessage(`{"query":"original"}`))}}, {Kind: aipapi.ItemKindToolResult, ID: "m3", Status: aipapi.ItemStatusCompleted, ToolResult: &aipapi.ToolResultItem{CallID: "call-1", Output: string(json.RawMessage(`{"answer":"y"}`)), RawOutput: true}}},
	}
	items, err := buildInputItems(call)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 {
		t.Fatalf("input items = %d, want 3", len(items))
	}
	fnCall, ok := items[1].(functionCallItem)
	if !ok {
		t.Fatalf("item[1] type = %T, want functionCallItem", items[1])
	}
	if fnCall.CallID != "call-1" || fnCall.Name != "lookup" || fnCall.Arguments != `{"query":"original"}` {
		t.Fatalf("canonical function_call = %#v", fnCall)
	}
}

// TestBuildInputItems_canonicalStringDocumentPreservesQuotes proves a JSON
// string document is argument text, so the Codex payload must not unquote or
// re-encode it.
func TestBuildInputItems_canonicalStringDocumentPreservesQuotes(t *testing.T) {
	t.Parallel()
	call := &aipapi.Call{
		Tools: []aipapi.ToolDef{{Name: "echo", Parameters: json.RawMessage(`{"type":"object"}`)}},
		Items: []aipapi.Item{{Kind: aipapi.ItemKindToolCall, ID: "m1", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "call-1", Name: "echo", Arguments: string(json.RawMessage(`"hello"`))}}},
	}
	items, err := buildInputItems(call)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("input items = %d, want 1", len(items))
	}
	fnCall, ok := items[0].(functionCallItem)
	if !ok {
		t.Fatalf("item[0] type = %T, want functionCallItem", items[0])
	}
	if fnCall.Arguments != `"hello"` {
		t.Fatalf("string document arguments = %q, want %q", fnCall.Arguments, `"hello"`)
	}
}

func TestBuildInputItems_itemAuthorityPreservesExactTrajectory(t *testing.T) {
	t.Parallel()
	call := &aipapi.Call{Tools: []aipapi.ToolDef{{Name: "lookup", Parameters: json.RawMessage(`{"type":"object"}`)}}, Items: []aipapi.Item{
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "use lookup"}}},
		{Kind: aipapi.ItemKindReasoning, Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
			Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1,
			Opaque:  json.RawMessage(`{"id":"r1","type":"reasoning","summary":[],"encrypted_content":"opaque"}`),
		}}},
		{Kind: aipapi.ItemKindToolCall, ToolCall: toolCallItem("call-1", "lookup", json.RawMessage(`{"q":"x"}`))},
		{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "call-1", Name: "lookup", Output: "y"}},
	}}
	items, err := buildInputItems(call)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 4 {
		t.Fatalf("input items = %d, want 4", len(items))
	}
	for i, want := range []string{"message", "reasoning", "function_call", "function_call_output"} {
		body, err := json.Marshal(items[i])
		if err != nil {
			t.Fatal(err)
		}
		var got struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatal(err)
		}
		if got.Type != want {
			t.Fatalf("item[%d] type = %q, want %q; body=%s", i, got.Type, want, body)
		}
	}
}

func TestBuildInputItems_itemAuthorityRejectsUnsupportedReasoningBeforeUpstream(t *testing.T) {
	t.Parallel()
	call := &aipapi.Call{Items: []aipapi.Item{{
		Kind: aipapi.ItemKindReasoning,
		Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
			Dialect: aipapi.ReasoningDialectOpenAIChatTextV1,
			Text:    "must not be synthesized",
		}},
	}}}
	if _, err := buildInputItems(call); err == nil {
		t.Fatal("unsupported reasoning dialect must fail before upstream")
	}
}

func TestBuildInputItems_itemAuthorityRejectsNilCompactionWithoutPanic(t *testing.T) {
	t.Parallel()
	call := &aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindCompaction}}}
	defer func() {
		if recovered := recover(); recovered != nil {
			t.Fatalf("nil compaction must return a content-safe error, panicked: %v", recovered)
		}
	}()
	if _, err := buildInputItems(call); err == nil {
		t.Fatal("nil compaction must be rejected before upstream")
	}
}

func TestBuildInputItems_itemAuthorityRejectsMalformedCompaction(t *testing.T) {
	t.Parallel()
	call := &aipapi.Call{Items: []aipapi.Item{{
		Kind:       aipapi.ItemKindCompaction,
		Compaction: &aipapi.CompactionItem{Opaque: json.RawMessage(`{"type":"message"}`)},
	}}}
	if _, err := buildInputItems(call); err == nil {
		t.Fatal("non-compaction opaque item must be rejected before upstream")
	}
}

func TestBuildInputItems_itemAuthorityRejectsOrphanToolResult(t *testing.T) {
	t.Parallel()
	call := &aipapi.Call{Items: []aipapi.Item{{
		Kind:       aipapi.ItemKindToolResult,
		ToolResult: &aipapi.ToolResultItem{CallID: "missing", Name: "lookup", Output: "result"},
	}}}
	if _, err := buildInputItems(call); err == nil {
		t.Fatal("orphan tool output must be rejected before upstream")
	}
}

func TestBuildInputItems_itemAuthorityFoldsSystemItemIntoInstructions(t *testing.T) {
	t.Parallel()
	call := &aipapi.Call{Items: []aipapi.Item{{
		Kind:    aipapi.ItemKindMessage,
		Role:    aipapi.RoleSystem,
		Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "system"}},
	}}}
	items, err := buildInputItems(call)
	if err != nil {
		t.Fatalf("system item must be folded as instructions, not rejected: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("system item must not appear as an input item, got %v", items)
	}
	if got := resolveCodexInstructions(call); got != "system" {
		t.Fatalf("system item must fold into instructions, got %q", got)
	}
}
