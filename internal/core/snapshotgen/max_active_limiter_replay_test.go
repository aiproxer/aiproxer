package snapshotgen_test

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/economics"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	"github.com/stretchr/testify/require"
)

type admissionFuncProvider struct {
	gatedConcurrency
	admit func() authority.LeaseDecision
}

func (p *admissionFuncProvider) AdmitLease(context.Context, authority.LeaseAdmission) (authority.LeaseDecision, error) {
	return p.admit(), nil
}

func TestMaxActiveLimiter_CoordinatorRecoversCapacityAfterProviderPanic(t *testing.T) {
	t.Parallel()
	calls := 0
	inner := &admissionFuncProvider{admit: func() authority.LeaseDecision {
		calls++
		if calls == 1 {
			panic("test provider panic")
		}
		return authority.LeaseDecision{Kind: authority.LeaseAllow}
	}}
	coord := generationCoordinator(t, 1, inner)
	_, err := coord.Admit(t.Context(), remediationAdmit("panics"))
	require.ErrorAs(t, err, new(*authoritycoord.UnavailableError))

	next, err := coord.Admit(t.Context(), remediationAdmit("after-panic"))
	require.NoError(t, err)
	require.Equal(t, authority.DecisionAllow, next.Kind)
	require.Equal(t, 2, calls)
}

func TestMaxActiveLimiter_ReplaysCompleteDecision(t *testing.T) {
	t.Parallel()
	for _, kind := range []authority.LeaseDecisionKind{authority.LeaseAdvisory, authority.LeaseAllow} {
		t.Run(string(kind), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				expires := time.Now().UTC().Add(time.Minute)
				decision := func() authority.LeaseDecision {
					d := authority.LeaseDecision{
						Kind: kind, LeaseID: "primary", Generation: 7, ExpiresAt: expires,
						RemainingSlots: 1, Readiness: authority.ReadinessReady,
						RenewBefore: 11 * time.Second, TTL: time.Minute, FailureBehavior: authority.FailureFailOpen,
						BoundVersion: economics.PolicySnapshotRef{VersionRef: economics.VersionRef{Version: "v3"}},
						Evidence: authority.SafeEvidence{
							Attrs:          map[string]string{"key": "value"},
							QuotaPolicyRef: &authority.QuotaPolicyRef{ID: "policy"},
							EvidenceRefs:   []metering.ObservationRef{{ObservationID: "obs"}},
						},
					}
					if kind == authority.LeaseAllow {
						d.SetID = "lease-set"
						d.Leases = []authority.LeaseOccupancy{
							{LeaseID: "secondary", RuleID: "rule-a", Generation: 7, ExpiresAt: expires},
							{LeaseID: "primary", RuleID: "rule-b", Generation: 7, ExpiresAt: expires},
						}
					}
					return d
				}

				started := make(chan struct{})
				gate := make(chan struct{})
				calls := 0
				providerDecision := decision()
				limiter := generationLimiter(t, 2, &admissionFuncProvider{admit: func() authority.LeaseDecision {
					calls++
					if calls == 1 {
						close(started)
					}
					<-gate
					return providerDecision
				}})
				first := asyncAdmission(t.Context(), limiter, "duplicate")
				<-started
				second := asyncAdmission(t.Context(), limiter, "duplicate")
				synctest.Wait()
				close(gate)
				original, duplicate := <-first, <-second
				require.NoError(t, original.err)
				require.NoError(t, duplicate.err)
				require.Equal(t, decision(), original.decision)
				require.Equal(t, decision(), duplicate.decision)
				for _, d := range []authority.LeaseDecision{providerDecision, original.decision, duplicate.decision} {
					d.Evidence.Attrs["key"] = "mutated"
					d.Evidence.QuotaPolicyRef.ID = "mutated"
					d.Evidence.EvidenceRefs[0].ObservationID = "mutated"
					if len(d.Leases) > 0 {
						d.Leases[0].LeaseID = "mutated"
					}
				}
				replayed, err := limiter.AdmitLease(t.Context(), authority.LeaseAdmission{RequestID: "duplicate", TTL: time.Second})
				require.NoError(t, err)
				require.Equal(t, decision(), replayed)
				require.Equal(t, 1, calls)
			})
		})
	}
}

func TestMaxActiveLimiter_SameIDWaitsForReleaseWithoutBlockingUnrelatedIDs(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		started := make(chan struct{}, 1)
		inner := &gatedConcurrency{releaseStart: started, releaseGate: gate}
		limiter := generationLimiter(t, 2, inner)
		first, err := limiter.AdmitLease(t.Context(), leaseAdmission("reused"))
		require.NoError(t, err)

		release := authority.LeaseRelease{LeaseID: first.LeaseID, RequestID: "reused"}
		released := make(chan error, 1)
		go func() { released <- limiter.ReleaseLease(t.Context(), release) }()
		<-started

		waiter := asyncAdmission(t.Context(), limiter, "reused")
		unrelated := asyncAdmission(t.Context(), limiter, "unrelated")
		synctest.Wait()
		admissionsWhileBlocked := inner.admitted()
		close(gate) // Let every worker exit even if an assertion below fails.
		require.Equal(t, uint64(2), admissionsWhileBlocked)
		other := <-unrelated
		require.NoError(t, other.err)
		require.Equal(t, authority.LeaseAllow, other.decision.Kind)
		require.NoError(t, <-released)
		next := <-waiter
		require.NoError(t, next.err)
		require.Equal(t, authority.LeaseAllow, next.decision.Kind)
		require.NotEqual(t, first.LeaseID, next.decision.LeaseID)

		// A late duplicate release for the old lease must not erase the new slot.
		require.NoError(t, limiter.ReleaseLease(t.Context(), release))
		replayed, err := limiter.AdmitLease(t.Context(), leaseAdmission("reused"))
		require.NoError(t, err)
		require.Equal(t, next.decision.LeaseID, replayed.LeaseID)
	})
}

type admissionOutcome struct {
	decision authority.LeaseDecision
	err      error
}

func asyncAdmission(ctx context.Context, p authority.ConcurrencyProvider, id string) <-chan admissionOutcome {
	out := make(chan admissionOutcome, 1)
	go func() {
		d, err := p.AdmitLease(ctx, leaseAdmission(id))
		out <- admissionOutcome{decision: d, err: err}
	}()
	return out
}
