package anthropicmessages

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// Alibaba documents system in the ordered messages array.
// https://www.alibabacloud.com/help/en/model-studio/anthropic-api-messages
func TestCompatibleSystemPlacementLeavesValidationToTheTarget(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		Messages: []aipapi.Message{
			{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("question")}},
			{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("inline instruction")}},
			{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("follow-up")}},
		},
	}
	candidate := routing.AttemptCandidate{Primary: routing.Primary{Model: "m"}}
	params, err := paramsForCall(&call, candidate, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(params.System) != 0 || len(params.Messages) != 3 || params.Messages[1].Role != "system" {
		t.Fatalf("compatible payload changed the inline instruction: %+v", params)
	}
	if _, err := ParamsForCall(&call, candidate); !aipapi.IsReject(err) {
		t.Fatalf("native Anthropic accepted unsupported placement: %v", err)
	}
}
