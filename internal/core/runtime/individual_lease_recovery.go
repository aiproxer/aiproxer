package runtime

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
)

const (
	individualLeaseRetryInterval = time.Second
	individualLeaseRetryLimit    = 4
	// individualLeasePendingLimit bounds queued release retries. Each entry
	// pins its admitting coordinator and executable resolution, so an
	// unbounded queue grows memory at request rate for the whole authority
	// outage. Shed entries rely on lease TTL expiry in the store, which the
	// recovery confirmation already treats as ended.
	individualLeasePendingLimit = 4096
)

// IndividualLeaseRecovery retries failed releases using the admitting coordinator.
// The process owns it across reloads; the request's live reference protects that
// coordinator until all leases in its batch are confirmed ended.
type IndividualLeaseRecovery struct {
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	log    *slog.Logger

	mu       sync.Mutex
	pending  []individualLeaseCleanup
	inFlight chan struct{}
	calls    sync.WaitGroup
}

type individualLeaseCleanup struct {
	coord    *authoritycoord.RequestCoordinator
	release  authority.LeaseRelease
	resolved func()
}

// StartIndividualLeaseRecovery starts the process-owned retry loop.
func StartIndividualLeaseRecovery(log *slog.Logger) *IndividualLeaseRecovery {
	ctx, cancel := context.WithCancel(context.Background())
	r := &IndividualLeaseRecovery{
		ctx: ctx, cancel: cancel, done: make(chan struct{}), log: log,
		inFlight: make(chan struct{}, individualLeaseRetryLimit),
	}
	go r.run()
	return r
}

// Close cancels and joins the recovery loop and its in-flight calls.
func (r *IndividualLeaseRecovery) Close() error {
	return r.Shutdown(context.Background())
}

// Shutdown cancels recovery and waits for the loop and calls within ctx.
func (r *IndividualLeaseRecovery) Shutdown(ctx context.Context) error {
	r.cancel()
	select {
	case <-r.done:
		return nil
	case <-ctx.Done():
		select {
		case <-r.done:
			return nil
		default:
			return ctx.Err()
		}
	}
}

func (r *IndividualLeaseRecovery) take(st *requestAuthorityState, coord *authoritycoord.RequestCoordinator, releases []authority.LeaseRelease) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	if r.ctx.Err() != nil {
		r.mu.Unlock()
		return false
	}
	accepted := 0
	for _, release := range releases {
		if len(r.pending) >= individualLeasePendingLimit {
			continue
		}
		r.pending = append(r.pending, individualLeaseCleanup{
			coord: coord, release: release, resolved: st.holdExecutableResolution(),
		})
		accepted++
	}
	r.mu.Unlock()
	if r.log != nil {
		r.log.Warn("individual concurrency lease release pending recovery", "leases", len(releases), "shed", len(releases)-accepted)
	}
	return true
}

func (r *IndividualLeaseRecovery) run() {
	defer func() {
		r.calls.Wait()
		close(r.done)
	}()
	ticker := time.NewTicker(individualLeaseRetryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-ticker.C:
			r.retry()
		}
	}
}

func (r *IndividualLeaseRecovery) retry() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ctx.Err() != nil {
		return
	}
	for range min(len(r.pending), cap(r.inFlight)-len(r.inFlight)) {
		job := r.pending[0]
		r.pending[0] = individualLeaseCleanup{}
		r.pending = r.pending[1:]
		r.inFlight <- struct{}{}
		r.calls.Add(1)
		go r.recoverLease(job)
	}
	if len(r.pending) == 0 {
		// Release the backing array instead of retaining its high-water mark
		// for the process lifetime.
		r.pending = nil
	}
}

func (r *IndividualLeaseRecovery) recoverLease(job individualLeaseCleanup) {
	// A stalled call owns its slot and generation reference until it returns.
	defer r.calls.Done()
	defer func() { <-r.inFlight }()
	resolvedAttempted := false
	defer func() {
		if recovered := recover(); recovered != nil {
			pe := safety.Capture(safety.BoundaryWorker, "individual_lease_recovery", recovered)
			safety.LogPanic(r.ctx, r.log, "individual lease recovery panicked; shedding lease to TTL expiry", pe, slog.String("lease", job.release.LeaseID))
			if !resolvedAttempted && job.resolved != nil {
				_ = safety.Call(safety.BoundaryWorker, "individual_lease_recovery_resolve", func() error {
					job.resolved()
					return nil
				})
			}
		}
	}()
	if r.ctx.Err() == nil && job.coord.RecoverIndividualLease(r.ctx, job.release) && r.ctx.Err() == nil {
		resolvedAttempted = true
		job.resolved()
		return
	}
	r.mu.Lock()
	if len(r.pending) >= individualLeasePendingLimit {
		r.mu.Unlock()
		// Shed explicitly: release the pinned resolution instead of growing
		// the queue without bound. The lease expires by TTL in the store.
		if r.log != nil {
			r.log.Warn("individual concurrency lease release recovery shed", "lease", job.release.LeaseID)
		}
		resolvedAttempted = true
		job.resolved()
		return
	}
	r.pending = append(r.pending, job)
	r.mu.Unlock()
}
