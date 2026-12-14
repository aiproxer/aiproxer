package routing_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestCandidateAdmissionCheck_rejectsMissingCapability(t *testing.T) {
	t.Parallel()

	call := aipapi.Call{
		Items: []aipapi.Item{{
			Kind:    aipapi.ItemKindMessage,
			Role:    aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}},
		}},
		Tools: []aipapi.ToolDef{{Name: "fn"}},
	}
	res := routing.CandidateAdmissionCheck{
		Call:        call,
		BackendCaps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
	}.Evaluate()
	if res.Kind != aipapi.NegotiationReject {
		t.Fatalf("got %s", res.Kind)
	}
}
