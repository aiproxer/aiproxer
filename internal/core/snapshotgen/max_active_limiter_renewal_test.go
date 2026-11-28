package snapshotgen_test

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/stretchr/testify/require"
)

type renewingConcurrency struct {
	gatedConcurrency
	admit func() authority.LeaseDecision
	renew func(authority.LeaseRenew) authority.LeaseDecision
}

func (p *renewingConcurrency) AdmitLease(context.Context, authority.LeaseAdmission) (authority.LeaseDecision, error) {
	return p.admit(), nil
}

func (p *renewingConcurrency) RenewLease(_ context.Context, in authority.LeaseRenew) (authority.LeaseDecision, error) {
	return p.renew(in), nil
}

func TestMaxActiveLimiter_RenewalRetainsSlotAfterOriginalExpiry(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		setID      string
		generation int64
	}{
		{name: "TTL-only", generation: 1},
		{name: "atomic set", setID: "set", generation: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				base := time.Now()
				provider := &renewingConcurrency{
					admit: func() authority.LeaseDecision {
						d := authority.LeaseDecision{
							Kind: authority.LeaseAllow, LeaseID: "primary", SetID: tc.setID,
							Generation: 1, ExpiresAt: base.Add(10 * time.Second),
						}
						if tc.setID != "" {
							d.Leases = []authority.LeaseOccupancy{
								{LeaseID: "other", RuleID: "first", Generation: 1, ExpiresAt: d.ExpiresAt},
								{LeaseID: "primary", RuleID: "second", Generation: 1, ExpiresAt: d.ExpiresAt},
							}
						}
						return d
					},
					renew: func(in authority.LeaseRenew) authority.LeaseDecision {
						return authority.LeaseDecision{
							Kind: authority.LeaseAllow, LeaseID: in.LeaseID, SetID: in.SetID,
							Generation: tc.generation, ExpiresAt: base.Add(20 * time.Second),
						}
					},
				}
				coord := generationCoordinator(t, 1, provider)
				first, err := coord.Admit(t.Context(), remediationAdmit("request"))
				require.NoError(t, err)
				<-time.After(5 * time.Second)
				_, err = coord.RenewLease(t.Context(), authority.LeaseRenew{
					LeaseID: first.Lease.LeaseID, SetID: tc.setID, RequestID: "request", ExpectedGeneration: 1,
				})
				require.NoError(t, err)

				<-time.After(6 * time.Second)
				overflow, err := coord.Concurrency.AdmitLease(t.Context(), leaseAdmission("overflow"))
				require.NoError(t, err)
				require.Equal(t, authority.LeaseDeny, overflow.Kind)
				replay, err := coord.Admit(t.Context(), remediationAdmit("request"))
				require.NoError(t, err)
				require.Equal(t, tc.setID, replay.Lease.SetID)
				require.Equal(t, tc.generation, replay.Lease.Generation)
				require.True(t, base.Add(20*time.Second).Equal(replay.Lease.ExpiresAt))
				require.Len(t, replay.Lease.Leases, len(first.Lease.Leases))
				for i, member := range replay.Lease.Leases {
					require.Equal(t, first.Lease.Leases[i].RuleID, member.RuleID)
					require.Equal(t, first.Lease.Leases[i].LeaseID, member.LeaseID)
					require.Equal(t, tc.generation, member.Generation)
					require.True(t, replay.Lease.ExpiresAt.Equal(member.ExpiresAt))
				}

				<-time.After(10 * time.Second)
				afterExpiry, err := coord.Concurrency.AdmitLease(t.Context(), leaseAdmission("after-expiry"))
				require.NoError(t, err)
				require.Equal(t, authority.LeaseAllow, afterExpiry.Kind)
			})
		})
	}
}

func TestMaxActiveLimiter_LateRenewalDoesNotUpdateReadmittedRequest(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		started, finish := make(chan struct{}), make(chan struct{})
		base := time.Now()
		provider := &renewingConcurrency{
			admit: func() authority.LeaseDecision {
				return authority.LeaseDecision{Kind: authority.LeaseAllow, LeaseID: "reused", Generation: 1, ExpiresAt: time.Now().Add(10 * time.Second)}
			},
			renew: func(in authority.LeaseRenew) authority.LeaseDecision {
				close(started)
				<-finish
				return authority.LeaseDecision{Kind: authority.LeaseAllow, LeaseID: in.LeaseID, Generation: 2, ExpiresAt: base.Add(time.Minute)}
			},
		}
		limiter := generationLimiter(t, 1, provider)
		first, err := limiter.AdmitLease(t.Context(), leaseAdmission("request"))
		require.NoError(t, err)
		renewed := make(chan error, 1)
		go func() {
			_, err := limiter.RenewLease(t.Context(), authority.LeaseRenew{
				LeaseID: first.LeaseID, RequestID: "request", ExpectedGeneration: 1,
			})
			renewed <- err
		}()
		<-started
		<-time.After(11 * time.Second)
		overflow, overflowErr := limiter.AdmitLease(t.Context(), leaseAdmission("overflow"))
		releaseErr := limiter.ReleaseLease(t.Context(), authority.LeaseRelease{LeaseID: first.LeaseID, RequestID: "request"})
		next, readmitErr := limiter.AdmitLease(t.Context(), leaseAdmission("request"))
		close(finish)
		require.NoError(t, <-renewed)
		require.NoError(t, overflowErr)
		require.Equal(t, authority.LeaseDeny, overflow.Kind, "do not reap the slot while the provider renewal is in flight")
		require.NoError(t, releaseErr)
		require.NoError(t, readmitErr)
		require.Equal(t, authority.LeaseAllow, next.Kind)
		replay, err := limiter.AdmitLease(t.Context(), leaseAdmission("request"))
		require.NoError(t, err)
		require.Equal(t, next, replay, "late result must not alter the replacement even if lease identity was reused")
	})
}
