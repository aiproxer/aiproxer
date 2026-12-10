package authoritycoord_test

import (
	"context"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
)

// TestRequestCoordinator_AdmitLease_AcceptsNoOpAllowWithoutLease is the
// coordinator-level regression for #2682. A concurrency provider that matches no
// configured limit admits with no lease, and lease validation used to reject that
// shape as contradictory, so the coordinator denied every such request as
// provider-unavailable instead of admitting it.
func TestRequestCoordinator_AdmitLease_AcceptsNoOpAllowWithoutLease(t *testing.T) {
	t.Parallel()

	now := time.Unix(1000, 0).UTC()
	conc := &fakeConcurrencyProvider{admit: func(context.Context, authority.LeaseAdmission) (authority.LeaseDecision, error) {
		return authority.LeaseDecision{Kind: authority.LeaseAllow, Readiness: authority.ReadinessReady}, nil
	}}
	desc := authority.ProviderDescriptor{ID: "concurrency", Postures: []authority.StagePosture{{
		Stage:           authority.StageLeaseAdmit,
		Strength:        authority.StrengthRequired,
		FailureBehavior: authority.FailureFailClosed,
	}}}
	coord := &authoritycoord.RequestCoordinator{
		Concurrency:           conc,
		ConcurrencyDescriptor: &desc,
		Now:                   func() time.Time { return now },
	}

	dec, err := coord.Admit(context.Background(), validRequestAdmission())
	if err != nil {
		t.Fatalf("a no-op allow must be admitted, not reported as provider-unavailable: %v", err)
	}
	if dec.Kind != authority.DecisionAllow {
		t.Fatalf("decision kind = %q, want %q", dec.Kind, authority.DecisionAllow)
	}
	if dec.Lease.LeaseID != "" || dec.Lease.SetID != "" {
		t.Fatalf("no-op admission reported occupancy: lease=%q set=%q", dec.Lease.LeaseID, dec.Lease.SetID)
	}
	if handles := dec.Stack.Handles(); len(handles) != 0 {
		t.Fatalf("compensation stack holds %v, want no holds for a lease-less allow", handles)
	}
}
