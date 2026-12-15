package openaicompat

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/packages/respjson"
)

func eventKinds(events []aipapi.Event) []aipapi.EventKind {
	out := make([]aipapi.EventKind, len(events))
	for i, ev := range events {
		out[i] = ev.Kind
	}
	return out
}

func TestChatCompletionEvents_textAndUsage(t *testing.T) {
	t.Parallel()
	raw := `{
  "id": "cc_ns",
  "object": "chat.completion",
  "created": 1715620000,
  "model": "gpt-4o-mini",
  "choices": [{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],
  "usage": {
    "prompt_tokens": 1,
    "completion_tokens": 2,
    "total_tokens": 3,
    "completion_tokens_details": {"reasoning_tokens": 4}
  }
}`
	var comp openai.ChatCompletion
	if err := json.Unmarshal([]byte(raw), &comp); err != nil {
		t.Fatal(err)
	}

	events := ChatCompletionEvents(comp)
	kinds := eventKinds(events)
	want := []aipapi.EventKind{
		aipapi.EventResponseStarted,
		aipapi.EventMessageStarted,
		aipapi.EventTextDelta,
		aipapi.EventUsageDelta,
		aipapi.EventResponseFinished,
	}
	if len(kinds) != len(want) {
		t.Fatalf("got kinds %v, want %v", kinds, want)
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Fatalf("event[%d] = %v, want %v", i, kinds[i], want[i])
		}
	}
	if events[2].Delta != "hello" {
		t.Fatalf("text delta = %q", events[2].Delta)
	}
	if events[3].ReasoningTokens != 4 || events[3].TotalTokens != 3 {
		t.Fatalf("usage event: %+v", events[3])
	}
}

func TestChatCompletionEvents_explicitAllZeroUsage(t *testing.T) {
	t.Parallel()
	raw := `{
  "id": "cc_zero",
  "object": "chat.completion",
  "created": 1715620000,
  "model": "gpt-4o-mini",
  "choices": [{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],
  "usage": {"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0}
}`
	var comp openai.ChatCompletion
	if err := json.Unmarshal([]byte(raw), &comp); err != nil {
		t.Fatal(err)
	}

	events := ChatCompletionEvents(comp)
	var usage *aipapi.Event
	for i := range events {
		if events[i].Kind == aipapi.EventUsageDelta {
			usage = &events[i]
			break
		}
	}
	if usage == nil {
		t.Fatal("explicit all-zero usage must emit EventUsageDelta")
	}
	if !usage.UsagePresence.InputTokens || !usage.UsagePresence.OutputTokens || !usage.UsagePresence.TotalTokens {
		t.Fatalf("presence = %+v, want input/output/total present", usage.UsagePresence)
	}
}

func TestChatCompletionEvents_openRouterProviderCost(t *testing.T) {
	t.Parallel()
	raw := `{
  "id": "cc_or",
  "object": "chat.completion",
  "created": 1715620000,
  "model": "openai/gpt-4o-mini",
  "choices": [{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],
  "usage": {
    "prompt_tokens": 3,
    "completion_tokens": 7,
    "total_tokens": 10,
    "prompt_tokens_details": {"cached_tokens": 1},
    "completion_tokens_details": {"reasoning_tokens": 5},
    "cost": 0.00014
  }
}`
	var comp openai.ChatCompletion
	if err := json.Unmarshal([]byte(raw), &comp); err != nil {
		t.Fatal(err)
	}

	var usage aipapi.Event
	for _, ev := range ChatCompletionEvents(comp) {
		if ev.Kind == aipapi.EventUsageDelta {
			usage = ev
		}
	}
	if usage.Kind != aipapi.EventUsageDelta {
		t.Fatal("missing usage event")
	}
	if usage.CacheReadTokens != 1 || usage.ReasoningTokens != 5 {
		t.Fatalf("usage details: %+v", usage)
	}
	if usage.CostNanoUnits != 140_000 {
		t.Fatalf("CostNanoUnits = %d, want 140000", usage.CostNanoUnits)
	}
}

func TestChatCompletionEvents_toolCalls(t *testing.T) {
	t.Parallel()
	raw := `{
  "id": "cc_tool_ns",
  "object": "chat.completion",
  "created": 1715620000,
  "model": "gpt-4o-mini",
  "choices": [{
    "index": 0,
    "message": {
      "role": "assistant",
      "tool_calls": [{
        "id": "call_ab",
        "type": "function",
        "function": {"name": "get_weather", "arguments": "{\"city\":\"NYC\"}"}
      }]
    },
    "finish_reason": "tool_calls"
  }]
}`
	var comp openai.ChatCompletion
	if err := json.Unmarshal([]byte(raw), &comp); err != nil {
		t.Fatal(err)
	}

	events := ChatCompletionEvents(comp)
	var started, args, finished bool
	for _, ev := range events {
		switch ev.Kind {
		case aipapi.EventToolCallStarted:
			if ev.ToolCallID == "call_ab" && ev.ToolName == "get_weather" {
				started = true
			}
		case aipapi.EventToolCallArgsDelta:
			if ev.ToolCallID == "call_ab" && ev.Delta == `{"city":"NYC"}` {
				args = true
			}
		case aipapi.EventToolCallFinished:
			if ev.ToolCallID == "call_ab" {
				finished = true
			}
		}
	}
	if !started || !args || !finished {
		t.Fatalf("tool events: started=%v args=%v finished=%v kinds=%v", started, args, finished, eventKinds(events))
	}
}

func TestChatCompletionEvents_noChoices(t *testing.T) {
	t.Parallel()
	raw := `{"id":"cc_empty","object":"chat.completion","created":1715620000,"model":"gpt-4o","choices":[]}`
	var comp openai.ChatCompletion
	if err := json.Unmarshal([]byte(raw), &comp); err != nil {
		t.Fatal(err)
	}
	events := ChatCompletionEvents(comp)
	kinds := eventKinds(events)
	want := []aipapi.EventKind{aipapi.EventResponseStarted, aipapi.EventResponseFinished}
	if len(kinds) != len(want) {
		t.Fatalf("got %v, want %v", kinds, want)
	}
}

func TestChatCompletionEvents_reasoningField(t *testing.T) {
	t.Parallel()
	raw := `{
  "id": "cc_reasoning",
  "object": "chat.completion",
  "created": 1715620000,
  "model": "deepseek-r1",
  "choices": [{"index":0,"message":{"role":"assistant","content":"answer"},"finish_reason":"stop"}]
}`
	var comp openai.ChatCompletion
	if err := json.Unmarshal([]byte(raw), &comp); err != nil {
		t.Fatal(err)
	}
	comp.Choices[0].Message.JSON.ExtraFields = map[string]respjson.Field{
		"reasoning": respjson.NewField(`"think"`),
	}
	events := ChatCompletionEvents(comp)
	sawReasoning := false
	for _, ev := range events {
		if ev.Kind == aipapi.EventReasoningDelta && ev.Delta == "think" {
			sawReasoning = true
		}
	}
	if !sawReasoning {
		t.Fatalf("expected EventReasoningDelta with 'think', got %v", eventKinds(events))
	}
}
