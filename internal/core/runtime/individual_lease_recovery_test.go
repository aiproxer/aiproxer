package runtime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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

func TestIndividualLeaseRecovery_PendingCapShedsBeyondLimit(t *testing.T) {
	recovery := &IndividualLeaseRecovery{
		ctx: context.Background(), done: make(chan struct{}),
		inFlight: make(chan struct{}, individualLeaseRetryLimit),
	}
	st := &requestAuthorityState{ExecutableGen: &snapshotgen.ExecutableGeneration{}}
	coord := &authoritycoord.RequestCoordinator{Concurrency: &generationHandoffLease{}}

	releases := make([]authority.LeaseRelease, individualLeasePendingLimit+1000)
	for i := range releases {
		releases[i] = authority.LeaseRelease{LeaseID: fmt.Sprintf("lease-%d", i), RequestID: "request"}
	}
	if !recovery.take(st, coord, releases) {
		t.Fatal("take rejected the batch")
	}
	if len(recovery.pending) != individualLeasePendingLimit {
		t.Fatalf("pending = %d, want cap %d (shed entries must not queue)", len(recovery.pending), individualLeasePendingLimit)
	}
	if got := st.executableReconciliations.Load(); got != individualLeasePendingLimit {
		t.Fatalf("outstanding resolution holds = %d, want %d (shed entries must not hold)", got, individualLeasePendingLimit)
	}
}

func TestIndividualLeaseRecovery_RequeueShedReleasesHold(t *testing.T) {
	recovery := &IndividualLeaseRecovery{
		ctx: context.Background(), done: make(chan struct{}),
		inFlight: make(chan struct{}, individualLeaseRetryLimit),
	}
	st := &requestAuthorityState{ExecutableGen: &snapshotgen.ExecutableGeneration{}}
	failing := &generationHandoffLease{releaseErr: errors.New("authority store unavailable")}
	coord := &authoritycoord.RequestCoordinator{Concurrency: failing, CleanupTimeout: time.Hour}

	queued := make([]authority.LeaseRelease, individualLeasePendingLimit)
	for i := range queued {
		queued[i] = authority.LeaseRelease{LeaseID: fmt.Sprintf("queued-%d", i), RequestID: "request"}
	}
	if !recovery.take(st, coord, queued) {
		t.Fatal("take rejected the queued batch")
	}
	job := individualLeaseCleanup{
		coord: coord, release: authority.LeaseRelease{LeaseID: "shed-me", RequestID: "request"},
		resolved: st.holdExecutableResolution(),
	}
	// Mirror retry(): the job owns an in-flight slot for its duration.
	recovery.inFlight <- struct{}{}
	recovery.calls.Add(1)
	recovery.recoverLease(job)

	if len(recovery.pending) != individualLeasePendingLimit {
		t.Fatalf("pending = %d, want cap %d (failed job must not requeue past the cap)", len(recovery.pending), individualLeasePendingLimit)
	}
	if got := st.executableReconciliations.Load(); got != individualLeasePendingLimit {
		t.Fatalf("outstanding resolution holds = %d, want %d (shed job must release its hold)", got, individualLeasePendingLimit)
	}
}

type panickingLeaseLogHandler struct{}

func (panickingLeaseLogHandler) Enabled(context.Context, slog.Level) bool { return true }

func (panickingLeaseLogHandler) Handle(context.Context, slog.Record) error {
	panic("log sink boom")
}

func (h panickingLeaseLogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }

func (h panickingLeaseLogHandler) WithGroup(string) slog.Handler { return h }

func TestIndividualLeaseRecovery_PanicDuringShedLoggingStillReleasesHold(t *testing.T) {
	recovery := &IndividualLeaseRecovery{
		ctx: context.Background(), done: make(chan struct{}),
		inFlight: make(chan struct{}, individualLeaseRetryLimit),
	}
	st := &requestAuthorityState{ExecutableGen: &snapshotgen.ExecutableGeneration{}}
	failing := &generationHandoffLease{releaseErr: errors.New("authority store unavailable")}
	coord := &authoritycoord.RequestCoordinator{Concurrency: failing, CleanupTimeout: time.Hour}

	queued := make([]authority.LeaseRelease, individualLeasePendingLimit)
	for i := range queued {
		queued[i] = authority.LeaseRelease{LeaseID: fmt.Sprintf("queued-%d", i), RequestID: "request"}
	}
	if !recovery.take(st, coord, queued) {
		t.Fatal("take rejected the queued batch")
	}
	recovery.log = slog.New(panickingLeaseLogHandler{})
	job := individualLeaseCleanup{
		coord: coord, release: authority.LeaseRelease{LeaseID: "panic-shed-me", RequestID: "request"},
		resolved: st.holdExecutableResolution(),
	}
	// Mirror retry(): the job owns an in-flight slot for its duration.
	recovery.inFlight <- struct{}{}
	recovery.calls.Add(1)
	// The shed path's Warn log panics; recovery must contain it and still
	// release the job's generation hold exactly once.
	recovery.recoverLease(job)

	if len(recovery.pending) != individualLeasePendingLimit {
		t.Fatalf("pending = %d, want cap %d (panicked job must shed, not requeue)", len(recovery.pending), individualLeasePendingLimit)
	}
	if got := st.executableReconciliations.Load(); got != individualLeasePendingLimit {
		t.Fatalf("outstanding resolution holds = %d, want %d (panicked shed job must release its hold)", got, individualLeasePendingLimit)
	}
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
