package runtime

import (
	"context"
	"sync"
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
	// mu guards attempts: the heartbeat worker records renewals on its own
	// goroutine while the test asserts on the recorded attempts.
	mu       sync.Mutex
	attempts []time.Time
}

func (c *fixedExpiryHeartbeatConcurrency) RenewLease(_ context.Context, in authority.LeaseRenew) (authority.LeaseDecision, error) {
	now := time.Now()
	c.mu.Lock()
	c.attempts = append(c.attempts, now)
	c.mu.Unlock()
	return authority.LeaseDecision{
		Kind:       authority.LeaseAllow,
		LeaseID:    in.LeaseID,
		Generation: in.ExpectedGeneration,
		ExpiresAt:  c.expiresAt,
		TTL:        in.TTL,
	}, nil
}

// attemptTimes copies the recorded renewals so assertions never read the
// slice the heartbeat worker appends to.
func (c *fixedExpiryHeartbeatConcurrency) attemptTimes() []time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Time(nil), c.attempts...)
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
		require.Empty(t, provider.attemptTimes())
		<-time.After(2 * time.Millisecond)
		synctest.Wait()
		require.Equal(t, []time.Time{base.Add(30 * time.Millisecond)}, provider.attemptTimes())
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
		attempts := provider.attemptTimes()
		require.GreaterOrEqual(t, len(attempts), 3, "must retry while the lease is viable")
		require.LessOrEqual(t, len(attempts), 6, "must not amplify store traffic across a full renewal window")
		require.Equal(t, base.Add(45*time.Second), attempts[0])
		for i := 1; i < len(attempts); i++ {
			require.GreaterOrEqual(t, attempts[i].Sub(attempts[i-1]), time.Second)
		}
		<-time.After(2 * time.Millisecond)
		synctest.Wait()
		attempts = provider.attemptTimes()
		require.Equal(t, expires, attempts[len(attempts)-1], "observe expiry at the deadline")
	})
}
