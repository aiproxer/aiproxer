package runtime

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/internal/core/snapshotgen"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
)

func TestIndividualLeaseRecovery_StalledProvider(t *testing.T) {
	for _, operation := range []string{"release", "query"} {
		t.Run(operation, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				recovery := StartIndividualLeaseRecovery(nil)
				stalled := &stalledLeaseRecoveryProvider{
					operation: operation, started: make(chan struct{}), unblock: make(chan struct{}),
				}
				unblock := sync.OnceFunc(func() { close(stalled.unblock) })
				t.Cleanup(func() {
					unblock()
					_ = recovery.Close()
				})
				stuck := queueRecoveryLease(t, recovery, stalled, "stuck")
				select {
				case <-stalled.started:
				case <-time.After(2 * individualLeaseRetryInterval):
					t.Fatal("recovery did not reach the stalled provider")
				}

				healthyStarted := make(chan struct{})
				healthy := queueRecoveryLease(t, recovery, &generationHandoffLease{
					beforeRelease: func() { close(healthyStarted) },
				}, "healthy")
				select {
				case <-healthyStarted:
				case <-time.After(2 * individualLeaseRetryInterval):
					t.Error("stalled attempt blocked the healthy provider")
				}
				synctest.Wait()
				if healthy.LiveRefs() != 0 || stuck.LiveRefs() != 1 || stalled.calls != 1 {
					t.Errorf("healthy refs=%d, stuck refs=%d, stalled calls=%d, want 0, 1, 1",
						healthy.LiveRefs(), stuck.LiveRefs(), stalled.calls)
				}

				ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
				defer cancel()
				if err := recovery.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("shutdown while provider is stalled: %v", err)
				}
				unblock()
				if err := recovery.Shutdown(t.Context()); err != nil {
					t.Fatalf("shutdown after provider returns: %v", err)
				}
				if !errors.Is(stalled.ctx.Err(), context.Canceled) || stuck.LiveRefs() != 1 {
					t.Fatalf("provider context error = %v, unresolved refs = %d", stalled.ctx.Err(), stuck.LiveRefs())
				}
			})
		})
	}
}

func queueRecoveryLease(t *testing.T, recovery *IndividualLeaseRecovery, provider authority.ConcurrencyProvider, leaseID string) *snapshotgen.ExecutableGeneration {
	t.Helper()
	gen := &snapshotgen.ExecutableGeneration{}
	gen.Retain()
	st := &requestAuthorityState{ExecutableGen: gen}
	coord := &authoritycoord.RequestCoordinator{Concurrency: provider, CleanupTimeout: time.Hour}
	if !recovery.take(st, coord, []authority.LeaseRelease{{LeaseID: leaseID, RequestID: "request"}}) {
		t.Fatal("recovery rejected lease")
	}
	st.releaseBoundExecutable()
	return gen
}

type stalledLeaseRecoveryProvider struct {
	generationHandoffLease
	operation string
	started   chan struct{}
	unblock   chan struct{}
	calls     int
	ctx       context.Context
}

func (p *stalledLeaseRecoveryProvider) ReleaseLease(ctx context.Context, _ authority.LeaseRelease) error {
	if p.operation == "release" {
		p.stall(ctx)
	}
	return errors.New("release unavailable")
}

func (p *stalledLeaseRecoveryProvider) QueryLeases(ctx context.Context, _ authority.LeaseQuery) (authority.LeasePage, error) {
	if p.operation == "query" {
		p.stall(ctx)
	}
	return authority.LeasePage{}, ctx.Err()
}

func (p *stalledLeaseRecoveryProvider) stall(ctx context.Context) {
	p.calls++
	p.ctx = ctx
	if p.calls == 1 {
		close(p.started)
	}
	<-p.unblock
}
