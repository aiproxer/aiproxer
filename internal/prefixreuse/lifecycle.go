package prefixreuse

import (
	"context"
	"math"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"golang.org/x/sync/errgroup"
)

// Start belongs to PhasePublish, never candidate compilation. The caller must
// not supply a request lifetime; generation quiesce owns cancellation and joining.
func (s *Store) Start(ctx context.Context) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.retired || s.active || ctx.Err() != nil {
		s.RecordDecision(StoreStartRefused)
		return false
	}
	ctx, cancel := context.WithCancel(ctx)
	g, workerCtx := errgroup.WithContext(ctx)
	s.cancel = cancel
	s.workers = g
	s.active = true
	g.Go(func() error {
		return safety.Call(safety.BoundaryWorker, "prefix_reuse_expiry", func() error {
			defer cancel()
			defer s.Retire()
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-workerCtx.Done():
					return nil
				case <-ticker.C:
					err := safety.Call(safety.BoundaryWorker, "prefix_reuse_sweep", func() error {
						s.Sweep(workerCtx)
						return nil
					})
					if err != nil {
						s.Retire()
						cancel()
						if pe, ok := err.(*safety.PanicError); ok {
							safety.LogPanic(workerCtx, s.cfg.Logger, "prefix reuse expiry stopped", pe)
						}
						return err
					}
				}
			}
		})
	})
	return true
}

// Sweep checks local deadlines and rotates at most 128 read-only host row
// checks. Internal pins keep charges alive across unlocked authority calls.
// Direct invocation permits deterministic fake-clock tests; Start owns cadence.
func (s *Store) Sweep(ctx context.Context) {
	remaining := func() int {
		s.mu.Lock()
		defer s.unlockAndClose()
		if !s.active || s.closed {
			return 0
		}
		now := s.cfg.Now()
		for e := s.head; e != nil; e = e.next {
			if e.indexed && !s.fresh(e, now) {
				e.indexed = false
				s.stats.Expired++
				s.RecordDecision(Expired)
			}
			if e.staged && !s.fresh(e, now) {
				e.stale = true
			}
		}
		s.collect(now)
		return min(128, s.stats.Entries)
	}()
	for range remaining {
		if !s.sweepRow(ctx) {
			return
		}
	}
}

func (s *Store) sweepRow(ctx context.Context) bool {
	var e *entry
	var scope Scope
	var alive ScopeAlive
	stop := func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.active || s.closed || s.cursor == nil || ctx.Err() != nil {
			return true
		}
		e = s.cursor
		s.cursor = e.next
		if s.cursor == nil {
			s.cursor = s.head
		}
		if !e.indexed || e.refs == math.MaxInt {
			e = nil
			return false
		}
		e.refs++
		scope, alive = e.scope, s.alive
		return false
	}()
	if stop {
		return false
	}
	if e == nil {
		return true
	}
	now := time.Time{}
	defer func() {
		s.mu.Lock()
		defer s.unlockAndClose()
		e.refs--
		s.collect(now)
	}()
	live := alive(ctx, scope)
	func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		now = s.cfg.Now()
		if !live && e.indexed {
			e.indexed = false
			s.stats.Retired++
			s.RecordDecision(Retired)
		}
	}()
	return true
}

// RetireALeg composes with the existing host retirement observer. The host
// remains responsible for denying subsequent proof/receipt issuance for the row.
func (s *Store) RetireALeg(id string) {
	s.mu.Lock()
	defer s.unlockAndClose()
	if s.closed {
		return
	}
	now := time.Time{}
	if s.active {
		now = s.cfg.Now()
	}
	// Fence authority calls already in flight without retaining retirement IDs.
	if s.retirement == ^uint64(0) {
		s.active = false
	} else {
		s.retirement++
	}
	for e := s.head; e != nil; e = e.next {
		if e.scope.ALegID == id {
			e.stale = true
			if e.indexed {
				e.indexed = false
				s.stats.Retired++
				s.RecordDecision(Retired)
			}
		}
	}
	s.collect(now)
}

// Retire fences reuse at the generation swap without waiting for any reader.
// PhaseQuiesce must subsequently call Close to cancel and join the owned loop.
func (s *Store) Retire() {
	s.mu.Lock()
	defer s.unlockAndClose()
	s.retireLocked()
}

func (s *Store) retireLocked() {
	s.retired = true
	s.active = false
	for e := s.head; e != nil; e = e.next {
		e.indexed = false
		e.stale = true
	}
	s.collect(time.Time{})
}

// Close belongs to PhaseQuiesce: fence new operations, withdraw index ownership,
// cancel and join expiry work. Candidate/reader pins retain their charges until
// Discard/Release; Close never waits for a request or invalidates a live reader.
func (s *Store) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.closed = true
	s.retireLocked()
	cancel, workers := s.cancel, s.workers
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	var err error
	if workers != nil {
		err = workers.Wait()
	}
	s.mu.Lock()
	report := !s.joined
	s.joined = true
	s.cancel = nil
	s.workers = nil
	s.probe = nil
	s.confirm = nil
	s.alive = nil
	s.cfg.Now = time.Now
	s.releaseBase()
	s.mu.Unlock()
	s.drainCloses()
	if pe, ok := err.(*safety.PanicError); ok && report && pe.Operation() == "prefix_reuse_expiry" {
		safety.LogPanic(context.Background(), s.cfg.Logger, "prefix reuse expiry stopped", pe)
	}
}
