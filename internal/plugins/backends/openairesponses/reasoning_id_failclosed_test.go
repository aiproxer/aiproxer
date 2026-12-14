package openairesponses_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/openairesponses"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestParamsForCall_reasoningMissingIDFailsClosed(t *testing.T) {
	t.Parallel()
	opaque := json.RawMessage(`{"summary":[{"type":"summary_text","text":"s"}],"encrypted_content":"enc"}`)
	call := aipapi.Call{
		ID: "responses-missing-id",
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}, {Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
			Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1,
			Opaque:  opaque,
		}}, {Kind: aipapi.ContentPartText, Text: "answer"}}}},
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "gpt-4o-mini"}}
	_, err := backend.ParamsForCall(&call, cand)
	if err == nil {
		t.Fatal("RED: missing reasoning item id must fail closed")
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "rs_replay") {
		t.Fatalf("RED: must not fabricate rs_replay id, got %v", err)
	}
	if !strings.Contains(msg, "id") {
		t.Fatalf("RED: error must mention missing id, got %v", err)
	}
}
