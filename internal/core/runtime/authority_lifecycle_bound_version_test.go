package runtime

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	accountingpreflight "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/preflight"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/economics"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

type boundVersionAssertService struct {
	admitBoundVersion string
	wantBoundVersion  string
	settleCalls       int
}

func (s *boundVersionAssertService) AdmitAttempt(context.Context, authority.AttemptAdmission) (authority.Decision, error) {
	d := authority.Decision{
		Kind: authority.DecisionAllow,
		Reservations: []authority.Reservation{{
			Handle: "r-bound", Kind: authority.ReservationQuota,
			Quantity: &metering.Quantity{Component: metering.ComponentRequest, Unit: metering.UnitCount, Value: 1, Present: true},
		}},
	}
	if s.admitBoundVersion != "" {
		d.BoundVersions = []economics.PolicySnapshotRef{{
			VersionRef: economics.VersionRef{ID: "usage_authority", Version: s.admitBoundVersion},
			PolicyID:   "usage_authority",
		}}
	}
	return d, nil
}

func (s *boundVersionAssertService) SettleAttempt(_ context.Context, in authority.AttemptSettlement) (authority.Settlement, error) {
	s.settleCalls++
	got := ""
	if len(in.BoundVersions) > 0 {
		got = in.BoundVersions[0].Version
	}
	if got != s.wantBoundVersion {
		return authority.Settlement{}, context.DeadlineExceeded
	}
	return authority.OwnedFinalSettlement(in.Handles), nil
}

func (s *boundVersionAssertService) ReleaseAttempt(context.Context, authority.AttemptRelease) error {
	return nil
}

func TestAuthorityLifecycle_SettleRequiresBoundVersionAfterPublish(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, tc := range []struct {
		name        string
		admitBound  string
		wantBound   string
		wantApplied bool
	}{
		{name: "admitted bound version forwarded", admitBound: "v1", wantBound: "v1", wantApplied: true},
		{name: "missing bound version fails settle", admitBound: "", wantBound: "v1", wantApplied: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &boundVersionAssertService{admitBoundVersion: tc.admitBound, wantBoundVersion: tc.wantBound}
			coord := &authoritycoord.AttemptCoordinator{Slots: []authoritycoord.AttemptSlot{{
				ID: "bound-version", Class: authoritycoord.AttemptPriorityHardSpend,
				Provider: provider, Strength: authority.StrengthRequired,
			}}}
			ex := &Executor{}
			ex.AttemptCoordinator = coord
			state, err := ex.admitAttemptAuthority(ctx, "trace-bound", "a-1",
				b2bua.BLegRecord{BLegID: "b-bound", Seq: 1}, aipapi.Call{ID: "req-bound"}, authorityCandidate(),
				accountingpreflight.Decision{}, false)
			if err != nil {
				t.Fatalf("admit: %v", err)
			}
			lifecycle := testAuthorityLifecycle(ex, state, authorityCandidate())
			applied := lifecycle.Settle(ctx, authorityCompletionFinal, aipapi.Event{}, false)
			if applied != tc.wantApplied {
				t.Fatalf("Settle applied=%v want %v", applied, tc.wantApplied)
			}
			if provider.settleCalls != 1 {
				t.Fatalf("settle calls=%d want 1", provider.settleCalls)
			}
		})
	}
}
