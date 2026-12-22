package runtime

import (
	"testing"

	accountingapp "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/app"
	accountingpreflight "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/preflight"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

// A failed or disabled preflight count is not a zero-token attempt: the
// attempt-stage quantities must leave input absent so a consumer cannot select
// 0 as evidence.
func TestAttemptRatingQuantitiesOmitUnknownInput(t *testing.T) {
	t.Parallel()
	out := 8
	got := attemptRatingQuantities(accountingpreflight.Decision{
		CountUnavailable:        true,
		AdjustedMaxOutputTokens: &out,
	})
	for _, q := range got {
		if q.Component == metering.ComponentInputToken {
			t.Fatalf("unavailable count must not yield input_token: %+v", got)
		}
	}
	if len(got) != 1 || got[0].Component != metering.ComponentOutputToken || got[0].Value != 8 {
		t.Fatalf("quantities = %+v, want only the explicit output bound", got)
	}
}

func TestBackendIngressEnrichmentOmitsUnknownInput(t *testing.T) {
	t.Parallel()
	qs := backendIngressQuantitiesForDecision(accountingpreflight.Decision{CountUnavailable: true})
	for _, q := range qs {
		if q.Component == metering.ComponentInputToken && q.Present {
			t.Fatalf("backend ingress input_token present for an unknown count: %+v", qs)
		}
	}
	out := 4
	qs = backendIngressQuantitiesForDecision(accountingpreflight.Decision{
		CountUnavailable:        true,
		AdjustedMaxOutputTokens: &out,
	})
	if len(qs) != 1 || qs[0].Component != metering.ComponentOutputToken || qs[0].Value != 4 {
		t.Fatalf("backend ingress quantities = %+v, want only the output bound", qs)
	}
	qs = backendIngressQuantitiesForDecision(accountingpreflight.Decision{Count: accountingapp.CountResult{InputTokens: 3}})
	if len(qs) != 1 || qs[0].Component != metering.ComponentInputToken || qs[0].Value != 3 || !qs[0].Present {
		t.Fatalf("known count backend-ingress quantities = %+v, want present 3 input", qs)
	}
}
