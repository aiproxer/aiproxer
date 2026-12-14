package openailegacy_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/openailegacy"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestParamsForCall_assistantReasoningWithToolCall(t *testing.T) {
	t.Parallel()
	toolJSON, err := json.Marshal(map[string]any{
		"id":   "call_1",
		"type": "function",
		"function": map[string]any{
			"name":      "lookup",
			"arguments": `{"q":"x"}`,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	call := aipapi.Call{
		ID: "reasoning-tool-replay",
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}, {Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
			Dialect: aipapi.ReasoningDialectOpenAIChatTextV1,
			Text:    "think",
		}}, {Kind: aipapi.ContentPartText, Text: "checking"}}}, {Kind: aipapi.ItemKindToolCall, ID: "m3", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "call_1", Name: "lookup", Arguments: string([]byte(`{"q":"x"}`))}}, {Kind: aipapi.ItemKindToolResult, ID: "m4", Status: aipapi.ItemStatusCompleted, ToolResult: &aipapi.ToolResultItem{CallID: "call_1", Output: string([]byte(`{"ok":true}`)), RawOutput: true}}},
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "moonshot-v1-8k"}}
	p, err := backend.ParamsForCall(&call, cand)
	if err != nil {
		t.Fatalf("RED: ParamsForCall must encode reasoning+tool assistant: %v", err)
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	for _, need := range []string{
		`"reasoning_content":"think"`,
		`"content":"checking"`,
		`"id":"call_1"`,
		`"name":"lookup"`,
		`"arguments":"{\"q\":\"x\"}"`,
	} {
		if !strings.Contains(s, need) {
			t.Fatalf("RED: body missing %s; got %s", need, s)
		}
	}
	_ = toolJSON
}
