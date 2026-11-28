package runtime

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/stretchr/testify/require"
)

type fixedExpiryHeartbeatConcurrency struct {
	authority.ConcurrencyProvider
	expiresAt time.Time
	attempts  []time.Time
}

func (c *fixedExpiryHeartbeatConcurrency) RenewLease(_ context.Context, in authority.LeaseRenew) (authority.LeaseDecision, error) {
	c.attempts = append(c.attempts, time.Now())
	return authority.LeaseDecision{
		Kind:       authority.LeaseAllow,
		LeaseID:    in.LeaseID,
		Generation: in.ExpectedGeneration,
		ExpiresAt:  c.expiresAt,
		TTL:        in.TTL,
	}, nil
}

func startFixedExpiryHeartbeat(t *testing.T, expires time.Time, renewBefore time.Duration) *fixedExpiryHeartbeatConcurrency {
	t.Helper()
	provider := &fixedExpiryHeartbeatConcurrency{expiresAt: expires}
	ex := &Executor{
		AccountingRuntime: AccountingRuntime{
			RequestCoordinator: &authoritycoord.RequestCoordinator{Concurrency: provider},
		},
	}
	st := &requestAuthorityState{
		RequestID:       "req-fixed-expiry",
		LeaseID:         "lease-fixed-expiry",
		LeaseGeneration: 1,
		LeaseExpiresAt:  expires,
		RenewBefore:     renewBefore,
		LeaseTTL:        time.Minute,
	}
	ex.startLeaseHeartbeat(t.Context(), st)
	t.Cleanup(func() { ex.stopLeaseHeartbeat(st) })
	return provider
}

func TestLeaseHeartbeat_FirstRenewalHonorsShortLeaseDeadline(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		base := time.Now()
		provider := startFixedExpiryHeartbeat(t, base.Add(50*time.Millisecond), 20*time.Millisecond)
		<-time.After(29 * time.Millisecond)
		synctest.Wait()
		require.Empty(t, provider.attempts)
		<-time.After(2 * time.Millisecond)
		synctest.Wait()
		require.Equal(t, []time.Time{base.Add(30 * time.Millisecond)}, provider.attempts)
	})
}

func TestLeaseHeartbeat_UnchangedExpiryRenewalStaysBounded(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		base := time.Now()
		expires := base.Add(time.Minute)
		provider := startFixedExpiryHeartbeat(t, expires, 15*time.Second)
		<-time.After(time.Minute - time.Millisecond)
		synctest.Wait()
		require.GreaterOrEqual(t, len(provider.attempts), 3, "must retry while the lease is viable")
		require.LessOrEqual(t, len(provider.attempts), 6, "must not amplify store traffic across a full renewal window")
		require.Equal(t, base.Add(45*time.Second), provider.attempts[0])
		for i := 1; i < len(provider.attempts); i++ {
			require.GreaterOrEqual(t, provider.attempts[i].Sub(provider.attempts[i-1]), time.Second)
		}
		<-time.After(2 * time.Millisecond)
		synctest.Wait()
		require.Equal(t, expires, provider.attempts[len(provider.attempts)-1], "observe expiry at the deadline")
	})
}
