package runtime

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/core/safety"
)

// parallelDecisionOwner is the single goroutine that owns the race decision,
// the in-flight handoff answer and the one publication. Keeping that state on a
// struct makes the ownership explicit: only this goroutine appends accepted
// outcomes, answers an offer or publishes, and its recovery is the last writer
// before done closes. The request context travels as a parameter, never as a
// retained field.
type parallelDecisionOwner struct {
	e                    *Executor
	traceID              string
	raceCancel           context.CancelFunc
	outcomeCh            <-chan outcomeHandoff
	allDoneCh            <-chan struct{}
	done                 chan struct{}
	waiterFailed         <-chan struct{}
	waiterPanic          *atomic.Pointer[safety.PanicError]
	decisionCh           chan<- parallelDecisionSnapshot
	broadcastFastForward func()

	arrivalSeq       uint64
	accepting        bool
	published        bool
	acceptedOutcomes []parallelArmOutcome
	fatalErr         error
	pendingAck       chan bool
	pendingAccepted  bool
	abortErr         error
}

// canceled reports caller cancellation on either the decision context or
// the parent it derives from. Propagation closes the parent's Done channel
// before it reaches the decision context, so a descendant-only check can
// still pass while the caller cancel that released a parked winner is
// still propagating.
func (o *parallelDecisionOwner) canceled(ctx, parentCtx context.Context) bool {
	if ctx.Err() != nil {
		return true
	}
	return parentCtx != nil && parentCtx.Err() != nil
}

func (o *parallelDecisionOwner) run(ctx, parentCtx context.Context) {
	defer o.finish(ctx, parentCtx)

	o.accepting = true
	callerDone := ctx.Done()
	for {
		select {
		case handoff := <-o.outcomeCh:
			o.handleHandoff(ctx, parentCtx, handoff, false)
		case <-callerDone:
			callerDone = nil
			o.publishDecision(true)
		case <-o.waiterFailed:
			o.publishDecision(o.canceled(ctx, parentCtx))
			return
		case <-o.allDoneCh:
			o.drainAfterAllDone(ctx, parentCtx)
			return
		}
	}
}

func (o *parallelDecisionOwner) drainAfterAllDone(ctx, parentCtx context.Context) {
	for {
		select {
		case handoff := <-o.outcomeCh:
			o.handleHandoff(ctx, parentCtx, handoff, true)
		default:
			if !o.published {
				o.publishDecision(o.canceled(ctx, parentCtx))
			}
			return
		}
	}
}

func (o *parallelDecisionOwner) handleHandoff(ctx, parentCtx context.Context, handoff outcomeHandoff, drain bool) {
	o.arrivalSeq++
	outcome := handoff.outcome
	outcome.arrival = o.arrivalSeq
	o.pendingAck = handoff.ack
	o.pendingAccepted = false
	parallelCrashPanic(ctx, parallelCrashCoordinatorOffer)

	if !o.accepting {
		// Post-decision or post-cancellation outcome: reject ownership so the
		// worker self-cleans.
		o.answerPending(false)
		return
	}

	if outcome.ready != nil && outcome.failErr == nil {
		outcome.failErr = outcome.ready.launchError()
		if outcome.failErr == nil && !o.canceled(ctx, parentCtx) {
			o.e.handoffParallelWinnerTransport(ctx, &outcome)
			// This final entry check is the race-selection boundary. A later
			// withdrawal is recovered as a selected but unbridged attempt.
			outcome.failErr = outcome.ready.launchError()
		}
	}
	if !drain && (outcome.rejected || outcome.failErr != nil || outcome.completed) {
		if outcome.cand.Handicap > 0 {
			o.broadcastFastForward()
		}
	}
	if !drain && isRoundAbortingFatalErr(outcome.failErr) {
		o.fatalErr = errors.Join(o.fatalErr, outcome.failErr)
		o.appendAccepted(outcome)
		o.answerPending(true)
		o.publishDecision(false)
		return
	}
	if isParallelFatalErr(outcome.failErr) {
		o.fatalErr = errors.Join(o.fatalErr, outcome.failErr)
	}

	if outcome.ready != nil && outcome.failErr == nil && !o.canceled(ctx, parentCtx) {
		// Accept the winner, append it to the decision snapshot, and only then
		// answer the arm. A panic before the answer rejects the offer; one
		// after it leaves ownership with the reducer.
		o.appendAccepted(outcome)
		parallelCrashPanic(ctx, parallelCrashCoordinatorAccepted)
		o.answerPending(true)
		o.publishDecision(false)
		parallelCrashPanic(ctx, parallelCrashCoordinatorDecided)
		return
	}

	// Pre-winner non-fatal failure / rejection / completed: accept ownership
	// so the reducer owns cleanup and deltas.
	o.appendAccepted(outcome)
	o.answerPending(true)
}

func (o *parallelDecisionOwner) appendAccepted(outcome parallelArmOutcome) {
	o.acceptedOutcomes = append(o.acceptedOutcomes, outcome)
	o.pendingAccepted = true
}

// answerPending releases the one handoff this goroutine currently owns. The ack
// channel is buffered and only this goroutine writes it; the non-blocking send
// keeps a duplicate answer after a recovered panic from blocking on a buffer the
// arm has not drained yet.
func (o *parallelDecisionOwner) answerPending(accepted bool) {
	if o.pendingAck != nil {
		select {
		case o.pendingAck <- accepted:
		default:
		}
	}
	o.pendingAck = nil
	o.pendingAccepted = false
}

func (o *parallelDecisionOwner) publishDecision(canceled bool) {
	if o.published {
		return
	}
	if pe := o.waiterPanic.Load(); pe != nil {
		o.abortErr = errors.Join(o.abortErr, pe)
		o.fatalErr = errors.Join(o.fatalErr, pe)
	}
	o.published = true
	o.accepting = false
	o.raceCancel()

	snapshotOutcomes := make([]parallelArmOutcome, len(o.acceptedOutcomes))
	copy(snapshotOutcomes, o.acceptedOutcomes)
	o.decisionCh <- parallelDecisionSnapshot{
		outcomes:    snapshotOutcomes,
		fatalErr:    o.fatalErr,
		canceled:    canceled,
		terminalErr: o.abortErr,
	}
}

func (o *parallelDecisionOwner) finish(ctx, parentCtx context.Context) {
	r := recover()
	if r == nil {
		close(o.done)
		return
	}
	pe := safety.Capture(safety.BoundaryWorker, "parallel_race_coordinator", r)
	// The in-flight handoff may already own an accepted outcome (for example a
	// panic after the winner transport handoff). Answer it before the arm can
	// observe done. Release the caller and all waiting arms before logging.
	o.answerPending(o.pendingAccepted)
	if !o.published {
		o.abortErr = errors.Join(o.abortErr, pe)
		o.fatalErr = errors.Join(o.fatalErr, pe)
		o.publishDecision(o.canceled(ctx, parentCtx))
	}
	close(o.done)
	_ = safety.Call(safety.BoundaryWorker, "parallel_race_coordinator_diagnostic", func() error {
		o.e.logParallelRacePanic(ctx, pe, "executor: isolated panic in parallel race coordinator", diag.AttrOpts{CallID: o.traceID})
		return nil
	})
}
