//go:build productsmoke

package productsmoke

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/testkit/capacity"
)

// capacityFiller creates deterministic ASCII content. It never contains
// captured harness text; only the byte length is workload-relevant.
func capacityFiller(n int) string {
	if n <= 0 {
		return ""
	}
	const sentence = "the quick brown fox jumps over the lazy dog. "
	repeats := n/len(sentence) + 1
	return strings.Repeat(sentence, repeats)[:n]
}

func capacityChatTools(count int) []any {
	tools := make([]any, 0, count)
	for i := range count {
		tools = append(tools, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        fmt.Sprintf("tool_%02d", i),
				"description": "Deterministic capacity fixture tool.",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path": map[string]any{"type": "string"},
					},
					"required": []string{"path"},
				},
			},
		})
	}
	return tools
}

func capacityResponsesTools(count int) []any {
	tools := make([]any, 0, count)
	for i := range count {
		tools = append(tools, map[string]any{
			"type":        "function",
			"name":        fmt.Sprintf("tool_%02d", i),
			"description": "Deterministic capacity fixture tool.",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{"type": "string"},
				},
				"required": []string{"path"},
			},
		})
	}
	return tools
}

// buildCapacityBody returns one valid request for the selected frontend. The
// generated text is synthetic; only size and structure come from the sampled
// profile.
func buildCapacityBody(plan *capacity.CapacityPlan, shape capacity.CapacityShape) ([]byte, error) {
	switch plan.Frontend {
	case "openai-legacy":
		return buildCapacityChatBody(plan, shape)
	case "openai-responses", "openresponses":
		return buildCapacityResponsesBody(plan, shape)
	default:
		return nil, fmt.Errorf("unsupported frontend %q", plan.Frontend)
	}
}

type capacityChatFixture struct {
	messages   []any
	tools      []any
	finalIndex int
	finalBytes int
}

func newCapacityChatFixture(plan *capacity.CapacityPlan, shape capacity.CapacityShape) capacityChatFixture {
	tools := capacityChatTools(shape.ToolCount)
	history := max(1, shape.HistoryMessages)
	systemN := minInt64(shape.SystemBytes, maxInt64(0, shape.BodyBytes/8))
	toolN := minInt64(shape.ToolResultBytes, maxInt64(0, shape.BodyBytes/4))
	// Leave room for JSON syntax, roles, tool calls, and tool schemas.
	reserved := int64(len(mustMarshal(tools))) + 2048
	contentBudget := shape.BodyBytes - reserved - systemN - toolN
	contentBudget = max(contentBudget, int64(history+1)*64)
	finalN := contentBudget / 5
	perMessage := (contentBudget - finalN) / int64(history)

	messages := make([]any, 0, history+4)
	messages = append(messages, map[string]any{"role": "system", "content": capacityFiller(int(systemN))})
	for i := range history {
		role := "user"
		if i%3 == 2 {
			role = "assistant"
		}
		messages = append(messages, map[string]any{"role": role, "content": capacityFiller(int(perMessage))})
	}
	if toolN > 0 {
		messages = append(messages,
			map[string]any{
				"role":    "assistant",
				"content": "",
				"tool_calls": []any{map[string]any{
					"id":   "call_capacity",
					"type": "function",
					"function": map[string]any{
						"name":      "tool_00",
						"arguments": `{"path":"README.md"}`,
					},
				}},
			},
			map[string]any{"role": "tool", "tool_call_id": "call_capacity", "content": capacityFiller(int(toolN))},
		)
	}
	messages = append(messages, map[string]any{"role": "user", "content": capacityFiller(int(finalN))})
	return capacityChatFixture{messages: messages, tools: tools, finalIndex: len(messages) - 1, finalBytes: int(finalN)}
}

func (f capacityChatFixture) body(plan *capacity.CapacityPlan) map[string]any {
	return map[string]any{
		"model":    plan.Model,
		"stream":   true,
		"messages": f.messages,
		"tools":    f.tools,
	}
}

func (f *capacityChatFixture) resize(target int) {
	f.finalBytes = max(1, target)
	f.messages[f.finalIndex] = map[string]any{"role": "user", "content": capacityFiller(f.finalBytes)}
}

func buildCapacityChatBody(plan *capacity.CapacityPlan, shape capacity.CapacityShape) ([]byte, error) {
	fixture := newCapacityChatFixture(plan, shape)
	raw, err := json.Marshal(fixture.body(plan))
	if err != nil {
		return nil, err
	}
	// JSON escaping is identity for the ASCII filler, so one correction pass
	// lands within a handful of bytes of the requested body size.
	if delta := shape.BodyBytes - int64(len(raw)); delta != 0 {
		fixture.resize(fixture.finalBytes + int(delta))
		raw, err = json.Marshal(fixture.body(plan))
		if err != nil {
			return nil, err
		}
	}
	if int64(len(raw)) > plan.MaxRequestBodyBytes {
		return nil, fmt.Errorf("shape %q generated %d bytes, exceeds max_request_body_bytes %d", shape.Name, len(raw), plan.MaxRequestBodyBytes)
	}
	return raw, nil
}

type capacityResponsesFixture struct {
	input      []any
	tools      []any
	systemN    int64
	finalIndex int
	finalBytes int
}

func newCapacityResponsesFixture(plan *capacity.CapacityPlan, shape capacity.CapacityShape) capacityResponsesFixture {
	tools := capacityResponsesTools(shape.ToolCount)
	history := max(1, shape.HistoryMessages)
	systemN := minInt64(shape.SystemBytes, maxInt64(0, shape.BodyBytes/8))
	toolN := minInt64(shape.ToolResultBytes, maxInt64(0, shape.BodyBytes/4))
	reserved := int64(len(mustMarshal(tools))) + 2048
	contentBudget := shape.BodyBytes - reserved - systemN - toolN
	contentBudget = max(contentBudget, int64(history+1)*64)
	finalN := contentBudget / 5
	perMessage := (contentBudget - finalN) / int64(history)

	input := make([]any, 0, history+3)
	for i := range history {
		role := "user"
		if i%3 == 2 {
			role = "assistant"
		}
		input = append(input, map[string]any{
			"type": "message",
			"role": role,
			"content": []any{map[string]any{
				"type": "input_text",
				"text": capacityFiller(int(perMessage)),
			}},
		})
	}
	if toolN > 0 {
		input = append(input,
			map[string]any{
				"type":      "function_call",
				"call_id":   "call_capacity",
				"name":      "tool_00",
				"arguments": `{"path":"README.md"}`,
			},
			map[string]any{
				"type":    "function_call_output",
				"call_id": "call_capacity",
				"output":  capacityFiller(int(toolN)),
			},
		)
	}
	input = append(input, map[string]any{
		"type": "message",
		"role": "user",
		"content": []any{map[string]any{
			"type": "input_text",
			"text": capacityFiller(int(finalN)),
		}},
	})
	return capacityResponsesFixture{input: input, tools: tools, systemN: systemN, finalIndex: len(input) - 1, finalBytes: int(finalN)}
}

func (f capacityResponsesFixture) body(plan *capacity.CapacityPlan) map[string]any {
	return map[string]any{
		"model":        plan.Model,
		"stream":       true,
		"instructions": capacityFiller(int(f.systemN)),
		"input":        f.input,
		"tools":        f.tools,
	}
}

func (f *capacityResponsesFixture) resize(target int) {
	f.finalBytes = max(1, target)
	f.input[f.finalIndex] = map[string]any{
		"type": "message",
		"role": "user",
		"content": []any{map[string]any{
			"type": "input_text",
			"text": capacityFiller(f.finalBytes),
		}},
	}
}

func buildCapacityResponsesBody(plan *capacity.CapacityPlan, shape capacity.CapacityShape) ([]byte, error) {
	fixture := newCapacityResponsesFixture(plan, shape)
	raw, err := json.Marshal(fixture.body(plan))
	if err != nil {
		return nil, err
	}
	if delta := shape.BodyBytes - int64(len(raw)); delta != 0 {
		fixture.resize(fixture.finalBytes + int(delta))
		raw, err = json.Marshal(fixture.body(plan))
		if err != nil {
			return nil, err
		}
	}
	if int64(len(raw)) > plan.MaxRequestBodyBytes {
		return nil, fmt.Errorf("shape %q generated %d bytes, exceeds max_request_body_bytes %d", shape.Name, len(raw), plan.MaxRequestBodyBytes)
	}
	return raw, nil
}

// buildCapacitySessionBase returns the exact base body and the mutable items
// that later turns append to. It uses the same fixtures as cold bodies so the
// base dimensions match the sampled shape.
func buildCapacitySessionBase(plan *capacity.CapacityPlan, shape capacity.CapacityShape) ([]byte, map[string]any, []any, string, error) {
	var body map[string]any
	var items []any
	itemKey := "messages"
	finalBytes := 0
	var resize func(int)
	switch plan.Frontend {
	case "openai-legacy":
		fixture := newCapacityChatFixture(plan, shape)
		body = fixture.body(plan)
		items = fixture.messages
		finalBytes = fixture.finalBytes
		resize = func(target int) {
			fixture.resize(target)
			finalBytes = target
			items = fixture.messages
			body["messages"] = fixture.messages
		}
	case "openai-responses", "openresponses":
		fixture := newCapacityResponsesFixture(plan, shape)
		body = fixture.body(plan)
		items = fixture.input
		itemKey = "input"
		finalBytes = fixture.finalBytes
		resize = func(target int) {
			fixture.resize(target)
			finalBytes = target
			items = fixture.input
			body["input"] = fixture.input
		}
	default:
		return nil, nil, nil, "", fmt.Errorf("unsupported frontend %q", plan.Frontend)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, nil, nil, "", err
	}
	if delta := shape.BodyBytes - int64(len(raw)); delta != 0 {
		resize(finalBytes + int(delta))
		raw, err = json.Marshal(body)
		if err != nil {
			return nil, nil, nil, "", err
		}
	}
	if int64(len(raw)) > plan.MaxRequestBodyBytes {
		return nil, nil, nil, "", fmt.Errorf("shape %q generated %d bytes, exceeds max_request_body_bytes %d", shape.Name, len(raw), plan.MaxRequestBodyBytes)
	}
	return raw, body, items, itemKey, nil
}

func mustMarshal(v any) []byte {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return raw
}

func minInt64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func TestBuildCapacityBody(t *testing.T) {
	for _, frontend := range []string{"openai-legacy", "openai-responses", "openresponses"} {
		t.Run(frontend, func(t *testing.T) {
			plan := &capacity.CapacityPlan{
				Frontend:            frontend,
				Model:               "capacity-model",
				MaxRequestBodyBytes: 8 << 20,
			}
			shape := capacity.CapacityShape{
				Name:            "typical",
				BodyBytes:       256 << 10,
				HistoryMessages: 24,
				SystemBytes:     4096,
				ToolResultBytes: 8192,
				ToolCount:       8,
			}
			raw, err := buildCapacityBody(plan, shape)
			if err != nil {
				t.Fatal(err)
			}
			if !json.Valid(raw) {
				t.Fatal("body is not valid JSON")
			}
			if ratio := float64(len(raw)) / float64(shape.BodyBytes); ratio < 0.80 || ratio > 1.20 {
				t.Fatalf("body size %d is %.2fx target %d", len(raw), ratio, shape.BodyBytes)
			}
			var decoded map[string]any
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatal(err)
			}
			if decoded["model"] != plan.Model || decoded["stream"] != true {
				t.Fatalf("unexpected envelope: model=%v stream=%v", decoded["model"], decoded["stream"])
			}
			if frontend == "openai-legacy" {
				messages, _ := decoded["messages"].([]any)
				if len(messages) < shape.HistoryMessages {
					t.Fatalf("messages=%d, want at least %d", len(messages), shape.HistoryMessages)
				}
				return
			}
			input, _ := decoded["input"].([]any)
			if len(input) < shape.HistoryMessages {
				t.Fatalf("input=%d, want at least %d", len(input), shape.HistoryMessages)
			}
		})
	}
}

func TestBuildCapacityBodyLarge(t *testing.T) {
	plan := &capacity.CapacityPlan{Frontend: "openai-legacy", Model: "capacity-model", MaxRequestBodyBytes: 8 << 20}
	shape := capacity.CapacityShape{Name: "large", BodyBytes: 4 << 20, HistoryMessages: 200, SystemBytes: 12 << 10, ToolResultBytes: 64 << 10, ToolCount: 12}
	raw, err := buildCapacityBody(plan, shape)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) < 3<<20 || len(raw) > 5<<20 {
		t.Fatalf("large body = %d bytes", len(raw))
	}
}
