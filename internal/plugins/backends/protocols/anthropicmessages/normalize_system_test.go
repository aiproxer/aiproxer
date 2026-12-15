package anthropicmessages

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// orderedCall converts an ordinary legacy fixture to its ordered
// item-authority equivalent via the production candidate adaptation, so
// mapper tests exercise the ordered path at equal assertion strength.
func orderedCall(t *testing.T, call aipapi.Call) aipapi.Call {
	t.Helper()
	target := aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems), aipapi.ReasoningReplaySupport{})
	target.SupportedExtensions = []aipapi.ExtensionRequirement{aipapi.AutomaticCacheControlRequirement(), aipapi.OrderedCacheBreakpointRequirement()}
	ordered, err := aipapi.AdaptCallForCandidate(aipapi.CloneCall(call), target)
	if err != nil {
		t.Fatalf("adapt fixture to ordered: %v", err)
	}
	if !ordered.HasItemAuthority() {
		t.Fatal("fixture must carry item authority after adaptation")
	}
	return ordered
}

// Alibaba documents system in the ordered messages array.
// https://www.alibabacloud.com/help/en/model-studio/anthropic-api-messages
func TestCompatibleSystemPlacementLeavesValidationToTheTarget(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "question"}}}, {Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleSystem, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "inline instruction"}}}, {Kind: aipapi.ItemKindMessage, ID: "m3", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "follow-up"}}}},
	}
	call = orderedCall(t, call)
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
