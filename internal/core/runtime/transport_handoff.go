package runtime

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
)

// callerGoneEvidenceReader reads the provider frames already on the wire for a
// caller that canceled its request. It reports whether it owned the
// single-consumer provider read: false leaves the provider to the existing
// receive/close owner and the bounded lease to its pure timeout.
type callerGoneEvidenceReader func(ctx context.Context, deadline time.Time) (bool, error)

// attemptTransport owns the provider transport context of one canonical billed
// attempt. It starts as a cancellable child of the open span and, unlike the
// span, can detach from the request cancellation while it keeps the request's
// deadline, its values and the pre-commit TTFT bound.
//
// Why a private context: cancellation of the request context normally reaches
// the provider HTTP body immediately, which loses a usage frame the provider
// already put on the wire. The attempt terminal's bounded evidence read is too
// late once the transport is gone, so this owner keeps the transport alive for
// the existing evidence window after an actual caller cancellation. It is
// armed only after the attempt is registered with the A-leg owner, so
// pre-dispatch and pre-handoff cancellation semantics are unchanged.
//
// The provider stream and every optional capability stay the original stream:
// this type owns only the context the stream was opened with.
type attemptTransport struct {
	// parent is the open-span context. Its cancellation is observed through one
	// owned AfterFunc on the real context chain; no watcher goroutine is derived
	// from the transport's own parent carrier.
	parent     context.Context
	wrapped    context.Context
	ctx        transportContext
	cancel     context.CancelCauseFunc
	link       *transportParentLink
	parentStop func() bool

	mu           sync.Mutex
	handoffDone  bool
	handoffOK    bool
	leaseStop    func() bool
	ttftStop     func()
	readEvidence callerGoneEvidenceReader
	// callerErr observes the handed-off caller's cancellation directly. The
	// live receive that owns the provider slot uses it to name itself as the
	// caller-cancel capture path without waiting for the lease goroutine.
	callerErr func() error
	released  bool
	// explicitCancel records a stop that takes precedence over the caller-gone
	// evidence window: a registered freeze, shutdown or registration failure.
	// A request deadline and the pre-commit TTFT bound are observed through the
	// transport cause instead, so they never set this flag.
	explicitCancel bool

	// evidenceMu serializes the one caller-gone evidence read. The lease
	// observer and an attempt disposition reach it with the same window: the
	// first caller performs the read on the provider's single consumer,
	// a concurrent caller joins that same read, and evidenceDeadline is fixed
	// by the first caller so no later path grants a second budget.
	evidenceMu       sync.Mutex
	evidenceRunning  bool
	evidenceOwned    bool
	evidenceErr      error
	evidenceDone     chan struct{}
	evidenceDeadline time.Time
}

func newAttemptTransport(parent context.Context) *attemptTransport {
	if parent == nil {
		parent = context.Background()
	}
	link := newTransportParentLink()
	// The cause-capable cancelCtx is what lets context.Cause report the exact
	// cancellation cause (a registered freeze) through the provider context.
	// The link advertises no Done channel, so the stdlib derives no watcher;
	// this owner forwards the request chain explicitly.
	wrapped, cancel := context.WithCancelCause(link)
	t := &attemptTransport{
		parent:  parent,
		wrapped: wrapped,
		cancel:  cancel,
		link:    link,
	}
	t.ctx = transportContext{owner: t}
	link.owner = t
	t.parentStop = context.AfterFunc(parent, t.parentDone)
	return t
}

// transportContext is the provider-facing view of the transport cancelCtx. The
// cancelCtx is canceled through a cause, so Err must map an explicit deadline
// cause back to DeadlineExceeded while every other cause stays Canceled.
type transportContext struct {
	owner *attemptTransport
}

func (c transportContext) Deadline() (time.Time, bool) {
	if c.owner == nil || c.owner.wrapped == nil {
		return time.Time{}, false
	}
	return c.owner.wrapped.Deadline()
}

func (c transportContext) Done() <-chan struct{} {
	if c.owner == nil || c.owner.wrapped == nil {
		return nil
	}
	return c.owner.wrapped.Done()
}

func (c transportContext) Err() error {
	if c.owner == nil || c.owner.wrapped == nil {
		return nil
	}
	err := c.owner.wrapped.Err()
	if err == nil {
		return nil
	}
	if errors.Is(context.Cause(c.owner.wrapped), context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return err
}

func (c transportContext) Value(key any) any {
	if c.owner == nil || c.owner.wrapped == nil {
		return nil
	}
	return c.owner.wrapped.Value(key)
}

func (t *attemptTransport) Context() context.Context {
	if t == nil {
		return context.Background()
	}
	return t.ctx
}

// Cancel is the explicit transport cancel used by the FS1 account-work owner.
// It bypasses handoff: a freeze or registration failure always stops the
// transport immediately and keeps its cause readable through context.Cause. It
// also takes precedence over the caller-gone evidence window: the cancellation
// disposition closes without making one more provider read.
func (t *attemptTransport) Cancel(cause error) {
	if t == nil || t.cancel == nil {
		return
	}
	t.mu.Lock()
	t.explicitCancel = true
	t.mu.Unlock()
	t.cancel(cause)
}

// stopTransport is the owner's internal context end: a request deadline, the
// pre-commit TTFT bound, the handoff boundary or the lease's own budget. None
// of those is an explicit account-work stop, so the flag stays clear; the
// cause itself still tells the disposition whether a stop preempts evidence.
func (t *attemptTransport) stopTransport(cause error) {
	if t == nil || t.cancel == nil {
		return
	}
	t.cancel(cause)
}

// observeCallerGone installs the attempt owner's bounded evidence reader. It is
// installed before Handoff hands the transport to the client path, so the lease
// can start the read at the cancellation itself instead of waiting for a
// receive loop to reach it.
func (t *attemptTransport) observeCallerGone(read callerGoneEvidenceReader) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.readEvidence = read
	t.mu.Unlock()
}

// callerGoneObserved reports an actual request-context cancellation after
// handoff. A deadline keeps its immediate stop and is not a caller-gone
// evidence window.
func (t *attemptTransport) callerGoneObserved() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	callerErr := t.callerErr
	t.mu.Unlock()
	if callerErr == nil {
		return false
	}
	err := callerErr()
	return err != nil && !errors.Is(err, context.DeadlineExceeded)
}

// stopPreemptsEvidence reports whether a stop that takes precedence over the
// caller-gone evidence window already owns the transport's end: a registered
// freeze/shutdown, an expired request deadline, or the pre-commit TTFT bound.
// Disposing the attempt then closes immediately instead of performing or
// waiting for one more provider read. The lease's own budget cancellation is
// not such a stop: it is the end of that same read.
func (t *attemptTransport) stopPreemptsEvidence() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	explicit := t.explicitCancel
	t.mu.Unlock()
	if explicit {
		return true
	}
	cause := context.Cause(t.Context())
	return cause != nil && !errors.Is(cause, context.Canceled)
}

// evidenceHandled reports whether the one caller-gone read already owned the
// provider slot. A later close then has nothing left to read inside the same
// budget.
func (t *attemptTransport) evidenceHandled() bool {
	if t == nil {
		return false
	}
	t.evidenceMu.Lock()
	defer t.evidenceMu.Unlock()
	return t.evidenceOwned
}

// runCallerGoneEvidenceOnce owns or joins the single bounded caller-gone read.
// The lease observer and the attempt's cancellation disposition both reach the
// provider's one consumer through this method: the first caller starts the read
// inside the existing budget, a concurrent caller joins that same read, and a
// caller arriving after a read that could not own the slot (a live receive held
// it) retries once, because that receive has ended by then and the frame the
// provider wrote is still unread. One window owns every attempt, so the whole
// disposition never exceeds one budget and never starts a second reader.
//
// The read runs on the transport's own context, not the canceled caller, so a
// request deadline, the pre-commit TTFT bound or an explicit freeze/shutdown
// ends it immediately instead of the read outliving that stop.
func (t *attemptTransport) runCallerGoneEvidenceOnce(deadline time.Time) (owned, ran bool) {
	if t == nil {
		return false, false
	}
	for range 2 {
		t.evidenceMu.Lock()
		if t.evidenceRunning {
			done, bound := t.evidenceDone, t.evidenceDeadline
			t.evidenceMu.Unlock()
			timer := time.NewTimer(time.Until(bound))
			select {
			case <-done:
				timer.Stop()
			case <-timer.C:
				return false, true
			}
			if t.evidenceHandled() {
				return false, true
			}
			continue
		}
		if t.evidenceOwned || t.evidenceErr != nil {
			t.evidenceMu.Unlock()
			return false, true
		}
		t.mu.Lock()
		released := t.released || t.explicitCancel
		read := t.readEvidence
		t.mu.Unlock()
		if released || read == nil {
			t.evidenceMu.Unlock()
			return false, released
		}
		// One window owns every attempt at the read: a disposition that arrives
		// first fixes the deadline, and the lease observer joins that window
		// instead of granting a new one.
		if !deadline.IsZero() && (t.evidenceDeadline.IsZero() || deadline.Before(t.evidenceDeadline)) {
			t.evidenceDeadline = deadline
		}
		deadline = t.evidenceDeadline
		if deadline.IsZero() {
			deadline = time.Now().Add(cancelProviderEvidenceBudget)
			t.evidenceDeadline = deadline
		}
		if !time.Now().Before(deadline) {
			t.evidenceMu.Unlock()
			return false, true
		}
		done := make(chan struct{})
		t.evidenceRunning = true
		t.evidenceDone = done
		t.evidenceMu.Unlock()

		owned, err := safety.CallValue(safety.BoundaryWorker, "caller_gone_evidence_read", func() (bool, error) {
			return read(t.Context(), deadline)
		})

		t.evidenceMu.Lock()
		t.evidenceRunning = false
		t.evidenceOwned = owned
		t.evidenceErr = err
		close(done)
		t.evidenceMu.Unlock()
		return owned, true
	}
	return false, true
}

func (t *attemptTransport) callerGoneEvidenceError() error {
	t.evidenceMu.Lock()
	defer t.evidenceMu.Unlock()
	return t.evidenceErr
}

// joinCallerGoneEvidence waits for the single caller-gone read, or performs it
// when no owner started it yet. The wait is bounded by that read's own evidence
// budget, and a stop that takes precedence is refused before any wait.
func (t *attemptTransport) joinCallerGoneEvidence() {
	if t == nil || t.stopPreemptsEvidence() || !t.callerGoneObserved() {
		return
	}
	t.runCallerGoneEvidenceOnce(time.Time{})
}

// joinCallerGoneEvidenceOwned is the receive-loop fallback's form: it joins the
// same single read when this transport still owns it and reports whether the
// transport handled the capture, so the caller does not fall back to a second
// path. Any wait it performs is bounded by that same evidence window.
func (t *attemptTransport) joinCallerGoneEvidenceOwned() bool {
	if t == nil || t.evidenceHandled() || t.stopPreemptsEvidence() || !t.callerGoneObserved() {
		return false
	}
	owned, ran := t.runCallerGoneEvidenceOnce(time.Time{})
	return ran && (owned || t.callerGoneEvidenceError() != nil)
}

// parentDone is the one owned watcher on the request/open chain. It forwards
// the request cause before handoff and always forwards a request deadline,
// preserving the deadline's DeadlineExceeded identity and never granting the
// evidence window to a deadline.
func (t *attemptTransport) parentDone() {
	if t == nil || t.parent == nil {
		return
	}
	if t.parent.Err() == nil {
		return
	}
	cause := context.Cause(t.parent)
	if cause == nil {
		cause = context.Canceled
	}
	if errors.Is(cause, context.DeadlineExceeded) {
		t.stopTransport(context.DeadlineExceeded)
		return
	}
	if t.link.isDetached() {
		return
	}
	t.stopTransport(cause)
}

// followTTFT re-arms the pre-commit TTFT bound on the transport itself. The
// inherited TTFT link (ttftBudget.transportContext) descends from the
// detachable parent, so detaching to keep the evidence window would also sever
// the TTFT bound.
//
// The link observes the scope's own deadline transition, not a second timer at
// the same instant: the scope's deadline context cancels its children
// synchronously first, so a consumer that reads the attempt owner's Err sees
// DeadlineExceeded before the provider transport ends. A caller that ends the
// scope early is left to the evidence lease; the budget's commit disarms the
// link, so a committed stream still outlives the bound.
func (t *attemptTransport) followTTFT(scope context.Context, budget *ttftBudget) {
	t.followTTFTLink(scope, budget, nil)
}

// followTTFTDeadline arms the pre-commit TTFT bound from an absolute deadline.
// It is used by a raced arm, whose own TTFT scope is canceled by the race
// decision: the derived scope survives that cancellation, so a handed-off
// winner still stops at the bound its arm observed until the request budget
// commits its first output. The derived scope is owned here and canceled when
// the link is released or the budget commits.
func (t *attemptTransport) followTTFTDeadline(parent context.Context, deadline time.Time, budget *ttftBudget) {
	if t == nil || t.cancel == nil || budget == nil || parent == nil || deadline.IsZero() {
		return
	}
	scope, releaseScope := context.WithDeadlineCause(parent, deadline, errTTFTScopeExpired)
	t.followTTFTLink(scope, budget, releaseScope)
}

// followTTFTLink is the shared arming body. releaseScope, when set, owns a
// scope derived for this link and is called exactly like the disarm path:
// after the link is stopped and after an expiry that happened before the
// commit has still been applied.
func (t *attemptTransport) followTTFTLink(scope context.Context, budget *ttftBudget, releaseScope context.CancelFunc) {
	if t == nil || t.cancel == nil || budget == nil || scope == nil {
		return
	}
	fire := func() {
		if !ttftScopeExpired(scope) {
			return
		}
		budget.mu.Lock()
		committed := budget.done
		budget.mu.Unlock()
		if !committed {
			t.stopTransport(errTTFTScopeExpired)
		}
	}
	budget.mu.Lock()
	if budget.done {
		budget.mu.Unlock()
		if releaseScope != nil {
			releaseScope()
		}
		return
	}
	stop := context.AfterFunc(scope, fire)
	budget.armed = append(budget.armed, func() {
		disarmTTFTLink(scope, stop, t.cancel)
		if releaseScope != nil {
			releaseScope()
		}
	})
	budget.mu.Unlock()

	t.mu.Lock()
	if t.released {
		t.mu.Unlock()
		stop()
		if releaseScope != nil {
			releaseScope()
		}
		return
	}
	t.ttftStop = func() {
		stop()
		if releaseScope != nil {
			releaseScope()
		}
	}
	t.mu.Unlock()
}

// Handoff detaches the transport from the caller/permit cancellation and arms
// the existing bounded evidence lease on the caller's cancellation. It returns
// false when the caller or permit already canceled before handoff: no lease is
// armed in that case and the normal cancellation path owns the attempt.
func (t *attemptTransport) Handoff(caller context.Context) bool {
	if t == nil || t.cancel == nil {
		return false
	}
	t.mu.Lock()
	if t.released {
		t.mu.Unlock()
		return false
	}
	if t.handoffDone {
		ok := t.handoffOK
		t.mu.Unlock()
		return ok
	}
	t.handoffDone = true
	ok := t.link.detach()
	if ok && caller != nil && caller.Err() != nil {
		// A cancellation that was already observable at the handoff boundary
		// keeps the pre-handoff meaning: no evidence lease is granted.
		t.stopTransport(caller.Err())
		ok = false
	}
	t.handoffOK = ok
	if ok && caller != nil {
		t.callerErr = caller.Err
		t.leaseStop = context.AfterFunc(caller, func() { t.runLease(caller) })
	}
	t.mu.Unlock()
	return ok
}

// release is the terminal owner's exactly-once cleanup. It stops a pending
// lease, the pre-commit TTFT link and the request-chain watcher, then cancels
// the transport context. The stream itself is closed by the attempt terminal
// before this runs.
func (t *attemptTransport) release() {
	if t == nil {
		return
	}
	t.mu.Lock()
	if t.released {
		t.mu.Unlock()
		return
	}
	t.released = true
	leaseStop := t.leaseStop
	t.leaseStop = nil
	ttftStop := t.ttftStop
	t.ttftStop = nil
	t.mu.Unlock()
	if t.cancel != nil {
		defer t.cancel(context.Canceled)
	}
	if t.parentStop != nil {
		defer t.parentStop()
	}
	if ttftStop != nil {
		defer ttftStop()
	}
	if leaseStop != nil {
		leaseStop()
	}
}

// runLease is the caller-cancellation observer. It starts the attempt's
// evidence read when the sole receive slot is free, so retaining the frame no
// longer depends on the frontend or the receive loop reaching a drain before
// the window ends. The observer owns a 1 s window measured from its own start:
// the transport is canceled at the end of that window whatever the read is
// doing, and a scheduling delay before the observer runs can extend wall-clock
// time slightly past the cancellation instant. A cancellation disposition that
// reached the same read first has already fixed that window, so this observer
// joins it rather than granting a second budget.
func (t *attemptTransport) runLease(caller context.Context) {
	if t == nil || t.cancel == nil {
		return
	}
	// A request deadline is not a request-context cancellation: the request
	// chain already stopped the transport with DeadlineExceeded, so the
	// evidence window is not granted.
	if caller != nil && errors.Is(caller.Err(), context.DeadlineExceeded) {
		return
	}

	deadline := time.Now().Add(cancelProviderEvidenceBudget)
	bound := time.AfterFunc(time.Until(deadline), func() { t.stopTransport(context.Canceled) })
	defer bound.Stop()

	owned, ran := t.runCallerGoneEvidenceOnce(deadline)
	if !ran {
		// No attempt owner installed an evidence reader; keep the existing
		// bounded window and let the receive/close owner drain it.
	} else if owned {
		// The observer owned the only provider read and consumed what the
		// provider had already delivered, so there is nothing left to keep
		// the transport for.
		t.stopTransport(context.Canceled)
		return
	}

	// A live receive owns the stream (or the disposition already ran the one
	// read): keep the existing bounded window and let that owner's own drain run
	// inside it.
	deadline = t.evidenceWindowDeadline(deadline)
	remaining := time.NewTimer(time.Until(deadline))
	defer remaining.Stop()
	select {
	case <-remaining.C:
		t.stopTransport(context.Canceled)
	case <-t.wrapped.Done():
	}
}

// evidenceWindowDeadline reports the one caller-gone window this transport
// already fixed, or the supplied fallback when no attempt reached the read yet.
func (t *attemptTransport) evidenceWindowDeadline(fallback time.Time) time.Time {
	if t == nil {
		return fallback
	}
	t.evidenceMu.Lock()
	defer t.evidenceMu.Unlock()
	if !t.evidenceDeadline.IsZero() {
		return t.evidenceDeadline
	}
	return fallback
}

// transportParentLink carries the request values and deadline into the
// transport's cancelCtx. It advertises no Done channel on purpose: the
// transport derives no watcher goroutine from it, and this owner propagates
// the request chain explicitly. After detach, ordinary caller cancellation
// stops here; a request deadline is still applied by parentDone.
type transportParentLink struct {
	owner *attemptTransport

	mu       sync.Mutex
	detached bool
}

func newTransportParentLink() *transportParentLink {
	return &transportParentLink{}
}

func (l *transportParentLink) Deadline() (time.Time, bool) {
	if l == nil || l.owner == nil || l.owner.parent == nil {
		return time.Time{}, false
	}
	return l.owner.parent.Deadline()
}

func (l *transportParentLink) Done() <-chan struct{} { return nil }

func (l *transportParentLink) Err() error { return nil }

func (l *transportParentLink) Value(key any) any {
	if l == nil || l.owner == nil || l.owner.parent == nil {
		return nil
	}
	return l.owner.parent.Value(key)
}

// detach stops following the caller/permit cancellation. It is linearized with
// a concurrent parent cancellation: if the parent already won, detach returns
// false and the transport stays canceled.
func (l *transportParentLink) detach() bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.owner != nil && l.owner.parent != nil && l.owner.parent.Err() != nil {
		return false
	}
	l.detached = true
	return true
}

func (l *transportParentLink) isDetached() bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.detached
}
