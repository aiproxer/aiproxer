package openailegacy_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/openailegacy"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// marshalAssistantWire builds params for a canonical call and returns the
// marshaled assistant message at index 1 (after the leading user turn), plus
// its raw JSON, decoded into a generic map.
func marshalAssistantWire(t *testing.T, assistant []aipapi.Item) (string, map[string]any) {
	t.Helper()
	call := aipapi.Call{
		ID:    "assistant-null-content",
		Items: append([]aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}}, assistant...),
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "gpt-4o-mini"}}
	p, err := backend.ParamsForCall(&call, cand)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Messages) != 2 {
		t.Fatalf("messages: got %d want 2", len(p.Messages))
	}
	raw, err := json.Marshal(p.Messages[1])
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return string(raw), m
}

func lookupToolCallItem() aipapi.Item {
	return aipapi.Item{Kind: aipapi.ItemKindToolCall, ID: "m3", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{
		CallID:    "call_1",
		Name:      "lookup",
		Arguments: string([]byte(`{"q":"x"}`)),
	}}
}

func textMessageItem(id, text string) aipapi.Item {
	return aipapi.Item{Kind: aipapi.ItemKindMessage, ID: id, Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}}}
}

func wantLookupToolCalls() []any {
	return []any{map[string]any{
		"id":   "call_1",
		"type": "function",
		"function": map[string]any{
			"name":      "lookup",
			"arguments": `{"q":"x"}`,
		},
	}}
}

func TestParamsForCall_assistantToolCallOnlyEncodesNullContent(t *testing.T) {
	t.Parallel()
	raw, m := marshalAssistantWire(t, []aipapi.Item{lookupToolCallItem()})
	if got, ok := m["content"]; !ok || got != nil {
		t.Fatalf("tool-call-only assistant must send content:null, got present=%v value=%#v wire=%s", ok, got, raw)
	}
	if !strings.Contains(raw, `"content":null`) {
		t.Fatalf("wire JSON must contain \"content\":null: %s", raw)
	}
	if !reflect.DeepEqual(m["tool_calls"], wantLookupToolCalls()) {
		t.Fatalf("tool_calls changed: %#v wire=%s", m["tool_calls"], raw)
	}
}

func TestParamsForCall_assistantTextWithToolCallKeepsText(t *testing.T) {
	t.Parallel()
	assistantItems := []aipapi.Item{textMessageItem("m2", "checking"), lookupToolCallItem()}
	aipapi.SetMessageEnvelopes(assistantItems, aipapi.Message{
		Role: aipapi.RoleAssistant,
		Parts: []aipapi.Part{
			aipapi.TextPart("checking"),
			{Kind: aipapi.PartJSON, ToolCallID: "call_1", ToolName: "lookup", Content: []byte(`{"q":"x"}`)},
		},
	}, aipapi.MessageOriginMessages)
	raw, m := marshalAssistantWire(t, assistantItems)
	if m["content"] != "checking" {
		t.Fatalf("text alongside tool calls must be kept: %s", raw)
	}
	if !reflect.DeepEqual(m["tool_calls"], wantLookupToolCalls()) {
		t.Fatalf("tool_calls changed: %#v wire=%s", m["tool_calls"], raw)
	}
}

func TestParamsForCall_assistantTextOnlyUnchanged(t *testing.T) {
	t.Parallel()
	raw, m := marshalAssistantWire(t, []aipapi.Item{textMessageItem("m2", "hello back")})
	if m["content"] != "hello back" {
		t.Fatalf("text-only assistant content changed: %s", raw)
	}
	if _, ok := m["tool_calls"]; ok {
		t.Fatalf("text-only assistant must not carry tool_calls: %s", raw)
	}
}

func TestParamsForCall_assistantReasoningOnlyKeepsEmptyStringContent(t *testing.T) {
	t.Parallel()
	raw, m := marshalAssistantWire(t, []aipapi.Item{{Kind: aipapi.ItemKindReasoning, ID: "m2", Status: aipapi.ItemStatusCompleted, Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectOpenAIChatTextV1,
		Text:    "think",
	}}}})
	if m["content"] != "" {
		t.Fatalf("reasoning-only assistant must keep content \"\" (current behavior): %s", raw)
	}
	if m["reasoning_content"] != "think" {
		t.Fatalf("reasoning_content missing: %s", raw)
	}
}
