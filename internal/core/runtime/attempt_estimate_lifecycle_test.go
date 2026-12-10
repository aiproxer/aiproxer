package runtime

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	accountingpreflight "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/preflight"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

// TestAttemptAuthorityAdmissionInput_EstimateOnlyDeclaresAttemptPlane is the
// runtime-level half of #2681. The estimate-only precheck must present the
// backend-attempt lifecycle so request-plane rules are filtered out; leaving it
// empty let an explicitly logical-request-scoped rule be evaluated (and deny)
// during a precheck that does not own that metric.
func TestAttemptAuthorityAdmissionInput_EstimateOnlyDeclaresAttemptPlane(t *testing.T) {
	t.Parallel()

	call := aipapi.Call{ID: "req-2681", Route: aipapi.RouteIntent{Selector: "wire-backend:test"}}
	var cand routing.AttemptCandidate
	cand.Primary.Backend = "backend-1"
	cand.Primary.Model = "model-1"
	ctx := context.Background()
	bleg := b2bua.BLegRecord{BLegID: "b-1"}

	estimate := attemptAuthorityAdmissionInput(ctx, "trace-1", "a-1", bleg, call, cand, accountingpreflight.Decision{}, true)
	if !estimate.EstimateOnly {
		t.Fatal("expected estimate-only input")
	}
	if estimate.LifecycleScope != metering.LifecycleBackendAttempt {
		t.Fatalf("estimate-only lifecycle scope = %q, want %q so request-plane rules are excluded",
			estimate.LifecycleScope, metering.LifecycleBackendAttempt)
	}

	final := attemptAuthorityAdmissionInput(ctx, "trace-1", "a-1", bleg, call, cand, accountingpreflight.Decision{}, false)
	if final.EstimateOnly {
		t.Fatal("expected final input")
	}
	if final.LifecycleScope != metering.LifecycleBackendAttempt {
		t.Fatalf("final lifecycle scope = %q, want %q", final.LifecycleScope, metering.LifecycleBackendAttempt)
	}
}
