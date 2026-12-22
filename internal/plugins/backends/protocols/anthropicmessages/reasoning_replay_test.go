package anthropicmessages_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/anthropicmessages"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func thinkingPart(text, signature string) aipapi.Part {
	return aipapi.Part{
		Kind: aipapi.PartReasoning,
		Reasoning: &aipapi.ReasoningPart{
			Dialect:   aipapi.ReasoningDialectAnthropicThinkingV1,
			Text:      text,
			Signature: signature,
		},
	}
}

func redactedPart(data string) aipapi.Part {
	opaque, _ := json.Marshal(map[string]string{"type": "redacted_thinking", "data": data})
	return aipapi.Part{
		Kind: aipapi.PartReasoning,
		Reasoning: &aipapi.ReasoningPart{
			Dialect: aipapi.ReasoningDialectAnthropicRedactedThinkingV1,
			Opaque:  opaque,
		},
	}
}

func thinkingContentPart(text, signature string) aipapi.ContentPart {
	return aipapi.ContentPart{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: text, Signature: signature}}
}

func redactedContentPart(data string) aipapi.ContentPart {
	opaque, _ := json.Marshal(map[string]string{"type": "redacted_thinking", "data": data})
	return aipapi.ContentPart{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectAnthropicRedactedThinkingV1, Opaque: opaque}}
}

func TestParamsForCall_assistantThinkingAndRedactedBlocks(t *testing.T) {
	t.Parallel()
	toolOpaque := json.RawMessage(`{"q":"x"}`)
	call := aipapi.Call{
		ID: "anthropic-reasoning-replay",
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}},
			{Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{thinkingContentPart("plan", "sig-a"), {Kind: aipapi.ContentPartText, Text: "between"}}},
			{Kind: aipapi.ItemKindToolCall, ID: "m3", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "toolu_1", Name: "lookup", Arguments: string(toolOpaque)}},
			{Kind: aipapi.ItemKindMessage, ID: "m4", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{redactedContentPart("opaque-blob"), {Kind: aipapi.ContentPartText, Text: "answer"}}},
		},
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "claude-3-7-sonnet-20250219"}}
	p, err := anthropicmessages.ParamsForCall(&call, cand)
	if err != nil {
		t.Fatalf("RED: ParamsForCall must encode thinking/redacted_thinking blocks: %v", err)
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if !strings.Contains(s, `"type":"thinking"`) || !strings.Contains(s, `"thinking":"plan"`) || !strings.Contains(s, `"signature":"sig-a"`) {
		t.Fatalf("RED: must encode signed thinking block, got %s", s)
	}
	if !strings.Contains(s, `"type":"tool_use"`) || !strings.Contains(s, `"id":"toolu_1"`) {
		t.Fatalf("RED: must preserve ordered tool_use among thinking blocks, got %s", s)
	}
	if !strings.Contains(s, `"type":"redacted_thinking"`) || !strings.Contains(s, `"data":"opaque-blob"`) {
		t.Fatalf("RED: must encode redacted_thinking block, got %s", s)
	}
}

func TestParamsForCall_userToolResultBlock(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		ID: "anthropic-tool-result-user",
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}},
			{Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{thinkingContentPart("plan", "sig-a"), {Kind: aipapi.ContentPartText, Text: "checking"}}},
			{Kind: aipapi.ItemKindToolCall, ID: "m3", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "toolu_1", Name: "lookup", Arguments: string(json.RawMessage(`{"q":"x"}`))}},
			{Kind: aipapi.ItemKindToolResult, ID: "m4", Status: aipapi.ItemStatusCompleted, ToolResult: &aipapi.ToolResultItem{CallID: "toolu_1", Output: `{"ok":true}`}},
		},
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "claude-3-7-sonnet-20250219"}}
	p, err := anthropicmessages.ParamsForCall(&call, cand)
	if err != nil {
		t.Fatalf("RED: ParamsForCall must encode user tool_result: %v", err)
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if !strings.Contains(s, `"type":"tool_result"`) || !strings.Contains(s, `"tool_use_id":"toolu_1"`) {
		t.Fatalf("RED: must encode tool_result block, got_bytes=%d", len(s))
	}
	if !strings.Contains(s, `"type":"thinking"`) || !strings.Contains(s, `"type":"tool_use"`) {
		t.Fatalf("RED: must keep thinking/tool_use with tool_result, got_bytes=%d", len(s))
	}
}

func TestParamsForCall_assistantThinkingEmptySignatureFailsClosedNotFabricated(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		ID: "anthropic-empty-signature",
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}},
			{Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{thinkingContentPart("plan", ""), {Kind: aipapi.ContentPartText, Text: "answer"}}},
		},
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "claude-3-5-haiku-20241022"}}
	_, err := anthropicmessages.ParamsForCall(&call, cand)
	if err == nil {
		t.Fatalf("ParamsForCall must fail closed on unsigned thinking, never emit it or fabricate a signature")
	}
	if strings.Contains(err.Error(), "plan") {
		t.Fatalf("encoder error must not leak thinking content, got %v", err)
	}
}

// A pre-thinking candidate (Claude 3.5 Haiku) cannot honor signed thinking
// history: a direct caller bypassing admission must fail closed at
// projection instead of emitting blocks upstream cannot accept. Admission
// (log_skip/reject) is the only degradation path.
func TestParamsForCall_preThinkingModelRejectsThinkingHistory(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		ID: "anthropic-prethinking-replay",
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}},
			{Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{thinkingContentPart("plan", "sig-a"), {Kind: aipapi.ContentPartText, Text: "answer"}}},
		},
	}
	for _, model := range []string{"claude-3-5-haiku-20241022", "claude-3-5-sonnet-20241022", "claude-2.1"} {
		cand := routing.AttemptCandidate{Primary: routing.Primary{Model: model}}
		if _, err := anthropicmessages.ParamsForCall(&call, cand); err == nil {
			t.Errorf("model %q: ParamsForCall must reject thinking history it cannot honor", model)
		}
	}
}
