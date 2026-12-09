package runtime

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	terminalworkapp "github.com/aiproxer/aiproxer/internal/core/terminalwork/app"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
)

// leaseHeartbeat owns one request-scoped renew loop. Stop is idempotent.
type leaseHeartbeat struct {
	stopOnce sync.Once
	stopCh   chan struct{}
	doneCh   chan struct{}
	degraded atomic.Bool
}

func newLeaseHeartbeat() *leaseHeartbeat {
	return &leaseHeartbeat{
		stopCh: make(chan struct{}),
		doneCh: make(chan struct{}),
	}
}

func (h *leaseHeartbeat) Stop() {
	if h == nil {
		return
	}
	h.stopOnce.Do(func() { close(h.stopCh) })
	<-h.doneCh
}

func (h *leaseHeartbeat) Degraded() bool {
	return h != nil && h.degraded.Load()
}

func (e *Executor) startLeaseHeartbeat(parent context.Context, st *requestAuthorityState) {
	coord := e.requestCoordinatorFor(st)
	if e == nil || st == nil || coord == nil || coord.Concurrency == nil {
		return
	}
	targets := append([]leaseRenewTarget(nil), st.LeaseTargets...)
	if len(targets) == 0 {
		leaseID := st.LeaseID
		if leaseID == "" {
			leaseID = st.Decision.Lease.LeaseID
		}
		if leaseID == "" && st.LeaseSetID == "" {
			return
		}
		gen := st.LeaseGeneration
		if gen == 0 {
			gen = st.Decision.Lease.Generation
		}
		expires := st.LeaseExpiresAt
		if expires.IsZero() {
			expires = st.Decision.Lease.ExpiresAt
		}
		targets = []leaseRenewTarget{{
			LeaseID:         leaseID,
			Generation:      gen,
			ExpiresAt:       expires,
			RenewBefore:     st.RenewBefore,
			TTL:             st.LeaseTTL,
			FailureBehavior: st.FailureBehavior,
		}}
	}

	defaultRenewBefore := st.RenewBefore
	if defaultRenewBefore <= 0 {
		defaultRenewBefore = st.Decision.Lease.RenewBefore
	}
	if defaultRenewBefore <= 0 {
		defaultRenewBefore = e.ConcurrencyRenewBefore
	}
	if defaultRenewBefore <= 0 {
		defaultRenewBefore = 15 * time.Second
	}
	defaultTTL := st.LeaseTTL
	if defaultTTL <= 0 {
		defaultTTL = st.Decision.Lease.TTL
	}
	if defaultTTL <= 0 {
		defaultTTL = e.ConcurrencyLeaseTTL
	}
	if defaultTTL <= 0 {
		defaultTTL = time.Minute
	}
	defaultFB := st.FailureBehavior
	if defaultFB == "" {
		defaultFB = st.Decision.Lease.FailureBehavior
	}
	if defaultFB == "" {
		defaultFB = authority.FailureFailClosed
	}

	for i := range targets {
		if targets[i].RenewBefore <= 0 {
			targets[i].RenewBefore = defaultRenewBefore
		}
		if targets[i].TTL <= 0 {
			targets[i].TTL = defaultTTL
		}
		if targets[i].FailureBehavior == "" {
			targets[i].FailureBehavior = defaultFB
		}
	}

	st.LeaseTargets = targets
	st.LeaseIDs = make([]string, 0, len(targets))
	for _, t := range targets {
		st.LeaseIDs = append(st.LeaseIDs, t.LeaseID)
	}
	if st.LeaseID == "" && len(targets) > 0 {
		st.LeaseID = targets[0].LeaseID
		st.LeaseGeneration = targets[0].Generation
		st.LeaseExpiresAt = targets[0].ExpiresAt
	}
	if st.RenewBefore <= 0 {
		st.RenewBefore = targets[0].RenewBefore
	}
	if st.LeaseTTL <= 0 {
		st.LeaseTTL = targets[0].TTL
	}
	if st.FailureBehavior == "" {
		st.FailureBehavior = targets[0].FailureBehavior
	}

	hb := newLeaseHeartbeat()
	cfg := leaseHeartbeatRenewConfig{
		coord:           coord,
		requestID:       st.RequestID,
		setID:           st.LeaseSetID,
		cleanupTimeout:  e.leaseCleanupTimeout(st),
		defaultTTL:      defaultTTL,
		defaultRenew:    defaultRenewBefore,
		defaultBehavior: defaultFB,
	}
	// Attach only after every fallible setup step, so a setup panic cannot leave
	// a heartbeat handle whose worker was never started (Stop would block forever).
	st.attachLeaseHeartbeat(hb)
	go e.runLeaseHeartbeat(parent, st, hb, cfg, targets, st.LeaseGeneration)
}

type leaseHeartbeatRenewConfig struct {
	coord           *authoritycoord.RequestCoordinator
	requestID       string
	setID           string
	cleanupTimeout  time.Duration
	defaultTTL      time.Duration
	defaultRenew    time.Duration
	defaultBehavior authority.FailureBehavior
}

// runLeaseHeartbeat keeps the last published renewal state across retries of
// the worker loop, including failures outside the guarded renewal tick.
func (e *Executor) runLeaseHeartbeat(parent context.Context, st *requestAuthorityState, hb *leaseHeartbeat, cfg leaseHeartbeatRenewConfig, targets []leaseRenewTarget, setGen int64) {
	defer close(hb.doneCh)
	live := append([]leaseRenewTarget(nil), targets...)
	noProgress := false
	var parentDone <-chan struct{}
	run := func() error {
		parentDone = parent.Done()
		for {
			deadline := nextRenewDeadline(live)
			wait := max(time.Until(deadline), 0)
			if noProgress && wait == 0 {
				wait = noProgressRenewWait(live)
			}
			if !waitLeaseHeartbeat(hb.stopCh, parentDone, wait) {
				return nil
			}

			tick := renewLeaseHeartbeatTick(parent, leaseHeartbeatTickInput{
				coord:           cfg.coord,
				st:              st,
				requestID:       cfg.requestID,
				setID:           cfg.setID,
				cleanupTimeout:  cfg.cleanupTimeout,
				defaultTTL:      cfg.defaultTTL,
				defaultRenew:    cfg.defaultRenew,
				defaultBehavior: cfg.defaultBehavior,
				live:            live,
				setGen:          setGen,
			})
			if tick.degraded {
				hb.degraded.Store(true)
			}
			if tick.panicErr != nil {
				e.reportLeaseHeartbeatFailure(parent, st, tick.panicErr)
			}
			if tick.failClosed {
				e.failClosedRetireLeaseSet(parent, st)
				return nil
			}
			live = tick.live
			setGen = tick.setGen
			noProgress = !tick.failOpen && !nextRenewDeadline(live).After(deadline)
			if tick.failOpen && !waitLeaseHeartbeat(hb.stopCh, parentDone, minFailOpenRetry(live, cfg.defaultRenew)) {
				return nil
			}
		}
	}

	for {
		select {
		case <-hb.stopCh:
			return
		default:
		}
		err := safety.Call(safety.BoundaryWorker, "lease_heartbeat_worker", run)
		if err == nil {
			return
		}
		hb.degraded.Store(true)
		e.reportLeaseHeartbeatFailure(parent, st, err)
		if leaseRenewTargetsRequireFailClosed(live, cfg.setID, cfg.defaultBehavior) {
			e.failClosedRetireLeaseSet(parent, st)
			return
		}
		// If Done itself panicked, a nil parentDone lets Stop interrupt
		// backoff. The next guarded run resolves Done again before renewal.
		if !waitLeaseHeartbeat(hb.stopCh, parentDone, minFailOpenRetry(live, cfg.defaultRenew)) {
			return
		}
	}
}

// waitLeaseHeartbeat checks shutdown again after a timer fires, since select
// may pick the timer when stop or cancellation is also ready.
func waitLeaseHeartbeat(stop, done <-chan struct{}, wait time.Duration) bool {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-stop:
		return false
	case <-done:
		return false
	case <-timer.C:
	}
	select {
	case <-stop:
		return false
	case <-done:
		return false
	default:
		return true
	}
}

const leaseRenewFailClosedReason = "renew_fail_closed"

// failClosedRetireLeaseSet terminalizes a heartbeat whose renewal state is
// unknown. Every step is its own panic boundary so one failure cannot skip
// cancellation. It never releases the lease: release stays owned by the
// existing terminal path, which sees the durable intent instead.
func (e *Executor) failClosedRetireLeaseSet(parent context.Context, st *requestAuthorityState) {
	if st == nil {
		return
	}
	if err := safety.Call(safety.BoundaryWorker, "lease_heartbeat_mark_uncertain", func() error {
		return e.markLeaseSetUncertain(parent, st)
	}); err != nil {
		st.recordLeaseSetUncertainErr(err)
		e.reportLeaseHeartbeatFailure(parent, st, err)
	}
	if err := safety.Call(safety.BoundaryWorker, "lease_heartbeat_accept_release_intent", func() error {
		return e.acceptLeaseSetReleaseIntent(parent, st, leaseRenewFailClosedReason)
	}); err != nil {
		st.recordLeaseSetReleaseAcceptErr(err)
		e.reportLeaseHeartbeatFailure(parent, st, err)
	}
	err := safety.Call(safety.BoundaryWorker, "lease_heartbeat_cancel_request", func() error {
		if st.cancelRequest != nil {
			st.cancelRequest()
		}
		return nil
	})
	e.reportLeaseHeartbeatFailure(parent, st, err)
}

func (e *Executor) reportLeaseHeartbeatFailure(ctx context.Context, st *requestAuthorityState, err error) {
	if e == nil || e.Log == nil || err == nil {
		return
	}
	callID := ""
	if st != nil {
		callID = strings.TrimSpace(st.TraceID)
		if callID == "" {
			callID = strings.TrimSpace(st.RequestID)
		}
	}
	_ = safety.Call(safety.BoundaryWorker, "lease_heartbeat_panic_log", func() error {
		opts := diag.AttrOpts{CallID: callID}
		if pe, ok := errors.AsType[*safety.PanicError](err); ok {
			attrs := diag.IsolatedCrashAttrs(ctx, pe, diag.CrashAttrOpts{AttrOpts: opts})
			e.Log.LogAttrs(ctx, slog.LevelError, "executor: isolated panic in request lease heartbeat", diag.AppendIsolatedCrashStack(attrs, pe)...)
		} else if errors.Is(err, terminalworkapp.ErrAppendRecoveryFull) {
			e.Log.LogAttrs(ctx, slog.LevelWarn, "executor: lease heartbeat release intent skipped because recovery queue is full", diag.Attrs(ctx, opts)...)
		}
		return nil
	})
}

// leaseRenewTargetsRequireFailClosed applies the configured renewal policy to
// an unknown outcome: a lease set uses its primary target's policy, a
// multi-lease tick is fail-closed when any member requires it.
func leaseRenewTargetsRequireFailClosed(targets []leaseRenewTarget, setID string, defaultBehavior authority.FailureBehavior) bool {
	if setID != "" && len(targets) > 0 {
		behavior := targets[0].FailureBehavior
		if behavior == "" {
			behavior = defaultBehavior
		}
		return behavior == authority.FailureFailClosed
	}
	for _, target := range targets {
		behavior := target.FailureBehavior
		if behavior == "" {
			behavior = defaultBehavior
		}
		if behavior == authority.FailureFailClosed {
			return true
		}
	}
	return defaultBehavior == authority.FailureFailClosed
}

type leaseHeartbeatTickInput struct {
	coord           *authoritycoord.RequestCoordinator
	st              *requestAuthorityState
	requestID       string
	setID           string
	cleanupTimeout  time.Duration
	defaultTTL      time.Duration
	defaultRenew    time.Duration
	defaultBehavior authority.FailureBehavior
	live            []leaseRenewTarget
	setGen          int64
}

type leaseHeartbeatTick struct {
	live       []leaseRenewTarget
	setGen     int64
	degraded   bool
	failClosed bool
	failOpen   bool
	panicErr   *safety.PanicError
}

// renewLeaseHeartbeatTick is one guarded renewal unit. An unexpected panic is
// classified by the configured renewal policy and leaves the last known-good
// targets and generation untouched, so a successful renewal is never
// published speculatively and nothing is released.
func renewLeaseHeartbeatTick(parent context.Context, input leaseHeartbeatTickInput) (result leaseHeartbeatTick) {
	result.live = input.live
	result.setGen = input.setGen
	defer func() {
		if value := recover(); value != nil {
			required := leaseRenewTargetsRequireFailClosed(input.live, input.setID, input.defaultBehavior)
			result = leaseHeartbeatTick{
				live:       input.live,
				setGen:     input.setGen,
				degraded:   true,
				failClosed: required,
				failOpen:   !required,
				panicErr:   safety.Capture(safety.BoundaryWorker, "lease_heartbeat_renew", value),
			}
		}
	}()

	// The cleanup context is detached from the caller's cancellation so a
	// terminal stop cannot abort a renewal whose outcome is already durable,
	// and it is always cancelled on every return and panic path.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(parent), input.cleanupTimeout)
	defer cancel()

	live := append([]leaseRenewTarget(nil), input.live...)
	setGen := input.setGen
	if input.setID != "" {
		primary := live[0]
		ttl := primary.TTL
		if ttl <= 0 {
			ttl = input.defaultTTL
		}
		renewBefore := primary.RenewBefore
		if renewBefore <= 0 {
			renewBefore = input.defaultRenew
		}
		dec, err := input.coord.RenewLease(rctx, authority.LeaseRenew{
			SetID:              input.setID,
			LeaseID:            input.st.LeaseID,
			RequestID:          input.requestID,
			ExpectedGeneration: setGen,
			TTL:                ttl,
			RenewBefore:        renewBefore,
		})
		behavior := primary.FailureBehavior
		if behavior == "" {
			behavior = input.defaultBehavior
		}
		if err != nil || dec.Kind != authority.LeaseAllow {
			result.panicErr, _ = errors.AsType[*safety.PanicError](err)
			result.degraded = true
			result.failClosed = behavior == authority.FailureFailClosed
			result.failOpen = !result.failClosed
			return result
		}
		if dec.Generation > 0 {
			setGen = dec.Generation
			for i := range live {
				live[i].Generation = setGen
			}
		}
		if !dec.ExpiresAt.IsZero() {
			for i := range live {
				live[i].ExpiresAt = dec.ExpiresAt
			}
		}
		input.st.publishLeaseRenewal(live, dec.Generation, dec.ExpiresAt)
		result.live = live
		result.setGen = setGen
		return result
	}

	tickOK := true
	pending := append([]leaseRenewTarget(nil), live...)
	for i := range pending {
		src := live[i]
		target := &pending[i]
		dec, err := input.coord.RenewLease(rctx, authority.LeaseRenew{
			LeaseID:            src.LeaseID,
			RequestID:          input.requestID,
			ExpectedGeneration: src.Generation,
			TTL:                src.TTL,
			RuleID:             src.RuleID,
		})
		behavior := src.FailureBehavior
		if behavior == "" {
			behavior = input.defaultBehavior
		}
		if err != nil || dec.Kind != authority.LeaseAllow {
			if result.panicErr == nil {
				result.panicErr, _ = errors.AsType[*safety.PanicError](err)
			}
			tickOK = false
			result.degraded = true
			if behavior == authority.FailureFailClosed {
				result.failClosed = true
			} else {
				result.failOpen = true
			}
			continue
		}
		if dec.Generation > 0 {
			target.Generation = dec.Generation
		}
		if !dec.ExpiresAt.IsZero() {
			target.ExpiresAt = dec.ExpiresAt
		}
	}
	if !tickOK {
		return result
	}
	live = pending
	primary := live[0]
	if target := findTarget(live, input.st.LeaseID); target != nil {
		primary = *target
	}
	input.st.publishLeaseRenewal(live, primary.Generation, primary.ExpiresAt)
	result.live = live
	result.setGen = input.setGen
	return result
}

func findTarget(targets []leaseRenewTarget, leaseID string) *leaseRenewTarget {
	for i := range targets {
		if targets[i].LeaseID == leaseID {
			return &targets[i]
		}
	}
	return nil
}

func minFailOpenRetry(targets []leaseRenewTarget, renewBefore time.Duration) time.Duration {
	retryWait := renewBefore
	for _, t := range targets {
		w := max(time.Until(t.ExpiresAt)/2, 100*time.Millisecond)
		rb := t.RenewBefore
		if rb <= 0 {
			rb = renewBefore
		}
		if w > rb {
			w = rb
		}
		if w < retryWait {
			retryWait = w
		}
	}
	if retryWait < 100*time.Millisecond {
		return 100 * time.Millisecond
	}
	return retryWait
}

func nextRenewDeadline(targets []leaseRenewTarget) time.Time {
	var earliest time.Time
	for _, t := range targets {
		due := t.ExpiresAt.Add(-t.RenewBefore)
		if earliest.IsZero() || due.Before(earliest) {
			earliest = due
		}
	}
	return earliest
}

// After a successful renewal that leaves the deadline overdue, retry halfway
// to expiry, at most once per second. In the final second, wake at expiry so
// the existing renewal-failure policy can observe an expired lease.
func noProgressRenewWait(targets []leaseRenewTarget) time.Duration {
	remaining := time.Until(targets[0].ExpiresAt)
	for _, t := range targets[1:] {
		remaining = min(remaining, time.Until(t.ExpiresAt))
	}
	return max(0, min(remaining, max(remaining/2, time.Second)))
}

func (e *Executor) stopLeaseHeartbeat(st *requestAuthorityState) {
	if st == nil {
		return
	}
	hb := st.leaseHeartbeatHandle()
	if hb == nil {
		return
	}
	// Every concurrent stopper joins the same worker before clearing the
	// handle, so terminal cleanup cannot release while renewal is still live.
	hb.Stop()
	st.clearLeaseHeartbeat(hb)
}
