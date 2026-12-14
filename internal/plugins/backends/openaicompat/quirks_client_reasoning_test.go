package openaicompat

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// Claim: stripped callA,reasoning,callB,outA,outB opens as
// callA,callB,outA,outB with no refusal (req 5.1). Still-illegal remainders
// keep existing refusal, proven by this package's unchanged quirk refusal
// tests (req 5.2, 5.3: never reorder, refuse instead).

// strippedToolLoopCall is the canonical callA,reasoning,callB,outA,outB shape
// after the per-attempt log_skip strip: callA,callB,outA,outB.
func strippedToolLoopCall() aipapi.Call {
	withReasoning := aipapi.Call{
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "start"}}}, {Kind: aipapi.ItemKindToolCall, ID: "m2", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "cA", Name: "w", Arguments: string([]byte(`{"type":"function_call","call_id":"cA","name":"w","arguments":"{}"}`))}}, {Kind: aipapi.ItemKindMessage, ID: "m3", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, Opaque: json.RawMessage(`{"id":"rs_1","summary":[]}`)}}}}, {Kind: aipapi.ItemKindToolCall, ID: "m4", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "cB", Name: "w", Arguments: string([]byte(`{"type":"function_call","call_id":"cB","name":"w","arguments":"{}"}`))}}, {Kind: aipapi.ItemKindToolResult, ID: "m5", Status: aipapi.ItemStatusCompleted, ToolResult: &aipapi.ToolResultItem{CallID: "cA", Output: string([]byte(`"ok-a"`)), RawOutput: true}}, {Kind: aipapi.ItemKindToolResult, ID: "m6", Status: aipapi.ItemStatusCompleted, ToolResult: &aipapi.ToolResultItem{CallID: "cB", Output: string([]byte(`"ok-b"`)), RawOutput: true}}},
		Tools: []aipapi.ToolDef{{Name: "w", Parameters: []byte(`{}`)}},
	}
	if !aipapi.StripReasoningForAttempt(&withReasoning) {
		panic("fixture must contain strippable reasoning")
	}
	return withReasoning
}

func responsesInputOrder(t *testing.T, body []byte) []string {
	t.Helper()
	var payload struct {
		Input []struct {
			Type   string `json:"type"`
			CallID string `json:"call_id"`
		} `json:"input"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("unmarshal wire body: %v body=%s", err, body)
	}
	order := make([]string, 0, len(payload.Input))
	for _, it := range payload.Input {
		order = append(order, it.Type+":"+it.CallID)
	}
	return order
}

func TestQuirks_ResponsesStrippedToolLoopPasses(t *testing.T) {
	t.Parallel()
	call := strippedToolLoopCall()
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "m"}}
	body := quirkCaptureResponsesBody(t, call, cand, CompatibleQuirks{ToolOutputAdjacency: true})
	order := responsesInputOrder(t, body)
	want := []string{
		// The plain user message marshals without a type discriminator.
		":", "function_call:cA", "function_call:cB",
		"function_call_output:cA", "function_call_output:cB",
	}
	if !slices.Equal(order, want) {
		t.Fatalf("stripped wire order = %v, want %v body=%s", order, want, body)
	}
}
