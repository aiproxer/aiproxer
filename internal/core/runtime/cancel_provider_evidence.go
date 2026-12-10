package runtime

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkterminal "github.com/aiproxer/aiproxer/pkg/aipsdk/terminal"
)

// cancelProviderEvidenceBudget bounds the terminal read of an already-served
// provider stream when the client closed the response. The read only consumes
// what the provider already delivered, so it normally finishes after a few fast
// events; the budget exists for a provider that keeps the generation open.
//
// One second, not the original 200 ms: a whole-package CPU-saturated run of
// the coverage matrix's client_cancel_mid_stream row lost an already-written
// usage frame that the 200 ms read could not reach, which left a served cancel
// pending instead of settled at the provider's exact usage. Because the frame
// is already on the wire, the read needs one receive turn under the scheduler,
// not network time; five times the old bound restores that margin without an
// unbounded wait. It stays below the two second
// defaultAuthorityCleanupTimeout that owns the whole cancel-and-close, so a
// provider that never reports usage still releases the leg, with time left for
// the cancel itself.
const cancelProviderEvidenceBudget = 1 * time.Second

// cancelProviderEvidenceMaxEvents is the backstop event bound of that read. The
// budget normally cuts first; this keeps a provider that floods the connection
// from making the close consume unbounded events.
const cancelProviderEvidenceMaxEvents = 1024

// joinCancellationEvidenceBeforeClose owns or joins the one bounded provider
// read before the terminal tears the provider stream down. The transport lease
// and this disposition share the same read: the first caller performs it on the
// attempt's single consumer inside the existing budget, and the other joins that
// same read. It runs before the terminal detaches the stream, so a usage frame
// the provider already wrote is read instead of dropped by the Close. A stop
// that takes precedence - a request deadline, a pre-commit TTFT bound, or an
// explicit registered freeze/shutdown - is refused first, so it keeps its
// immediate close. A served success is not a cancellation disposition and keeps
// its own path.
func (a *attemptSession) joinCancellationEvidenceBeforeClose(intent attemptTerminalIntent) error {
	if a == nil || a.transport == nil || intent == IntentSuccess {
		return nil
	}
	a.transport.joinCallerGoneEvidence()
	return a.transport.callerGoneEvidenceError()
}

// callerEvidenceHandled reports whether the caller-gone evidence read already
// ran and owned the provider slot for this attempt. The close drain then has
// nothing left to read: the one budget was already spent at the cancellation,
// so a second read here would be a hidden second window.
func (a *attemptSession) callerEvidenceHandled() bool {
	if a == nil || a.transport == nil {
		return false
	}
	return a.transport.evidenceHandled()
}

// drainClosedTurnProviderUsage records the usage a provider already reported on
// the wire before the client closed the response.
//
// The owner rule bills the customer for usage the provider charged us for, even
// when the client abandons the response. A usage frame the provider already
// delivered is otherwise lost on the client-close path: the close terminal tears
// the provider stream down before the receive loop can surface that frame, so the
// canceled leg would carry no evidence and rate zero.
//
// The read is evidence-only. Nothing is dispatched to the client, no commitment
// or finish is marked, and no usage is invented: a provider that reported
// nothing yields no event, and BF104's pending-evidence path remains in charge.
// It runs only for the client-close command and stays bounded; the caller's
// cancel owner supplies the deadline and its close-on-timeout unblocks the read.
func (a *attemptSession) drainClosedTurnProviderUsage(ctx context.Context, cmd sdkterminal.Command, slot *innerStreamSlot) error {
	if cmd != sdkterminal.CommandClose || a == nil || slot == nil {
		return nil
	}
	return a.drainProviderEvidence(ctx, slot)
}

// drainCallerGoneProviderUsageOnCancel runs the receive-loop caller-cancel
// fallback only for an actual request-context cancellation of an attempt whose
// transport was handed off for billing evidence. The A-leg owns its own
// immediate teardown, so its cancellation is not the caller-gone window.
func (a *attemptSession) drainCallerGoneProviderUsageOnCancel(ctx context.Context, err error, terminal *turnTerminal) {
	if a == nil || a.transport == nil || !errors.Is(err, context.Canceled) {
		return
	}
	if terminal != nil && terminal.hasALeg() && terminal.isALegCanceled(terminal.aLegErr()) {
		return
	}
	a.drainCallerGoneInner(context.WithoutCancel(ctx))
}

// readCallerGoneProviderEvidence starts the caller-gone evidence read from the
// transport's cancellation observer. It reports whether it owned the single
// consumer: when a receive is in flight (or the terminal already took the
// stream) it does nothing and the existing receive/close owner keeps the read.
//
// Taking the read here, at the cancellation itself, is what keeps capture
// inside the existing one-second bound deterministic: the transport then only
// owns the outer bound, instead of racing a frontend or receive loop that may
// never reach a drain before the transport is torn down.
func (a *attemptSession) readCallerGoneProviderEvidence(ctx context.Context, deadline time.Time) (bool, error) {
	owned, captured, err := a.readCallerGoneInner(ctx, deadline)
	if owned {
		a.noteCallerGoneEvidenceRead(ctx, callerGoneEvidenceObserver, captured)
	}
	return owned, err
}

const (
	// callerGoneEvidenceObserver is the transport cancellation observer's read.
	callerGoneEvidenceObserver = "observer"
	// callerGoneEvidenceLiveReceive is the receive already in flight when the
	// caller canceled. The frontend's keepalive reader usually owns the single
	// receive slot, so this is the common capture path; the observer covers a
	// free slot (a reader parked between reads).
	callerGoneEvidenceLiveReceive = "live_receive"
)

// noteCallerGoneEvidenceRead records which owner captured provider evidence
// after an actual request-context cancellation. It is explicit and observable:
// the read changes what the canceled leg is billed at, and the operator must be
// able to tell it apart from an ordinary close drain.
func (a *attemptSession) noteCallerGoneEvidenceRead(ctx context.Context, path string, captured int) {
	if a == nil {
		return
	}
	log := a.evidenceLogger()
	if log == nil {
		return
	}
	log.InfoContext(ctx, "billing: caller-cancel evidence read",
		slog.String("event", "billing_caller_gone_evidence"),
		slog.String("path", path),
		slog.String("call_id", strings.TrimSpace(a.traceID)),
		slog.String("b_leg_id", strings.TrimSpace(a.bleg.BLegID)),
		slog.Int("captured", captured),
	)
}

// noteCallerGoneLiveEvidence names the live receive that captured provider
// usage after the caller canceled. It runs only for an attempt whose transport
// saw a real request cancellation, so a normal read stays unlogged.
func (a *attemptSession) noteCallerGoneLiveEvidence(ctx context.Context, ev aipapi.Event) {
	if a == nil || a.transport == nil || !a.transport.callerGoneObserved() {
		return
	}
	if ev.Kind != aipapi.EventUsageDelta {
		return
	}
	a.noteCallerGoneEvidenceRead(ctx, callerGoneEvidenceLiveReceive, 1)
}

func (a *attemptSession) evidenceLogger() *slog.Logger {
	if a == nil || a.finalStreamObs == nil {
		return nil
	}
	return a.finalStreamObs.Log
}

func (a *attemptSession) drainProviderEvidence(ctx context.Context, slot *innerStreamSlot) error {
	// The caller-gone evidence read already spent the one budget for this
	// attempt. A close or receive-loop drain must not open a second window on
	// the same provider stream.
	if a.callerEvidenceHandled() {
		return nil
	}
	// ManagedEventStream has exactly one consumer. A live receive owns the
	// stream; in that case the terminal/close path must not start a second read,
	// so the drain is skipped and BF104 pending evidence remains in charge.
	if !a.recvMu.TryLock() {
		return nil
	}
	defer a.recvMu.Unlock()
	_, err := a.drainProviderEvidenceLocked(ctx, time.Time{}, slot)
	return err
}

// drainProviderEvidenceLocked performs the evidence-only read while the caller
// holds recvMu. A zero deadline keeps the existing one-second budget; otherwise
// the deadline is the cancellation observer's 1 s window, measured from the
// observer's own start, so a late read cannot extend the transport's life.
func (a *attemptSession) drainProviderEvidenceLocked(ctx context.Context, deadline time.Time, slot *innerStreamSlot) (int, error) {
	if slot == nil || slot.stream == nil {
		return 0, nil
	}
	inner := slot.stream
	readCtx, cancel := context.WithTimeout(ctx, cancelProviderEvidenceBudget)
	if !deadline.IsZero() {
		cancel()
		readCtx, cancel = context.WithDeadline(ctx, deadline)
	}
	defer cancel()
	captured := 0
	for range cancelProviderEvidenceMaxEvents {
		// An ended backend is never read again: a stream that already
		// returned io.EOF to the receive loop (or to an earlier drain) has
		// no provider frame left to capture. The EOF fact lives on the
		// stream's slot, retained through detach, so it covers the detached
		// stream cleanup was handed and cannot end a replacement's slot;
		// the drain's own bounds still cap reads of a detached stream it
		// was handed.
		if slot.hasEnded() {
			break
		}
		ev, err := safety.CallValue(safety.BoundaryBackend, "backend_recv", func() (aipapi.Event, error) {
			return inner.Recv(readCtx)
		})
		if err != nil {
			if backendReceivePanic(err) {
				return captured, err
			}
			if errors.Is(err, io.EOF) {
				slot.markEnded()
			}
			break
		}
		if ev.Kind == aipapi.EventUsageDelta && a.rememberUsageEvidenceOnceAs(ev, billingEvidenceRoleStream) {
			a.observeAccountingUsage(ev)
			captured++
		}
		// Provider sideband evidence (V2/economic drafts) may be published while
		// the event above is read; drain it on the same owner.
		if err := a.drainStreamUsageEvidence(inner); err != nil {
			return captured, err
		}
		if ev.Kind == aipapi.EventResponseFinished {
			break
		}
	}
	return captured, nil
}
