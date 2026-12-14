package anthropic_test

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/anthropic"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func assistantReasoningParts(items []aipapi.Item) []*aipapi.ReasoningPart {
	var out []*aipapi.ReasoningPart
	for _, item := range items {
		if item.Role != aipapi.RoleAssistant && (item.MessageEnvelope == nil || item.MessageEnvelope.Role != aipapi.RoleAssistant) {
			continue
		}
		for _, p := range item.Content {
			if p.Kind == aipapi.ContentPartReasoning && p.Reasoning != nil {
				out = append(out, p.Reasoning)
			}
		}
	}
	return out
}

func TestDecodeMessage_assistantThinkingAndRedactedInterleaved(t *testing.T) {
	t.Parallel()
	body := []byte(`{
  "model": "claude-3-5-haiku-20241022",
  "max_tokens": 64,
  "messages": [
    {"role":"user","content":"plan"},
    {
      "role":"assistant",
      "content": [
        {"type":"thinking","thinking":"think-a","signature":"sig-a"},
        {"type":"text","text":"between"},
        {"type":"tool_use","id":"toolu_1","name":"lookup","input":{"q":"x"}},
        {"type":"redacted_thinking","data":"opaque-blob"},
        {"type":"text","text":"answer"}
      ]
    }
  ]
}`)
	d, err := anthropic.DecodeMessageRequest(body, anthropic.DecodeOptions{
		RouteSelector: "stub:claude-3-5-haiku-20241022",
	})
	if err != nil {
		t.Fatalf("RED: decode interleaved thinking blocks must succeed: %v", err)
	}
	items := d.Call.Items
	if len(items) != 4 {
		t.Fatalf("RED: items: %+v", items)
	}
	for _, item := range items {
		if item.MessageEnvelope == nil {
			t.Fatalf("RED: item without message envelope: %+v", item)
		}
	}
	if items[0].MessageEnvelope.GroupID == items[1].MessageEnvelope.GroupID {
		t.Fatalf("RED: user and assistant items share a message group: %+v", items)
	}
	for i, item := range items[1:] {
		env := item.MessageEnvelope
		if env.Role != aipapi.RoleAssistant || env.Index != i || env.Count != 3 || env.GroupID != items[1].MessageEnvelope.GroupID {
			t.Fatalf("RED: assistant item %d envelope = %+v, want assistant group index %d of 3", i, env, i)
		}
	}
	first := items[1].Content
	if len(first) != 2 {
		t.Fatalf("RED: expected thinking+text content in first assistant item, got %+v", first)
	}
	if first[0].Kind != aipapi.ContentPartReasoning || first[0].Reasoning == nil {
		t.Fatalf("RED: first content must be reasoning, got %+v", first[0])
	}
	if first[0].Reasoning.Dialect != aipapi.ReasoningDialectAnthropicThinkingV1 {
		t.Fatalf("RED: thinking dialect = %q, want %q", first[0].Reasoning.Dialect, aipapi.ReasoningDialectAnthropicThinkingV1)
	}
	if first[0].Reasoning.Text != "think-a" || first[0].Reasoning.Signature != "sig-a" {
		t.Fatalf("RED: thinking block payload = %+v", first[0].Reasoning)
	}
	if first[1].Kind != aipapi.ContentPartText || first[1].Text != "between" {
		t.Fatalf("RED: text after thinking = %+v", first[1])
	}
	tool := items[2]
	if tool.Kind != aipapi.ItemKindToolCall || tool.ToolCall == nil || tool.ToolCall.CallID != "toolu_1" || tool.ToolCall.Name != "lookup" || tool.ToolCall.Arguments != `{"q":"x"}` {
		t.Fatalf("RED: tool_use must preserve order as a tool-call item, got %+v", tool)
	}
	last := items[3].Content
	if len(last) != 2 {
		t.Fatalf("RED: expected redacted+text content in last assistant item, got %+v", last)
	}
	if last[0].Kind != aipapi.ContentPartReasoning || last[0].Reasoning == nil {
		t.Fatalf("RED: redacted content must be reasoning, got %+v", last[0])
	}
	if last[0].Reasoning.Dialect != aipapi.ReasoningDialectAnthropicRedactedThinkingV1 {
		t.Fatalf("RED: redacted dialect = %q, want %q", last[0].Reasoning.Dialect, aipapi.ReasoningDialectAnthropicRedactedThinkingV1)
	}
	var redacted struct {
		Type string `json:"type"`
		Data string `json:"data"`
	}
	if err := json.Unmarshal(last[0].Reasoning.Opaque, &redacted); err != nil {
		t.Fatalf("RED: redacted opaque must be valid JSON: %v", err)
	}
	if redacted.Type != "redacted_thinking" || redacted.Data != "opaque-blob" {
		t.Fatalf("RED: redacted opaque = %+v", redacted)
	}
	if last[1].Kind != aipapi.ContentPartText || last[1].Text != "answer" {
		t.Fatalf("RED: text after redacted = %+v", last[1])
	}
	if got := assistantReasoningParts(items); len(got) != 2 {
		t.Fatalf("RED: expected two reasoning parts, got %d", len(got))
	}
}
