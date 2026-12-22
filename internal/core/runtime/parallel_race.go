package runtime

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/interleavedstate"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	coremetering "github.com/aiproxer/aiproxer/internal/core/metering"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	sdkterminal "github.com/aiproxer/aiproxer/pkg/aipsdk/terminal"
)

const cancelLosersTimeout = 5 * time.Second

// logParallelRacePanic reports a recovered race panic. It is called from
// recovery blocks, so the report itself must not be able to panic: a handler
// that panics here would turn an isolated failure into an unrecovered one.
func (e *Executor) logParallelRacePanic(ctx context.Context, pe *safety.PanicError, msg string, o diag.AttrOpts) {
	if e == nil || e.Log == nil || pe == nil {
		return
	}
	safety.LogPanic(ctx, e.Log, msg, pe, parallelRacePanicAttrs(ctx, pe, o)...)
}

func parallelRacePanicAttrs(ctx context.Context, pe *safety.PanicError, o diag.AttrOpts) []slog.Attr {
	attrs, _ := safety.CallValue(safety.BoundaryBackend, "parallel_race_panic_attrs", func() ([]slog.Attr, error) {
		return diag.AppendIsolatedCrashStack(diag.Attrs(ctx, o), pe), nil
	})
	return attrs
}

// A blocked sink can occupy one slot per executor. There is no queue, and
// the write carries only diagnostic fields from the request.
func (e *Executor) tryLogParallelCleanupPanic(ctx context.Context, pe *safety.PanicError, msg string, o diag.AttrOpts) {
	if pe == nil || e == nil || e.Log == nil || !e.parallelCleanupPanicInFlight.CompareAndSwap(false, true) {
		return
	}
	attrs := parallelRacePanicAttrs(ctx, pe, o)
	log := e.Log
	go func() {
		defer e.parallelCleanupPanicInFlight.Store(false)
		logCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		safety.LogPanic(logCtx, log, msg, pe, attrs...)
	}()
}

type parallelLeg struct {
	billingCallState *billingCallState
	storeID          string
	requestID        string
	boundaryScope    scope.PrincipalScopeView
	billingCallID    usageevidence.BillingCallID
	boundary         *coremetering.BoundaryAccumulator
	cand             routing.AttemptCandidate
	bleg             b2bua.BLegRecord
	stream           aipapi.ManagedEventStream
	authority        authorityLifecycle
	delay            time.Duration
	startedAt        time.Time
	recvErr          error
	observedUsage    atomic.Value // aipapi.Event
	// winner records that this arm already read a winning frame and therefore
	// owns its own report path. The race cancellation owner must not dispose it
	// as a loser: that would label a canceled winner a race loser and
	// terminalize it before its own report can hand the attempt off, dropping
	// the provider money its pre-acceptance lease is holding. It is stored
	// before readDone closes, so the owner observes it once that signal is
	// closed.
	winner      atomic.Bool
	interleaved interleavedstate.State
	turn        InterleavedTurn
	tx          *attemptTx
	ready       *readyAttempt
}

// parallelLoserEvidence is the terminal evidence of a losing parallel arm. It
// carries whatever provider usage the arm already observed, so the operator's
// provider-cost plane records the money the provider charged for that arm while
// the customer still pays only for the served winner.
func parallelLoserEvidence(usage aipapi.Event, recvErr error) attemptEvidence {
	recordOutcome := aipapi.AttemptCancelled
	recordReason := "parallel race loser"
	detailErr := error(context.Canceled)
	if recvErr != nil && !errors.Is(recvErr, context.Canceled) && !errors.Is(recvErr, context.DeadlineExceeded) {
		recordOutcome = aipapi.AttemptSwallowedFailure
		recordReason = attemptReasonDetail(recvErr)
		detailErr = recvErr
	}
	return attemptEvidence{
		Command:              sdkterminal.CommandParallelLoser,
		AuthorityDisposition: authorityDispositionLosing,
		LegOutcome:           usageevidence.LegOutcomeFailed,
		Usage:                usage,
		Err:                  detailErr,
		RecordOutcome:        recordOutcome,
		RecordReason:         recordReason,
		CancelCause: &aipapi.CancelCause{
			Kind:   aipapi.CancelRaceLoser,
			Detail: "parallel race loser",
		},
	}
}

// classifyLoserCleanupErr separates a loser-owned cleanup failure from the
// winner's terminal path. An abandoned cleanup is an explicit, logged
// degradation: the loser's close is still owned and running, and the served
// winner must be billed even when that loser never confirms it stopped.
func (e *Executor) classifyLoserCleanupErr(ctx context.Context, leg *parallelLeg, err error) error {
	if err == nil || errors.Is(err, context.Canceled) {
		return nil
	}
	if errors.Is(err, leglifecycle.ErrCleanupAbandoned) {
		if e != nil && e.Log != nil {
			e.Log.WarnContext(ctx, "executor: parallel race loser cleanup abandoned",
				slog.String("call_id", leg.requestID),
				slog.String("b_leg_id", leg.bleg.BLegID),
				slog.String("error", err.Error()),
			)
		}
		return nil
	}
	return err
}

// watchParallelLoserArm arms the race cancellation owner. When the race
// decides (publishDecision cancels raceCtx), the arm is terminalized as a loser
// before its blocking wire receive returns; that terminalization cancels and
// closes the stream, which is the only thing that can end a provider receive
// that ignores its context. A per-arm TTFT deadline or the arm's own deferred
// cancel does not trigger it: only the race decision does. stop must be called
// before the arm hands its readyAttempt to the coordinator.
//
// A billed arm's transport outlives the arm context once its open succeeds (the
// arm watcher stops at that point), so its provider can report the usage it
// charged after the decision. That late frame belongs to the arm's own receive,
// the stream's single consumer: the owner grants it the existing bounded
// evidence window and terminalizes once the read has returned (or the window
// expired), instead of tearing the transport down with the frame unread.
func (e *Executor) watchParallelLoserArm(raceCtx, parentCtx context.Context, ready *readyAttempt, armLeg *parallelLeg, readDone <-chan struct{}) (func() bool, <-chan struct{}) {
	done := make(chan struct{})
	stop := context.AfterFunc(raceCtx, func() {
		dispose := func() error {
			e.disposeLosingArm(parentCtx, ready, armLeg, readDone)
			return nil
		}
		panicErr := safety.Call(safety.BoundaryBackend, "parallel_race_loser_watch", dispose)
		var retryErr error
		if panicErr != nil {
			retryErr = safety.Call(safety.BoundaryBackend, "parallel_race_loser_watch_dispose", dispose)
		}
		close(done)

		for _, err := range []error{panicErr, retryErr} {
			if pe, ok := err.(*safety.PanicError); ok {
				e.logParallelRacePanic(parentCtx, pe, "executor: isolated panic in parallel race loser watch", diag.AttrOpts{CallID: armLeg.requestID})
			}
		}
	})
	return stop, done
}

// disposeLosingArm is one losing arm's terminal disposition: it decides whether
// this arm still belongs to the race, waits the existing bounded window for the
// provider's late accounting frame, and disposes the attempt once.
func (e *Executor) disposeLosingArm(parentCtx context.Context, ready *readyAttempt, armLeg *parallelLeg, readDone <-chan struct{}) {
	// An arm whose receive already ended (a winning frame, or a read this
	// arm itself finished) has closed the signal, so the wait below
	// resolves immediately and its own observation stands.
	observed, _ := armLeg.observedUsage.Load().(aipapi.Event)
	// A locally winning arm owns its own report path: it hands the ready
	// attempt to the coordinator or self-cleans after a rejection. This
	// owner must not dispose it as a loser, which would label a canceled
	// winner a race loser and terminalize it before its own report runs.
	if armLeg.winner.Load() {
		return
	}
	// The bounded read exists only to capture money the arm has not seen
	// yet. Once the arm already holds the provider's billable evidence the
	// terminal keeps its immediate teardown: delaying it would let a
	// concurrent request/A-leg cancel claim the leg without that money.
	if armLeg.keepsLateProviderEvidence() && !observed.CostPresent {
		timer := time.NewTimer(cancelProviderEvidenceBudget)
		select {
		case <-readDone:
			timer.Stop()
		case <-timer.C:
		}
		observed, _ = armLeg.observedUsage.Load().(aipapi.Event)
	}
	if observed.Kind == "" {
		observed = emptyOperatorUsageShell()
	}
	cleanupCtx, cleanupCancel := detachedCleanupContext(parentCtx, cancelLosersTimeout)
	defer cleanupCancel()
	parallelCrashPanic(cleanupCtx, parallelCrashLoserWatchDispose)
	ready.DisposeWithEvidence(cleanupCtx, IntentParallelLoser, parallelLoserEvidence(observed, context.Canceled))
}

// waitForParallelLoserCleanup joins an abandoned arm's cancellation owner when
// it is already running. A stopped owner never runs, so there is nothing to
// wait for.
func waitForParallelLoserCleanup(stop func() bool, done <-chan struct{}) {
	if !stop() {
		<-done
	}
}

// keepsLateProviderEvidence reports whether this arm's provider may still report
// usage after the race decision. Only a billed attempt owns a provider transport
// whose release settles provider usage; without that owner there is nothing to
// preserve, so the arm keeps its immediate teardown.
func (l *parallelLeg) keepsLateProviderEvidence() bool {
	return l != nil && l.tx != nil && l.tx.transport != nil
}

// noteObservedUsage keeps the arm's provider-usage evidence current while the
// receive is still in progress, so the cancellation owner can terminalize the
// arm with the money the provider already reported. It reports whether this
// update stored provider cost.
func (l *parallelLeg) noteObservedUsage(ev aipapi.Event, buf []aipapi.Event) bool {
	if ev.Kind != aipapi.EventUsageDelta || (!ev.UsagePresence.Any() && !ev.CostPresent) {
		return false
	}
	observed := parallelObservedUsage(buf)
	l.observedUsage.Store(observed)
	l.ready.setObservedUsage(observed)
	return observed.CostPresent
}

// drainRaceLoserProviderUsage reads a losing arm's provider tail for usage
// evidence after the race decided. The arm's own receive is the provider
// stream's single consumer, so the read stays on this goroutine: it never
// publishes, never retries and never makes a loser win.
//
// The read drops the arm's cancellation (WithoutCancel) but keeps its own copy
// of the existing evidence budget. An adapter checks its context at the start of
// every receive, so the arm's live read can return the cancellation before the
// provider's accounting frame arrives; that frame is still on the wire and
// reading it under the canceled arm context would drop it. The timeout ends a
// provider read that ignores the context, so the read never outlives the
// existing budget.
func (e *Executor) drainRaceLoserProviderUsage(armCtx context.Context, armLeg *parallelLeg, buf []aipapi.Event) []aipapi.Event {
	if !armLeg.keepsLateProviderEvidence() || armLeg.tx.stream == nil {
		// No billing owner settles this attempt's provider usage: there is
		// nothing to preserve, so the arm keeps its immediate teardown.
		return buf
	}
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(armCtx), cancelProviderEvidenceBudget)
	defer cancel()
	for range cancelProviderEvidenceMaxEvents {
		ev, err := armLeg.tx.stream.Recv(readCtx)
		if err != nil {
			return buf
		}
		buf = append(buf, ev)
		armLeg.noteObservedUsage(ev, buf)
	}
	return buf
}

// abandonRaceArmRead ends a raced arm's live read and returns the provider
// evidence it captured. When the race decision ended the read before the
// provider's money frame, the frame the provider still writes for the charged
// generation is read on the arm's single consumer inside the owner's bounded
// window; a frame the live read already captured needs no second read. The arm
// stores its evidence before it reports the read as finished, so the owner can
// never terminalize with a stale observation, and only then joins the owner.
func (e *Executor) abandonRaceArmRead(armCtx, raceCtx context.Context, armLeg *parallelLeg, preBuf []aipapi.Event, stop func() bool, done <-chan struct{}, finishRead func()) aipapi.Event {
	observed := parallelObservedUsage(preBuf)
	if raceCtx != nil && raceCtx.Err() != nil && !observed.CostPresent {
		// A locally winning arm leased its transport at its winning frame; the
		// transport then owns the one caller-cancellation evidence window.
		// Racing it with this receive would start a second consumer, so this
		// read is skipped and the lease performs it.
		if armLeg == nil || !armLeg.winner.Load() {
			preBuf = e.drainRaceLoserProviderUsage(armCtx, armLeg, preBuf)
			observed = parallelObservedUsage(preBuf)
		}
	}
	armLeg.observedUsage.Store(observed)
	finishRead()
	waitForParallelLoserCleanup(stop, done)
	return observed
}

// parallelWinnerUsage is the terminal usage evidence of a race winner that
// already read provider frames before its attempt was published. It revalidates
// the observed projection against the same acceptance conditions the live path
// applies; the empty shell is the legal "nothing observed" carrier, and no
// amount is ever invented.
func parallelWinnerUsage(observed aipapi.Event) aipapi.Event {
	if observed.Kind == "" {
		return emptyOperatorUsageShell()
	}
	return parallelObservedUsage([]aipapi.Event{observed})
}

// parallelObservedUsage derives the terminal usage evidence of a raced arm from
// the raw frames it read. The live publication path accepts a usage frame only
// when it is a usage delta with presence, and it never mixes the provider
// billable plane with a client-visible or proxy-policy one; authoritative
// provider snapshots under one source key coalesce, so a later cumulative frame
// supersedes the earlier partial. A frame the live path would reject never
// becomes operator cost here.
func parallelObservedUsage(events []aipapi.Event) aipapi.Event {
	return operatorUsageOrShell(parallelProviderUsageEvents(events))
}

func parallelProviderUsageEvents(events []aipapi.Event) []aipapi.Event {
	accepted := make([]aipapi.Event, 0, len(events))
	for _, ev := range events {
		if ev.Kind != aipapi.EventUsageDelta {
			continue
		}
		if !ev.UsagePresence.Any() && !ev.CostPresent {
			continue
		}
		if !parallelProviderUsagePlane(ev.Accounting.Plane) {
			continue
		}
		owned := projectBillingEvidenceEvent(ev)
		if len(ev.UsageScopes) > 0 {
			scopes := make([]aipapi.ScopedUsageDelta, 0, len(ev.UsageScopes))
			for _, scope := range ev.UsageScopes {
				if !parallelProviderUsagePlane(scope.Accounting.Plane) {
					continue
				}
				scopes = append(scopes, scope)
			}
			if len(scopes) == 0 {
				continue
			}
			owned.UsageScopes = scopes
		}
		accepted = append(accepted, owned)
	}
	return accepted
}

// parallelProviderUsagePlane reports whether a usage scope describes provider
// cost. Client-visible usage and proxy policy usage are never operator COGS.
func parallelProviderUsagePlane(plane aipapi.UsagePlane) bool {
	return plane != aipapi.UsagePlaneClientVisible && plane != aipapi.UsagePlaneProxyBillable
}

// handoffParallelWinnerTransport transfers an accepted winner's transport to
// the owned caller-cancel evidence lease before the race decision cancels the
// sibling arms. Losers are never handed off: their terminalization still
// cancels them immediately.
func (e *Executor) handoffParallelWinnerTransport(ctx context.Context, o *parallelArmOutcome) {
	if o == nil || o.armLeg == nil || o.armLeg.tx == nil {
		return
	}
	o.armLeg.tx.handoffTransport(ctx)
}

// parallelWinningEvent carries the per-arm state of an arm that produced its
// first output. Contexts travel as explicit parameters, not as retained fields.
type parallelWinningEvent struct {
	outcomeCh       chan<- outcomeHandoff
	coordinatorDone <-chan struct{}
	entry           legEntry
	tx              *attemptTx
	ready           *readyAttempt
	armLeg          *parallelLeg
	ttft            ttftContextDeadline
	preBuf          []aipapi.Event
	localHist       candidateFailureHistory
	interleaved     interleavedstate.State
	turn            InterleavedTurn
	stopCleanup     func() bool
	cleanupDone     <-chan struct{}
}

// reportParallelWinningEvent terminalizes an arm that produced its first output.
// A first output at or after the arm's pre-commit TTFT bound must not win: it
// is reported as the same pre-output timeout as a blocked receive, carrying the
// usage the arm observed. Otherwise the ready arm is handed to the coordinator.
// The arm's receive loop returns after this call.
func (e *Executor) reportParallelWinningEvent(parentCtx, armCtx context.Context, ev parallelWinningEvent) bool {
	waitForParallelLoserCleanup(ev.stopCleanup, ev.cleanupDone)
	observed := parallelObservedUsage(ev.preBuf)
	ev.armLeg.observedUsage.Store(observed)

	if ev.ttft.reached(armCtx) {
		var localErr error
		if ev.ttft.scope == ttftTimeoutGlobal {
			localErr = aipapi.ErrTTFTTimeout
		} else {
			localErr = ttftFailure(ev.ttft.scope, ev.entry.cand.Key)
		}
		return e.reportParallelArmOutcome(parentCtx, ev.coordinatorDone, ev.outcomeCh, parallelArmOutcome{
			cand:     ev.entry.cand,
			failErr:  localErr,
			bleg:     ev.tx.bleg,
			observed: observed,
			armLeg:   ev.armLeg,
			delta:    parallelFailureDeltaFromHistory(ev.localHist),
		}, ev.tx, ev.ready)
	}

	// The winning frame is read but the coordinator has not accepted the attempt
	// yet. Lease the transport now so a caller cancellation in that window starts
	// the owned bounded evidence read instead of tearing the provider body down
	// with its usage frame still unread. The coordinator's own handoff for an
	// accepted winner is idempotent; a not-accepted winner releases the lease
	// through the same terminal that disposes it.
	ev.tx.handoffTransport(parentCtx)
	waitParallelPreAcceptanceGate(parentCtx)
	parallelCrashPanic(armCtx, parallelCrashArmBeforeOffer)

	return e.reportParallelArmOutcome(parentCtx, ev.coordinatorDone, ev.outcomeCh, parallelArmOutcome{
		cand:  ev.entry.cand,
		ready: ev.ready,
		pending: pendingSelectionEffects{
			interleaved: ev.interleaved,
		},
		bleg:      ev.tx.bleg,
		observed:  observed,
		winnerBuf: ev.preBuf,
		armLeg:    ev.armLeg,
		turn:      ev.turn,
		delta:     parallelFailureDeltaFromHistory(ev.localHist),
	}, ev.tx, ev.ready)
}

// releaseLosers terminalizes every losing candidate exactly once. Each
// candidate is its own containment boundary: a panic while disposing one
// candidate must not strand the rest, which would leave their pins, leases and
// provider cost unrecorded, and must not escape into a caller that has no
// recovering owner (the reducer's winner path, the all-failed path and the
// terminal-decision path all call this directly). The recovered panic keeps its
// typed safety.PanicError identity for the caller's classification.
func (e *Executor) releaseLosers(ctx context.Context, aScope *leglifecycle.ALeg, legs []*parallelLeg) error {
	var cleanupErr error
	for _, leg := range legs {
		cleanupErr = errors.Join(cleanupErr, e.releaseLoserContained(ctx, aScope, leg))
	}
	return cleanupErr
}

// releaseLoserContained retries an interrupted disposition only when its
// terminal can be reused. A completed disposition may itself report a panic error.
func (e *Executor) releaseLoserContained(ctx context.Context, aScope *leglifecycle.ALeg, leg *parallelLeg) error {
	cleanupErr, panicErr := safety.CallValue(safety.BoundaryBackend, "parallel_race_loser_dispose", func() (error, error) {
		return e.releaseLoser(ctx, aScope, leg), nil
	})
	if panicErr == nil {
		return cleanupErr
	}
	if loserDispositionIsReplayable(leg) {
		cleanupErr = safety.Call(safety.BoundaryBackend, "parallel_race_loser_dispose_retry", func() error {
			return e.releaseLoser(ctx, aScope, leg)
		})
	}
	if pe, ok := panicErr.(*safety.PanicError); ok {
		e.tryLogParallelCleanupPanic(ctx, pe, "executor: isolated panic in parallel race loser dispose", diag.AttrOpts{CallID: leg.requestID})
	}
	return errors.Join(panicErr, cleanupErr)
}

// loserDispositionIsReplayable reports whether this candidate's terminal
// disposition can be run a second time without producing a second record. A
// ready attempt and a transaction both carry a single-shot terminal; the
// fresh-session branch reconstructs its session per call and therefore cannot.
func loserDispositionIsReplayable(leg *parallelLeg) bool {
	return leg != nil && (leg.ready != nil || leg.tx != nil)
}

// releaseLoser is one candidate's terminal disposition.
func (e *Executor) releaseLoser(ctx context.Context, aScope *leglifecycle.ALeg, leg *parallelLeg) error {
	usage, _ := leg.observedUsage.Load().(aipapi.Event)
	evidence := parallelLoserEvidence(usage, leg.recvErr)
	parallelCrashPanic(ctx, parallelCrashLoserDispose)

	switch {
	case leg.ready != nil:
		leg.ready.DisposeWithEvidence(ctx, IntentParallelLoser, evidence)
		return nil
	case leg.tx != nil:
		tx := leg.tx
		if tx.completed {
			return nil
		}
		evidence.TraceID = tx.reqFacts.traceID
		evidence.ALegID = tx.reqFacts.aLegID
		evidence.StartedAt = tx.openStartedAt
		res := tx.rollback(ctx, sdkterminal.CommandParallelLoser, evidence)
		return e.classifyLoserCleanupErr(ctx, leg, res.Result.Err)
	case leg.stream != nil || leg.authority.control != nil || leg.boundary != nil:
		sess := e.createSessionForParallelLeg(leg, aScope)
		res := sess.TerminalizeAttempt(ctx, IntentParallelLoser, evidence)
		return e.classifyLoserCleanupErr(ctx, leg, res.Result.Err)
	}
	return nil
}

type outcomeHandoff struct {
	outcome parallelArmOutcome
	ack     chan bool
}

// errParallelRaceCoordinatorLost is the terminal error for a race whose decision
// owner exited without publishing one. It is bounded and payload-free: a
// recovered panic carries its own typed safety.PanicError, and this sentinel
// only covers a secondary recovery failure.
var errParallelRaceCoordinatorLost = errors.New("executor: parallel race coordinator stopped without a decision")

type parallelDecisionSnapshot struct {
	outcomes []parallelArmOutcome
	fatalErr error
	canceled bool
	// terminalErr is set when the decision owner recovered an unexpected
	// panic on the coordinator or waiter. The race must not publish a winner
	// after that failure: the reducer disposes every owned attempt and returns
	// this error instead.
	terminalErr error
}

// reportParallelArmOutcome returns true only after the coordinator takes ownership.
func (e *Executor) reportParallelArmOutcome(
	parentCtx context.Context,
	coordinatorDone <-chan struct{},
	outcomeCh chan<- outcomeHandoff,
	outcome parallelArmOutcome,
	tx *attemptTx,
	ready *readyAttempt,
) bool {
	ackCh := make(chan bool, 1)
	outcomeCh <- outcomeHandoff{outcome: outcome, ack: ackCh}
	accepted := false
	select {
	case accepted = <-ackCh:
	case <-coordinatorDone:
		// The decision owner is gone and can no longer accept this offer. If
		// it already answered, the answer is buffered before coordinatorDone
		// closes, so prefer it; otherwise this offer was never accepted and
		// self-cleans through the existing rejected path. The arm never waits
		// forever on an answer nobody owns.
		select {
		case accepted = <-ackCh:
		default:
		}
	}
	if accepted {
		return true
	}

	if ready == nil && (tx == nil || tx.completed) {
		return false
	}

	cleanupCtx, cleanupCancel := detachedCleanupContext(parentCtx, cancelLosersTimeout)
	defer cleanupCancel()

	// The coordinator rejected this offer. The pre-acceptance lease owns the
	// attempt's single provider consumer, so the disposition joins that one
	// bounded read before it disposes the arm: the provider charge the attempt
	// already incurred is then carried by whichever path owns the rejection,
	// instead of being dropped with the frame unread. A stop that takes
	// precedence refuses the window first and keeps its immediate close.
	if tx != nil && tx.transport != nil {
		tx.transport.joinCallerGoneEvidence()
		if outcome.armLeg != nil {
			if leased, _ := outcome.armLeg.observedUsage.Load().(aipapi.Event); leased.CostPresent || leased.UsagePresence.Any() {
				outcome.observed = parallelWinnerUsage(leased)
			}
		}
	}

	// The same backend error may have panicked when the coordinator inspected
	// the offer. Preserve the usage and use safe failure evidence in that case.
	evidence, panicErr := safety.CallValue(safety.BoundaryBackend, "parallel_race_rejected_error", func() (attemptEvidence, error) {
		return parallelLoserEvidence(outcome.observed, outcome.failErr), nil
	})
	if panicErr != nil {
		evidence = parallelLoserEvidence(outcome.observed, panicErr)
	}
	if ready != nil {
		ready.DisposeWithEvidence(cleanupCtx, IntentParallelLoser, evidence)
	} else if tx != nil && !tx.completed {
		evidence.TraceID = tx.reqFacts.traceID
		evidence.ALegID = tx.reqFacts.aLegID
		evidence.StartedAt = tx.openStartedAt
		tx.rollback(cleanupCtx, sdkterminal.CommandParallelLoser, evidence)
	}
	if pe, ok := panicErr.(*safety.PanicError); ok {
		e.tryLogParallelCleanupPanic(parentCtx, pe, "executor: isolated panic classifying rejected parallel race arm", diag.AttrOpts{})
	}
	return false
}

func (e *Executor) tryOpenParallelGroup(
	ctx context.Context,
	req openNextRequest,
	candidates []routing.AttemptCandidate,
	nextCycle *interleavedstate.CycleState,
	stickyBackendID string,
	stickyBinding bool,
) (openedAttempt, error) {
	var zero openedAttempt
	interleaved := req.interleaved
	cycleAdvance := nextCycle
	var maxHandicap time.Duration
	for _, c := range candidates {
		maxHandicap = max(maxHandicap, c.Handicap)
	}
	entries := make([]legEntry, len(candidates))
	for i, c := range candidates {
		entries[i] = legEntry{cand: c, delay: maxHandicap - c.Handicap}
	}
	slices.SortStableFunc(entries, func(a, b legEntry) int { return cmp.Compare(a.delay, b.delay) })
	if req.progress.budget != nil {
		var limited []legEntry
		for _, e := range entries {
			if !req.progress.budget.tryAcquire() {
				break
			}
			limited = append(limited, e)
		}
		if len(limited) == 0 {
			return zero, fmt.Errorf("executor: %w", aipapi.ErrMaxRouteAttempts)
		}
		entries = limited
	}
	if cycleAdvance != nil {
		interleaved.Cycle = *cycleAdvance
		req.interleaved = interleaved
	}

	decisionCtx, decisionCancel := context.WithCancel(ctx)
	defer decisionCancel()
	stopOperatorWake := req.reqFacts.aScope.OnOperatorTermination(decisionCancel)
	defer stopOperatorWake()
	raceCtx, raceCancel := context.WithCancel(ctx)
	var evidenceReaders parallelEvidenceReaders
	defer raceCancel()
	fastForwardCh := make(chan struct{})
	var fastForwardOnce sync.Once
	broadcastFastForward := func() {
		fastForwardOnce.Do(func() { close(fastForwardCh) })
	}

	// Immutable facts snapshotted before the loop to achieve worker isolation
	frozenReqFacts := req.reqFacts
	frozenRouteFacts := req.routeFacts
	frozenInterleaved := req.interleaved
	// requestTTFT is the shared request budget that commits the first output.
	// Raced arms register their transport's pre-commit TTFT link on it so the
	// commit disarms every arm exactly once.
	requestTTFT := req.progress.ttft

	var frozenTTFT *ttftBudget
	if req.progress.ttft != nil {
		req.progress.ttft.mu.Lock()
		frozenTTFT = &ttftBudget{
			start:         req.progress.ttft.start,
			global:        req.progress.ttft.global,
			done:          req.progress.ttft.done,
			leafDeadlines: maps.Clone(req.progress.ttft.leafDeadlines),
		}
		req.progress.ttft.mu.Unlock()
	}

	outcomeCh := make(chan outcomeHandoff, len(entries))
	// coordinatorDone closes after the owner has answered any in-flight handoff
	// and stopped handling offers. Arms without an answer self-clean. A healthy
	// owner keeps rejecting late offers after publishing a decision.
	coordinatorDone := make(chan struct{})
	var wg sync.WaitGroup

	for _, entry := range entries {
		wg.Add(1)
		go func(entry legEntry) {
			var panicErr *safety.PanicError
			defer func() {
				wg.Done()
				e.tryLogParallelCleanupPanic(ctx, panicErr, "executor: isolated panic in parallel race leg", diag.AttrOpts{CallID: frozenReqFacts.traceID})
			}()

			// The whole leg runs on its own goroutine, which the request-level
			// recovery middleware cannot observe: an unrecovered panic here
			// terminates the process instead of failing one attempt. Isolate
			// the entire leg, not only the backend open, because candidate
			// evaluation already invokes backend capability resolvers before
			// the attempt transaction exists. A leg that panics before
			// startAttemptTx owns nothing to roll back; one that panics after
			// it is terminalized exactly like an open failure.
			var tx *attemptTx
			var ready *readyAttempt
			var armLeg *parallelLeg
			accepted := false
			defer func() {
				if r := recover(); r != nil {
					panicErr = safety.Capture(safety.BoundaryBackend, "parallel_race_leg", r)
					if accepted {
						return
					}
					_ = safety.Call(safety.BoundaryWorker, "parallel_race_leg_rollback", func() error {
						if tx != nil && !tx.completed {
							rollbackAttemptTxOpenFailure(ctx, tx, authorityDispositionReleaseOnly, usageevidence.LegOutcomeNeverStarted)
						}
						return nil
					})
					// HandoffReady leaves the ready attempt with the arm until
					// the coordinator accepts it. This includes rejected offers.
					if ready != nil {
						_ = safety.Call(safety.BoundaryWorker, "parallel_race_leg_ready_dispose", func() error {
							if armLeg != nil {
								if usage, _ := armLeg.observedUsage.Load().(aipapi.Event); usage.CostPresent || usage.UsagePresence.Any() {
									ready.setObservedUsage(parallelWinnerUsage(usage))
								}
							}
							cleanupCtx, cleanupCancel := detachedCleanupContext(ctx, cancelLosersTimeout)
							defer cleanupCancel()
							ready.Dispose(cleanupCtx, panicErr)
							return nil
						})
					}
				}
			}()

			armCtx, armCancel := context.WithCancel(raceCtx)
			var ttftDeadline ttftContextDeadline
			if frozenTTFT != nil {
				workerTTFT := &ttftBudget{
					start:         frozenTTFT.start,
					global:        frozenTTFT.global,
					done:          frozenTTFT.done,
					leafDeadlines: maps.Clone(frozenTTFT.leafDeadlines),
				}
				armCtx, armCancel, ttftDeadline = workerTTFT.scopedContext(raceCtx, e.now(), entry.cand.Key, entry.cand.Primary.TTFTTimeout)
			}
			defer armCancel()

			localHist := candidateFailureHistory{TransformExcludes: &transformExcludeTracker{}}
			reportOutcome := func(outcome parallelArmOutcome, tx *attemptTx, ready *readyAttempt) {
				accepted = e.reportParallelArmOutcome(ctx, coordinatorDone, outcomeCh, outcome, tx, ready)
			}
			if entry.delay > 0 {
				timer := time.NewTimer(entry.delay)
				select {
				case <-timer.C:
				case <-armCtx.Done():
					timer.Stop()
					reportOutcome(parallelArmOutcome{
						cand:    entry.cand,
						failErr: armCtx.Err(),
						delta:   parallelFailureDeltaFromHistory(localHist),
					}, nil, nil)
					return
				case <-fastForwardCh:
					timer.Stop()
				}
			}

			if err := armCtx.Err(); err != nil {
				reportOutcome(parallelArmOutcome{
					cand:    entry.cand,
					failErr: err,
					delta:   parallelFailureDeltaFromHistory(localHist),
				}, nil, nil)
				return
			}

			workerReqFacts := frozenReqFacts
			workerReqFacts.suppressThinker, workerReqFacts.suppressVisibleMemo = true, true

			plan := candidatePlan{
				cand:            entry.cand,
				stickyBackendID: stickyBackendID,
				stickyBinding:   stickyBinding,
				parallel:        true,
				parentCtx:       ctx,
				ttftBudget:      requestTTFT,
				ttftDeadline:    ttftDeadline,
			}

			evalOutcome, err := e.evaluateCandidate(armCtx, workerReqFacts, frozenRouteFacts, plan, frozenInterleaved)
			if err != nil {
				reportOutcome(parallelArmOutcome{
					cand:    entry.cand,
					failErr: err,
					delta:   parallelFailureDeltaFromHistory(localHist),
				}, nil, nil)
				return
			}
			localHist.noteContinuationMatch(armCtx, entry.cand)
			if !evalOutcome.accepted {
				if evalOutcome.rejection.kind == rejectAdmission {
					if stickyBinding && entry.cand.Primary.Backend == stickyBackendID {
						localHist.AffinityReset = "admission_reject"
					}
					// Mirror the sequential path's admission accounting so a
					// pin/native rejection is classified (and carried in the
					// failure delta) instead of being lost with the arm.
					if evalOutcome.rejection.admission.Requirements.Kind == aipapi.NegotiationReject {
						localHist.noteAdmissionError(evalOutcome.rejection.admission.Requirements.Err())
					}
					if evalOutcome.rejection.admission.ProjectionError != nil {
						localHist.noteAdmissionError(evalOutcome.rejection.admission.ProjectionError)
					}
				}
				reportOutcome(parallelArmOutcome{
					cand:      entry.cand,
					rejected:  true,
					rejection: cloneCandidateRejection(evalOutcome.rejection),
					delta:     parallelFailureDeltaFromHistory(localHist),
				}, nil, nil)
				return
			}

			tx, err = e.startAttemptTx(armCtx, workerReqFacts, frozenRouteFacts, entry.cand, nil, &localHist)
			if err != nil {
				reportOutcome(parallelArmOutcome{
					cand:    entry.cand,
					failErr: err,
					delta:   parallelFailureDeltaFromHistory(localHist),
				}, nil, nil)
				return
			}

			err = e.openAttemptTx(armCtx, tx, evalOutcome, plan)
			if err != nil {
				rollbackAttemptTxOpenFailure(ctx, tx, authorityDispositionReleaseOnly, usageevidence.LegOutcomeNeverStarted)
				reportOutcome(parallelArmOutcome{
					cand:                   entry.cand,
					failErr:                err,
					neverStartedWithdrawal: !tx.backendAttempted && errors.Is(err, leglifecycle.ErrBLegWithdrawn),
					bleg:                   tx.bleg,
					delta:                  parallelFailureDeltaFromHistory(localHist),
				}, nil, nil)
				return
			}
			if tx.completed {
				reportOutcome(parallelArmOutcome{
					cand:      entry.cand,
					rejected:  tx.adminSkipped,
					rejection: candidateRejection{kind: rejectAdminDisabled},
					completed: true,
					bleg:      tx.bleg,
					delta:     parallelFailureDeltaFromHistory(localHist),
				}, nil, nil)
				return
			}
			ready = tx.HandoffReady(pendingSelectionEffects{
				interleaved: frozenInterleaved,
			})
			ready.setDefaultEvidence(authorityDispositionLosing, sdkterminal.CommandParallelLoser, usageevidence.LegOutcomeFailed)
			if err := tx.commitLaunchOrRegister(armCtx, ready, workerReqFacts.aScope, false); err != nil {
				reportOutcome(parallelArmOutcome{
					cand:    entry.cand,
					failErr: err,
					bleg:    tx.bleg,
					delta:   parallelFailureDeltaFromHistory(localHist),
				}, nil, nil)
				return
			}
			parallelCrashPanic(armCtx, parallelCrashArmOpened)

			armLeg = &parallelLeg{
				billingCallState: frozenReqFacts.billingCallState,
				storeID:          frozenReqFacts.billingStoreID,
				requestID:        attemptRequestID(frozenReqFacts),
				boundaryScope:    frozenReqFacts.recvViews.Scope,
				billingCallID:    frozenReqFacts.billingCallID,
				boundary:         tx.boundary,
				cand:             entry.cand,
				bleg:             tx.bleg,
				stream:           tx.stream,
				authority:        tx.authLifecycle,
				delay:            entry.delay,
				interleaved:      frozenInterleaved,
				turn:             evalOutcome.turn,
				tx:               tx,
				ready:            ready,
				startedAt:        e.now(),
			}

			finishEvidence, err := evidenceReaders.admit(armCtx, armLeg.keepsLateProviderEvidence())
			if err != nil {
				// An unadmitted arm never reads. Its existing outcome handoff
				// leaves disposition with the reducer or the rejected worker.
				observed := emptyOperatorUsageShell()
				armLeg.observedUsage.Store(observed)
				reportOutcome(parallelArmOutcome{
					cand:     entry.cand,
					failErr:  err,
					bleg:     tx.bleg,
					observed: observed,
					armLeg:   armLeg,
					delta:    parallelFailureDeltaFromHistory(localHist),
				}, tx, ready)
				return
			}

			// A winning sibling cancels raceCtx, and the wire receive may not
			// observe that cancellation: providers (and the OpenAI SDK) block in
			// read until the body is closed. Terminalize this arm from the
			// cancellation owner so its cleanup cancels/closes the stream and
			// unblocks Recv, instead of making the winner's close wait for a
			// receive that can only end after someone else closes it. A billed
			// arm's owner lets the arm read its late provider usage first.
			defer finishEvidence()
			readDone := make(chan struct{})
			var readOnce sync.Once
			finishRead := func() { readOnce.Do(func() { close(readDone) }) }
			stopLoserCleanup, loserCleanupDone := e.watchParallelLoserArm(raceCtx, ctx, ready, armLeg, readDone)
			defer stopLoserCleanup()

			var operatorRecv operatorRecvContext
			defer operatorRecv.close()
			recvCtx := operatorRecv.bind(armCtx, workerReqFacts.aScope, tx.launchPermit)
			var preBuf []aipapi.Event
			for {
				ev, err := tx.stream.Recv(recvCtx)
				if permitErr := tx.launchPermit.Err(); permitErr != nil {
					err = permitErr
				}
				if err != nil {
					observed := e.abandonRaceArmRead(armCtx, raceCtx, armLeg, preBuf, stopLoserCleanup, loserCleanupDone, finishRead)
					var localErr error
					if ttftDeadline.expired(armCtx, err) {
						if ttftDeadline.scope == ttftTimeoutGlobal {
							localErr = aipapi.ErrTTFTTimeout
						} else {
							localErr = ttftFailure(ttftDeadline.scope, entry.cand.Key)
						}
					} else {
						localErr = err
					}

					reportOutcome(parallelArmOutcome{
						cand:     entry.cand,
						failErr:  localErr,
						bleg:     tx.bleg,
						observed: observed,
						armLeg:   armLeg,
						delta:    parallelFailureDeltaFromHistory(localHist),
					}, tx, ready)
					return
				}
				preBuf = append(preBuf, ev)
				costStored := armLeg.noteObservedUsage(ev, preBuf)
				signalParallelUsageStored(ctx, entry.cand.Key, costStored)
				if costStored {
					parallelCrashPanic(armCtx, parallelCrashArmAfterUsage)
				}
				if isWinningEvent(ev) {
					// Store the winning fact before readDone closes so the race
					// cancellation owner can never dispose this arm as a loser.
					armLeg.winner.Store(true)
					// Lease the winning arm's transport before the cancellation
					// owner can dispose this arm: a caller cancellation from this
					// frame until the coordinator answers must run the owned
					// bounded evidence read instead of closing the provider body
					// with the usage frame still unread. The coordinator's own
					// handoff for an accepted winner is idempotent; a winner the
					// coordinator never accepts releases the lease through the
					// same terminal that disposes it.
					tx.handoffTransport(ctx)
					// This arm's own receive ends at this frame, so there is no
					// live read left for its cancellation owner to wait on.
					// Closing the signal keeps a winning arm's disposition
					// identical to the existing path: the bounded wait belongs
					// to an arm that can still deliver unread provider money.
					finishRead()
					accepted = e.reportParallelWinningEvent(ctx, armCtx, parallelWinningEvent{
						outcomeCh:       outcomeCh,
						coordinatorDone: coordinatorDone,
						entry:           entry,
						tx:              tx,
						ready:           ready,
						armLeg:          armLeg,
						ttft:            ttftDeadline,
						preBuf:          preBuf,
						localHist:       localHist,
						interleaved:     frozenInterleaved,
						turn:            evalOutcome.turn,
						stopCleanup:     stopLoserCleanup,
						cleanupDone:     loserCleanupDone,
					})
					return
				}
			}
		}(entry)
	}

	allDoneCh := make(chan struct{})
	joinArms := func() {
		wg.Wait()
		close(allDoneCh)
	}
	waiterFailed := make(chan struct{})
	var waiterPanic atomic.Pointer[safety.PanicError]
	go func() {
		defer func() {
			if r := recover(); r != nil {
				pe := safety.Capture(safety.BoundaryWorker, "parallel_race_waiter", r)
				waiterPanic.Store(pe)
				close(waiterFailed)
				// Keep the arm join independent of a potentially blocked diagnostic.
				go joinArms()
				_ = safety.Call(safety.BoundaryWorker, "parallel_race_waiter_diagnostic", func() error {
					e.logParallelRacePanic(ctx, pe, "executor: isolated panic in parallel race waiter", diag.AttrOpts{CallID: req.reqFacts.traceID})
					return nil
				})
			}
		}()
		parallelCrashPanic(ctx, parallelCrashWaiter)
		joinArms()
	}()

	decisionCh := make(chan parallelDecisionSnapshot, 1)
	owner := &parallelDecisionOwner{
		e:                    e,
		traceID:              req.reqFacts.traceID,
		raceCancel:           raceCancel,
		outcomeCh:            outcomeCh,
		allDoneCh:            allDoneCh,
		done:                 coordinatorDone,
		waiterFailed:         waiterFailed,
		waiterPanic:          &waiterPanic,
		decisionCh:           decisionCh,
		broadcastFastForward: broadcastFastForward,
	}
	go owner.run(decisionCtx, ctx)

	var snapshot parallelDecisionSnapshot
	select {
	case snapshot = <-decisionCh:
	case <-decisionCtx.Done():
		raceCancel()
		snapshot = awaitParallelDecision(decisionCtx, decisionCh, coordinatorDone)
	case <-coordinatorDone:
		snapshot = awaitParallelDecision(ctx, decisionCh, coordinatorDone)
	}

	evidenceReaders.joinAbandoned(ctx, snapshot.canceled)
	reducer := newParallelRoundReducer(e, req, entries, candidates, cycleAdvance)
	reducer.losersDone = allDoneCh
	reducer.terminalErr = snapshot.terminalErr
	out, err := reducer.Reduce(decisionCtx, ctx, snapshot.outcomes)
	if scopeErr := req.reqFacts.aScope.Err(); errors.Is(scopeErr, leglifecycle.ErrOperatorTerminated) {
		if out.ready != nil {
			out.ready.Dispose(ctx, scopeErr)
		}
		return zero, scopeErr
	}
	return out, err
}

// awaitParallelDecision waits for publication or for the owner to finish making
// decisions. The decision channel is buffered and has a single writer, so a
// publication that raced shutdown is still readable. If the owner shut down
// without publishing, return a terminal error.
func awaitParallelDecision(
	ctx context.Context,
	decisionCh <-chan parallelDecisionSnapshot,
	coordinatorDone <-chan struct{},
) parallelDecisionSnapshot {
	select {
	case snapshot := <-decisionCh:
		return snapshot
	case <-coordinatorDone:
		select {
		case snapshot := <-decisionCh:
			return snapshot
		default:
			return parallelDecisionSnapshot{
				canceled:    ctx.Err() != nil,
				terminalErr: errParallelRaceCoordinatorLost,
			}
		}
	}
}

// parallelEvidenceReaders tracks only billed arms that reached their receive
// loop. An outstanding provider Open must not delay caller cancellation.
type parallelEvidenceReaders struct {
	mu     sync.Mutex
	sealed bool
	done   []<-chan struct{}
}

func (r *parallelEvidenceReaders) admit(ctx context.Context, billed bool) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	finish := r.track(billed)
	if finish == nil {
		return nil, context.Canceled
	}
	return finish, nil
}

func (r *parallelEvidenceReaders) track(billed bool) func() {
	if !billed {
		return func() {}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sealed {
		return nil
	}
	done := make(chan struct{})
	r.done = append(r.done, done)
	var once sync.Once
	return func() { once.Do(func() { close(done) }) }
}

// joinAbandoned gives the existing arm readers one shared bounded window before
// Execute's rollback can cancel the registered B-legs. The arms, not this join,
// read the streams and terminalize them. Deadline and explicit stops bypass it.
func (r *parallelEvidenceReaders) joinAbandoned(ctx context.Context, abandoned bool) {
	r.mu.Lock()
	r.sealed = true
	readers := r.done
	r.mu.Unlock()
	if !abandoned || context.Cause(ctx) != context.Canceled || len(readers) == 0 {
		return
	}
	timer := time.NewTimer(cancelProviderEvidenceBudget)
	defer timer.Stop()
	for _, done := range readers {
		select {
		case <-done:
		case <-timer.C:
			return
		}
	}
}

func (e *Executor) reduceParallelOutcomes(
	ctx context.Context,
	req openNextRequest,
	entries []legEntry,
	candidates []routing.AttemptCandidate,
	cycleAdvance *interleavedstate.CycleState,
	collectedOutcomes []parallelArmOutcome,
) (openedAttempt, error) {
	reducer := newParallelRoundReducer(e, req, entries, candidates, cycleAdvance)
	return reducer.Reduce(ctx, ctx, collectedOutcomes)
}

type legEntry struct {
	cand  routing.AttemptCandidate
	delay time.Duration
}

// parallelRoundReducer owns serial shared progress mutation, winner selection,
// stable failure merging, and loser terminalization for a parallel execution round.
type parallelRoundReducer struct {
	e            *Executor
	req          openNextRequest
	entries      []legEntry
	candidates   []routing.AttemptCandidate
	cycleAdvance *interleavedstate.CycleState
	losersDone   <-chan struct{}
	// terminalErr records a recovered panic on the decision owner. When set,
	// no winner may be published: Reduce disposes every owned attempt and leg,
	// returns this error, and lets the caller stop waiting.
	terminalErr error
}

func newParallelRoundReducer(
	e *Executor,
	req openNextRequest,
	entries []legEntry,
	candidates []routing.AttemptCandidate,
	cycleAdvance *interleavedstate.CycleState,
) *parallelRoundReducer {
	return &parallelRoundReducer{
		e:            e,
		req:          req,
		entries:      entries,
		candidates:   candidates,
		cycleAdvance: cycleAdvance,
	}
}

func (r *parallelRoundReducer) Reduce(
	ctx, parentCtx context.Context,
	collectedOutcomes []parallelArmOutcome,
) (openedAttempt, error) {
	var zero openedAttempt

	cleanupCtx, cleanupCancel := detachedCleanupContext(ctx, cancelLosersTimeout)
	defer cleanupCancel()

	var (
		winnerOut *parallelArmOutcome
		winnerBuf []aipapi.Event
		fatalErr  error
	)

	// 1. Winner Selection: Deterministic for same controlled arrival schedule.
	// Earliest arrival sequence number among ready outcomes wins.
	selectedWithdrawn := false
	outcomes := make(map[string]*parallelArmOutcome, len(collectedOutcomes))
	for i := range collectedOutcomes {
		o := &collectedOutcomes[i]
		outcomes[o.cand.Key] = o
		if o.ready != nil && o.failErr == nil {
			o.failErr = o.ready.launchError()
		}
		selectedWithdrawn = selectedWithdrawn || errors.Is(o.failErr, leglifecycle.ErrBLegWithdrawn)
		if isParallelFatalErr(o.failErr) {
			fatalErr = errors.Join(fatalErr, o.failErr)
		}
		if o.ready != nil && o.failErr == nil {
			if winnerOut == nil || o.arrival < winnerOut.arrival {
				winnerOut = o
			}
		}
	}

	if winnerOut != nil {
		winnerBuf = winnerOut.winnerBuf
		if winnerOut.ready != nil {
			// The winner read these provider frames before publication. Its
			// abort cleanup must carry the money the provider already charged,
			// whichever post-decision path terminalizes it.
			winnerOut.ready.setObservedUsage(parallelWinnerUsage(winnerOut.observed))
		}
	}

	// Terminalize all loser / late ready arm attempts exactly once. The
	// disposal carries whatever provider usage the arm already observed: the
	// loser's leg is the only record of the money the provider charged for it,
	// so disposing it without evidence would understate COGS and leave that
	// provider cost unreconciled.
	for i := range collectedOutcomes {
		o := &collectedOutcomes[i]
		if o.ready != nil && o != winnerOut {
			o.ready.DisposeWithEvidence(cleanupCtx, IntentParallelLoser, parallelLoserEvidence(o.observed, o.failErr))
		}
	}

	// 2. Build legs in stable entries order.
	legs := make([]parallelLeg, len(r.entries))
	for i, entry := range r.entries {
		legs[i] = parallelLeg{
			billingCallState: r.req.reqFacts.billingCallState,
			storeID:          r.req.reqFacts.billingStoreID,
			requestID:        attemptRequestID(r.req.reqFacts),
			boundaryScope:    r.req.reqFacts.recvViews.Scope,
			billingCallID:    r.req.reqFacts.billingCallID,
			cand:             entry.cand,
			delay:            entry.delay,
		}
		if o := outcomes[entry.cand.Key]; o != nil {
			if o.armLeg != nil {
				legs[i].stream = o.armLeg.stream
				legs[i].bleg = o.armLeg.bleg
				legs[i].authority = o.armLeg.authority
				legs[i].requestID = o.armLeg.requestID
				legs[i].boundaryScope = o.armLeg.boundaryScope
				legs[i].billingCallID = o.armLeg.billingCallID
				legs[i].boundary = o.armLeg.boundary
				legs[i].tx = o.armLeg.tx
				legs[i].ready = o.armLeg.ready
				legs[i].interleaved = o.armLeg.interleaved
				legs[i].startedAt = o.armLeg.startedAt
			}
			legs[i].recvErr = o.failErr
			if o.observed.Kind != "" {
				legs[i].observedUsage.Store(o.observed)
			}
		}
	}

	// 3. Handle a terminal decision-owner failure before any winner or caller
	// cancellation path can hide it. The owner is gone, so an arm that already
	// produced a ready attempt must not be published: dispose it with its
	// observed provider usage and release every other opened leg through the
	// same cleanup path used by the existing abort paths.
	if r.terminalErr != nil {
		abortErr := safety.Call(safety.BoundaryWorker, "parallel_race_terminal_winner_dispose", func() error {
			if winnerOut != nil && winnerOut.ready != nil {
				winnerOut.ready.Dispose(cleanupCtx, r.terminalErr)
			}
			return nil
		})
		abortErr = errors.Join(abortErr, safety.Call(safety.BoundaryWorker, "parallel_race_terminal_release", func() error {
			return r.releaseOpenedLegs(cleanupCtx, legs)
		}))
		if r.losersDone != nil {
			select {
			case <-r.losersDone:
			case <-cleanupCtx.Done():
				abortErr = errors.Join(abortErr, leglifecycle.ErrCleanupAbandoned)
			}
		}
		return zero, fmt.Errorf("executor: parallel race aborted: %w", errors.Join(r.terminalErr, fatalErr, abortErr, ctx.Err()))
	}

	// 4. Handle Context Cancellation. The parent context is consulted too:
	// its cancellation is visible before propagation reaches ctx.
	cancelErr := ctx.Err()
	if cancelErr == nil && parentCtx != nil {
		cancelErr = parentCtx.Err()
	}
	if cancelErr != nil {
		if winnerOut != nil && winnerOut.ready != nil {
			// The winner carries the provider usage it read before the race
			// decided: the canceled request disposes an unserved attempt, but
			// the provider money it observed was still charged to us.
			winnerOut.ready.Dispose(cleanupCtx, cancelErr)
		}
		if cleanupErr := r.releaseOpenedLegs(cleanupCtx, legs); cleanupErr != nil {
			return zero, errors.Join(cancelErr, cleanupErr)
		}
		return zero, cancelErr
	}

	// 5. Handle Fatal Errors (only when no ready winner exists).
	if fatalErr != nil && winnerOut == nil {
		cleanupErr := r.releaseOpenedLegs(cleanupCtx, legs)
		return zero, fmt.Errorf("executor: parallel race aborted: %w", errors.Join(fatalErr, cleanupErr))
	}

	// 6. Merge Exclusions and Candidate Failures in Stable Entries Order.
	if r.req.progress.excluded == nil {
		r.req.progress.excluded = make(map[string]struct{})
	}
	sh := r.req.progress.getFailures()

	for _, entry := range r.entries {
		o := outcomes[entry.cand.Key]
		if o == nil {
			sh.TransformExcludes.noteNonPolicyFailure()
			continue
		}

		if !o.rejected {
			sh.TransformExcludes.noteNonPolicyFailure()
		}
		if o.neverStartedWithdrawal || (o.rejected && o.rejection.kind == rejectAdminDisabled) {
			r.req.progress.budget.release()
		}
		if o.rejected {
			r.e.applyRejection(sh, o.cand, o.rejection)
			r.req.progress.excluded[o.cand.Key] = struct{}{}
		} else if o.completed || errors.Is(o.failErr, leglifecycle.ErrBLegWithdrawn) {
			r.req.progress.excluded[o.cand.Key] = struct{}{}
		}

		if sh != nil {
			o.delta.applyToShared(sh)
		}
	}

	// 7. Winner Outcome: Commit effects, terminalize losers, install bridge stream, return openedAttempt.
	if winnerOut != nil && winnerOut.ready != nil && winnerOut.failErr == nil {
		winnerIdx := -1
		for i := range legs {
			if legs[i].cand.Key == winnerOut.cand.Key {
				winnerIdx = i
				break
			}
		}

		pending := winnerOut.ready.Pending()
		committedInterleaved := pending.interleaved
		if winnerIdx >= 0 {
			legs[winnerIdx].interleaved = committedInterleaved
		}
		committedInterleaved, err := r.e.advanceInterleavedCycle(ctx, r.req.reqFacts.aLegID, committedInterleaved, r.cycleAdvance)
		if err != nil {
			return zero, r.e.cleanUpParallelFailure(ctx, r.req, legs, winnerIdx, winnerOut, r.losersDone, err)
		}

		if winnerOut.cand.MarkedFirst {
			if err := r.e.Store.SetWeightedFirstConsumed(ctx, r.req.reqFacts.aLegID, true); err != nil {
				return zero, r.e.cleanUpParallelFailure(ctx, r.req, legs, winnerIdx, winnerOut, r.losersDone, err)
			}
		}

		var losers []*parallelLeg
		for i := range legs {
			if i == winnerIdx {
				continue
			}
			if (legs[i].stream != nil || legs[i].boundary != nil || legs[i].authority.control != nil) && (legs[i].ready != nil || legs[i].tx == nil || !legs[i].tx.completed) {
				losers = append(losers, &legs[i])
			}
		}

		var losersDone <-chan error
		if r.losersDone != nil || len(losers) > 0 {
			done := make(chan error, 1)
			losersDone = done
			go func() {
				var cleanupErr, panicErr error
				if len(losers) > 0 {
					cleanupErr, panicErr = safety.CallValue(safety.BoundaryBackend, "parallel_cancel_losers", func() (error, error) {
						parallelCrashPanic(ctx, parallelCrashLoserDispatcher)
						cancelCtx, cancel := detachedCleanupContext(ctx, cancelLosersTimeout)
						defer cancel()
						return r.e.releaseLosers(cancelCtx, r.req.reqFacts.aScope, losers), nil
					})
				}
				if r.losersDone != nil {
					<-r.losersDone
				}
				done <- errors.Join(cleanupErr, panicErr)
				close(done)
				if pe, ok := panicErr.(*safety.PanicError); ok {
					r.e.logParallelRacePanic(ctx, pe, "executor: isolated panic in parallel race loser cleanup", diag.AttrOpts{CallID: r.req.reqFacts.traceID})
				}
			}()
		}

		winnerLeg := winnerOut.armLeg
		if winnerLeg == nil && winnerIdx >= 0 {
			winnerLeg = &legs[winnerIdx]
		}
		if winnerLeg == nil {
			winnerLeg = &parallelLeg{
				storeID:     r.req.reqFacts.billingStoreID,
				cand:        winnerOut.cand,
				bleg:        winnerOut.bleg,
				interleaved: committedInterleaved,
			}
		} else {
			winnerLeg.interleaved = committedInterleaved
		}

		winnerTurn := winnerOut.turn
		if winnerTurn == nil && winnerLeg != nil {
			winnerTurn = winnerLeg.turn
		}
		if err := r.e.commitInterleavedExecutorTurn(ctx, r.req.reqFacts.aLegID, winnerOut.cand.InterleavedRole, winnerTurn); err != nil {
			return zero, r.e.cleanUpParallelFailure(ctx, r.req, legs, winnerIdx, winnerOut, r.losersDone, err)
		}

		if err := winnerOut.ready.InstallBridgeStream(&parallelBridgeStream{
			winner:           winnerLeg,
			buf:              winnerBuf,
			losersDone:       losersDone,
			loserCleanupWait: cancelLosersTimeout,
			log:              r.e.Log,
			traceID:          r.req.reqFacts.traceID,
		}); err != nil {
			if r.req.progress.skipWithdrawnReady(cleanupCtx, winnerOut.ready) {
				return openedAttempt{interleaved: committedInterleaved}, nil
			}
			return zero, r.e.cleanUpParallelFailure(ctx, r.req, legs, winnerIdx, winnerOut, r.losersDone, err)
		}
		return openedAttempt{
			ready:       winnerOut.ready,
			interleaved: committedInterleaved,
			turn:        winnerTurn,
		}, nil
	}

	// 8. No Winner (All Arms Failed): Terminalize failed legs, record ParallelFailure in stable order.
	var parallelFailure error
	adminSkipped := false
	for i := range legs {
		leg := &legs[i]
		o := outcomes[leg.cand.Key]
		// A withdrawn winner may have canceled other arms before they reported.
		// Leave those candidates eligible for ordinary pre-output replanning.
		if o == nil && selectedWithdrawn {
			continue
		}
		r.req.progress.excluded[leg.cand.Key] = struct{}{}
		if o != nil && (errors.Is(o.failErr, leglifecycle.ErrBLegWithdrawn) || (o.rejected && o.rejection.kind == rejectAdminDisabled)) {
			adminSkipped = true
			continue
		}
		if leg.stream == nil {
			parallelFailure = errors.Join(parallelFailure, fmt.Errorf("candidate %q did not open a stream", leg.cand.Key))
			continue
		}
		failure := leg.recvErr
		if failure == nil {
			failure = errors.New("parallel leg ended before winner")
		}
		parallelFailure = errors.Join(parallelFailure, fmt.Errorf("candidate %q failed before winner: %w", leg.cand.Key, failure))
	}
	if cerr := r.releaseOpenedLegs(cleanupCtx, legs); cerr != nil {
		if selectedWithdrawn {
			return zero, cerr
		}
		parallelFailure = errors.Join(parallelFailure, cerr)
	}

	// Apply affinity reset in stable candidate order only on all-failure
	for _, entry := range r.entries {
		if o := outcomes[entry.cand.Key]; o != nil && o.delta.affinityReset != "" {
			r.e.clearAffinityBinding(ctx, r.req.reqFacts.traceID, r.req.routeFacts.affinityKey, r.req.routeFacts.affinitySet, o.delta.affinityReset)
		}
	}

	replanUnadmitted := selectedWithdrawn || (adminSkipped && !r.req.progress.budget.exhausted())
	if skipped := len(r.candidates) - len(legs); skipped > 0 && !replanUnadmitted {
		sh.TransformExcludes.noteNonPolicyFailure()
		parallelFailure = errors.Join(parallelFailure, fmt.Errorf("parallel race skipped %d leg(s) due max-attempt budget", skipped))
		for _, c := range r.candidates {
			r.req.progress.excluded[c.Key] = struct{}{}
		}
	}
	if parallelFailure != nil {
		sh.ParallelFailure = fmt.Errorf("executor: parallel race arm failed: %w", parallelFailure)
	}
	return openedAttempt{interleaved: r.req.interleaved}, nil
}

func isRoundAbortingFatalErr(err error) bool {
	return errors.Is(err, leglifecycle.ErrALegCanceled)
}

func isParallelFatalErr(err error) bool {
	return isParallelPolicyDenied(err) || errors.Is(err, aipapi.ErrMaxRouteAttempts) ||
		errors.Is(err, aipapi.ErrTTFTTimeout) ||
		errors.Is(err, leglifecycle.ErrALegCanceled)
}

// An unavailable provider's diagnostic cause is not an admission denial. Test
// joined siblings independently so an actual denial retains its fatal identity.
func isParallelPolicyDenied(err error) bool {
	for err != nil {
		switch e := err.(type) {
		case *authoritycoord.UnavailableError:
			return false
		case *aipapi.PolicyDecisionError:
			if e != nil && (e.Kind == aipapi.PolicyErrorKindFailure || e.Kind == aipapi.PolicyErrorKindMalformed) {
				return false
			}
		}
		if err == aipapi.ErrPolicyDenied {
			return true
		}
		if matcher, ok := err.(interface{ Is(error) bool }); ok && matcher.Is(aipapi.ErrPolicyDenied) {
			return true
		}
		if children, ok := err.(interface{ Unwrap() []error }); ok {
			return slices.ContainsFunc(children.Unwrap(), isParallelPolicyDenied)
		}
		err = errors.Unwrap(err)
	}
	return false
}

func isWinningEvent(ev aipapi.Event) bool {
	return (ev.Kind == aipapi.EventTextDelta || ev.Kind == aipapi.EventReasoningDelta) && strings.TrimSpace(ev.Delta) != ""
}

func detachedCleanupContext(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	} else {
		parent = context.WithoutCancel(parent)
	}
	if timeout <= 0 {
		return parent, func() {}
	}
	return context.WithTimeout(parent, timeout)
}

func (r *parallelRoundReducer) releaseOpenedLegs(ctx context.Context, legs []parallelLeg) error {
	var opened []*parallelLeg
	for i := range legs {
		if (legs[i].stream != nil || legs[i].boundary != nil || legs[i].authority.control != nil) && (legs[i].ready != nil || legs[i].tx == nil || !legs[i].tx.completed) {
			opened = append(opened, &legs[i])
		}
	}
	return r.e.releaseLosers(ctx, r.req.reqFacts.aScope, opened)
}

func rollbackAttemptTxOpenFailure(ctx context.Context, tx *attemptTx, disposition attemptAuthorityDisposition, outcome usageevidence.LegOutcome) {
	if tx == nil || tx.completed {
		return
	}
	tx.rollbackSimple(ctx, sdkterminal.CommandBackendOpenFailure, disposition, outcome, nil, "")
}

func (e *Executor) cleanUpParallelFailure(ctx context.Context, req openNextRequest, legs []parallelLeg, winner int, wo *parallelArmOutcome, losersDone <-chan struct{}, err error) error {
	cleanupCtx, cleanupCancel := detachedCleanupContext(ctx, cancelLosersTimeout)
	defer cleanupCancel()
	if wo != nil && wo.ready != nil {
		wo.ready.Dispose(cleanupCtx, err)
	}
	var toClean []*parallelLeg
	for i := range legs {
		if i != winner && (legs[i].stream != nil || legs[i].boundary != nil || legs[i].authority.control != nil) && (legs[i].ready != nil || legs[i].tx == nil || !legs[i].tx.completed) {
			toClean = append(toClean, &legs[i])
		}
	}
	cleanupErr := e.releaseLosers(cleanupCtx, req.reqFacts.aScope, toClean)
	if losersDone != nil {
		select {
		case <-losersDone:
		case <-cleanupCtx.Done():
			cleanupErr = errors.Join(cleanupErr, cleanupCtx.Err())
		}
	}
	return errors.Join(err, cleanupErr)
}

type parallelBridgeStream struct {
	winner           *parallelLeg
	buf              []aipapi.Event
	bufIdx           int
	finished         atomic.Bool
	closed           atomic.Bool
	losersDone       <-chan error
	loserCleanupWait time.Duration
	log              *slog.Logger
	traceID          string
}

func (s *parallelBridgeStream) Recv(ctx context.Context) (aipapi.Event, error) {
	if s.finished.Load() {
		return aipapi.Event{}, io.EOF
	}
	idx := s.bufIdx
	if idx < len(s.buf) {
		ev := s.buf[idx]
		s.bufIdx++
		if ev.Kind == aipapi.EventResponseFinished {
			s.finished.Store(true)
		}
		return ev, nil
	}
	if s.winner.stream == nil {
		s.finished.Store(true)
		return aipapi.Event{}, io.EOF
	}
	ev, err := s.winner.stream.Recv(ctx)
	if err != nil {
		s.finished.Store(true)
		return aipapi.Event{}, err
	}
	if ev.Kind == aipapi.EventResponseFinished {
		s.finished.Store(true)
	}
	return ev, nil
}

func (s *parallelBridgeStream) Cancel(ctx context.Context, cause aipapi.CancelCause) aipapi.CancelResult {
	if s.winner != nil && s.winner.stream != nil {
		s.finished.Store(true)
		return s.winner.stream.Cancel(ctx, cause)
	}
	return aipapi.CancelResult{}
}

func (s *parallelBridgeStream) Close() error {
	if !s.closed.CompareAndSwap(false, true) {
		return nil
	}
	s.finished.Store(true)
	var closeErr error
	if s.losersDone != nil {
		wait := cmp.Or(s.loserCleanupWait, cancelLosersTimeout)
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case err, ok := <-s.losersDone:
			if ok && err != nil {
				closeErr = errors.Join(closeErr, err)
			}
		case <-timer.C:
			// A loser that will not finish its cleanup must not fail the served
			// winner's terminal path: that would neither stop the loser nor bill
			// the winner the provider already charged for. The loser's own
			// cancellation owner keeps the bounded close running and records its
			// observed evidence; the abandonment is explicit here.
			loserErr := fmt.Errorf("parallel race loser cleanup timed out after %s", wait)
			if s.log != nil {
				s.log.WarnContext(context.Background(), "executor: parallel race loser cleanup abandoned",
					slog.String("call_id", s.traceID),
					slog.String("error", loserErr.Error()),
				)
			}
		}
	}
	if s.winner != nil && s.winner.stream != nil {
		if err := s.winner.stream.Close(); err != nil {
			closeErr = errors.Join(closeErr, err)
		}
	}
	return closeErr
}

// prefetchedUsageEvidence is the immutable raw prefix already read by the arm,
// not a derived total or a new provider read. Native sideband remains the
// authoritative source when enabled; otherwise terminal capture dedupes the
// prefix against normal canonical replay by its existing source identities.
func (s *parallelBridgeStream) prefetchedUsageEvidence() []aipapi.Event {
	if s == nil || hasHostOnlyEconomicEvidenceSource(s.winnerEvidenceStream()) {
		return nil
	}
	return s.buf
}

// Evidence delegation (Requirement 4.3): the parallel bridge replaces
// the winner inner after a successful (already bound) open, so the existing
// live/checkpoint/terminal consumers drain through it. Without forwarding,
// the embedded winner stream's provider-owned evidence capabilities stay
// hidden and the winner attempt terminalizes without its bound native
// evidence while unbridged losers keep theirs. The bridge forwards the five
// evidence methods to the winner stream without taking queue, checkpoint,
// or drain ownership: no storage, no terminalization, no Close/Cancel/Recv
// change.
// bridge and chain semantics cannot drift.
func (s *parallelBridgeStream) winnerEvidenceStream() aipapi.ManagedEventStream {
	if s == nil || s.winner == nil {
		return nil
	}
	return s.winner.stream
}

func (s *parallelBridgeStream) BindEconomicEvidence(identity coremetering.ObservationIdentity) {
	if s == nil {
		return
	}
	delegateBindEconomicEvidence(s.winnerEvidenceStream(), identity)
}

func (s *parallelBridgeStream) DrainUsageEvidence() []aipapi.Event {
	if s == nil {
		return nil
	}
	return delegateDrainUsageEvidence(s.winnerEvidenceStream())
}

func (s *parallelBridgeStream) DrainEconomicObservations() []metering.Observation {
	if s == nil {
		return nil
	}
	return delegateDrainEconomicObservations(s.winnerEvidenceStream())
}

func (s *parallelBridgeStream) DrainEconomicEvidenceRecords() []execbackend.EconomicEvidence {
	if s == nil {
		return nil
	}
	return delegateDrainEconomicEvidenceRecords(s.winnerEvidenceStream())
}

func (s *parallelBridgeStream) AccountingEvidenceEnabled() bool {
	if s == nil {
		return false
	}
	return delegateAccountingEvidenceEnabled(s.winnerEvidenceStream())
}

var (
	_ coremetering.ProviderEvidenceBinder = (*parallelBridgeStream)(nil)
	_ aipapi.UsageEvidenceSource          = (*parallelBridgeStream)(nil)
	_ metering.ObservationSource          = (*parallelBridgeStream)(nil)
	_ execbackend.EconomicEvidenceSource  = (*parallelBridgeStream)(nil)
)

type parallelArmOutcome struct {
	cand                   routing.AttemptCandidate
	ready                  *readyAttempt
	failErr                error
	pending                pendingSelectionEffects
	rejected               bool
	rejection              candidateRejection
	completed              bool
	neverStartedWithdrawal bool
	delta                  parallelFailureDelta
	arrival                uint64
	observed               aipapi.Event
	bleg                   b2bua.BLegRecord
	armLeg                 *parallelLeg
	winnerBuf              []aipapi.Event
	turn                   InterleavedTurn
}

type parallelFailureDelta struct {
	transform             transformExcludeSummary
	capabilityReject      aipapi.NegotiationResult
	transportReject       aipapi.TransportNegotiationResult
	admissionErr          error
	continuationRejection error
	continuationMatched   bool
	contextLimit          bool
	parallelFailure       error
	affinityReset         string
	// swallowedUpstreamFailure carries the typed upstream failure a worker
	// observed (a backend that opened no stream) across the worker/reducer
	// boundary, so the shared history keeps the backend identity and phase
	// instead of only the joined message.
	swallowedUpstreamFailure error
}

func cloneCandidateRejection(r candidateRejection) candidateRejection {
	r.admission.Capability.Missing = slices.Clone(r.admission.Capability.Missing)
	return r
}

func parallelFailureDeltaFromHistory(h candidateFailureHistory) parallelFailureDelta {
	d := parallelFailureDelta{
		capabilityReject:         h.CapabilityReject,
		transportReject:          h.TransportReject,
		admissionErr:             h.AdmissionErr,
		continuationRejection:    h.ContinuationRejection,
		continuationMatched:      h.ContinuationMatched,
		contextLimit:             h.ContextLimit,
		parallelFailure:          h.ParallelFailure,
		affinityReset:            h.AffinityReset,
		swallowedUpstreamFailure: h.SwallowedUpstreamFailure,
	}
	d.transform = h.TransformExcludes.snapshot()
	if len(d.capabilityReject.Missing) > 0 {
		d.capabilityReject.Missing = slices.Clone(d.capabilityReject.Missing)
	}
	return d
}

func (d parallelFailureDelta) applyToShared(target *candidateFailureHistory) {
	if target == nil {
		return
	}
	if target.TransformExcludes == nil {
		target.TransformExcludes = &transformExcludeTracker{}
	}
	target.TransformExcludes.merge(d.transform)

	if d.capabilityReject.Kind != "" {
		cp := d.capabilityReject
		if len(cp.Missing) > 0 {
			cp.Missing = slices.Clone(cp.Missing)
		}
		target.CapabilityReject = cp
	}
	if d.transportReject.Kind != "" {
		target.TransportReject = d.transportReject
	}
	if d.admissionErr != nil {
		target.AdmissionErr = d.admissionErr
	}
	if d.continuationRejection != nil {
		target.ContinuationRejection = d.continuationRejection
	}
	if d.continuationMatched {
		target.ContinuationMatched = true
	}
	if d.contextLimit {
		target.ContextLimit = true
	}
	if d.parallelFailure != nil {
		target.ParallelFailure = d.parallelFailure
	}
	if d.swallowedUpstreamFailure != nil {
		target.SwallowedUpstreamFailure = d.swallowedUpstreamFailure
	}
	if d.affinityReset != "" {
		target.AffinityReset = d.affinityReset
	}
}

func delegateBindEconomicEvidence(inner aipapi.ManagedEventStream, identity coremetering.ObservationIdentity) {
	if inner == nil {
		return
	}
	binder, ok := inner.(coremetering.ProviderEvidenceBinder)
	if !ok || binder == nil {
		return
	}
	binder.BindEconomicEvidence(identity)
}

// delegateDrainUsageEvidence forwards the independent legacy usage drain.
func delegateDrainUsageEvidence(inner aipapi.ManagedEventStream) []aipapi.Event {
	if inner == nil {
		return nil
	}
	legacySource, ok := inner.(aipapi.UsageEvidenceSource)
	if !ok || legacySource == nil {
		return nil
	}
	return legacySource.DrainUsageEvidence()
}

// delegateDrainEconomicObservations forwards the native observation drain.
func delegateDrainEconomicObservations(inner aipapi.ManagedEventStream) []metering.Observation {
	if inner == nil {
		return nil
	}
	nativeSource, ok := inner.(metering.ObservationSource)
	if !ok || nativeSource == nil {
		return nil
	}
	return nativeSource.DrainEconomicObservations()
}

// delegateDrainEconomicEvidenceRecords forwards rich records unchanged
// when the wrapped stream carries them; otherwise it lifts native
// observations into the neutral carrier, exactly matching the canonical
// native-only consumer path (rememberEconomicObservationOnce wraps the same
// carrier with empty coverage). Consumers prefer the rich branch, so a bare
// delegation would shadow native-only streams; the lift keeps each
// provider-owned batch draining once, and no coverage or reason is invented.
// Rich and native are never drained for the same batch here.
func delegateDrainEconomicEvidenceRecords(inner aipapi.ManagedEventStream) []execbackend.EconomicEvidence {
	if inner == nil {
		return nil
	}
	richSource, ok := inner.(execbackend.EconomicEvidenceSource)
	if ok && richSource != nil {
		return richSource.DrainEconomicEvidenceRecords()
	}
	nativeSource, ok := inner.(metering.ObservationSource)
	if !ok || nativeSource == nil {
		return nil
	}
	observations := nativeSource.DrainEconomicObservations()
	if len(observations) == 0 {
		return nil
	}
	records := make([]execbackend.EconomicEvidence, 0, len(observations))
	for _, observation := range observations {
		records = append(records, execbackend.EconomicEvidence{Observation: observation})
	}
	return records
}

// delegateAccountingEvidenceEnabled preserves the wrapped stream's
// explicit accounting state when it reports one; otherwise it recognizes
// genuine rich, native, or legacy capability. A capability-free stream stays
// false even though the adapters themselves expose drain methods.
func delegateAccountingEvidenceEnabled(inner aipapi.ManagedEventStream) bool {
	if inner == nil {
		return false
	}
	if state, ok := inner.(interface{ AccountingEvidenceEnabled() bool }); ok && state != nil {
		return state.AccountingEvidenceEnabled()
	}
	if legacySource, ok := inner.(aipapi.UsageEvidenceSource); ok && legacySource != nil {
		return true
	}
	if richSource, ok := inner.(execbackend.EconomicEvidenceSource); ok && richSource != nil {
		return true
	}
	nativeSource, ok := inner.(metering.ObservationSource)
	return ok && nativeSource != nil
}
