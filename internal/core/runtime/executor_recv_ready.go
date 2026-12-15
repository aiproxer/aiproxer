package runtime

import (
	"context"
	"errors"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
)

// EventReady is the non-blocking readiness peek the frontend pump uses to
// coalesce flushes over already-buffered events. It reports true only in
// the state where the following Recv provably returns a buffered backend
// event without reading the network, opening a replacement, eating a
// buffered lifecycle marker, or diverting through any buffering stage:
// output committed (retries and failovers are legally over), the inner
// stream itself reporting a buffered event, no deferred terminal work or
// pending continuation lifecycle marker, the fast-rail eligibility mask
// fully set, and every per-event fast-rail recheck clear (the same helper
// tryFastRailTextDelta gates on, so the peek can never drift from the
// rail's own conditions).
//
// The peek consumes nothing and runs no dispatch: Recv stays the sole
// dispatch path, so every latch, gate, and terminal effect of the delivered
// event happens exactly once inside Recv as today. Any doubt is false.
//
// Check order is cost-ordered: the inner peek is a lock-light buffered
// check, so upstream-paced streams (the overwhelming majority) skip the
// facts copy, mask evaluation, and per-event rechecks entirely.
func (s *retryRecvStream) EventReady(ctx context.Context) bool {
	if s == nil || ctx == nil || ctx.Err() != nil {
		return false
	}
	p := s.responsePipeline
	terminal := s.terminal
	if p == nil || terminal == nil {
		return false
	}
	if !terminal.committed() || terminal.finished() {
		return false
	}
	attempt := s.attempt.snapshot()
	if attempt == nil {
		return false
	}
	if errors.Is(terminal.executionErr(attempt), leglifecycle.ErrOperatorTerminated) {
		return false
	}
	if s.attempt.publicationIsClosed() {
		return false
	}
	if !attempt.innerEventReady(ctx) {
		return false
	}
	if attempt.hasDeferredTerminalWork() {
		return false
	}
	if p.continuationLifecyclePendingNow() {
		return false
	}
	facts := receiveRequestFacts(s)
	if !attempt.fastRailEligibleMask(p, facts) {
		return false
	}
	return fastRailPerEventRechecksClear(ctx, facts, attempt, p)
}

// innerEventReady forwards the readiness peek to the attempt's current
// backend stream. An ended or absent inner stream, and one that does not
// implement the peek, report false.
func (a *attemptSession) innerEventReady(ctx context.Context) bool {
	if a == nil {
		return false
	}
	slot := a.innerSnapshot()
	if slot == nil || slot.hasEnded() {
		return false
	}
	peeker, ok := slot.stream.(interface{ EventReady(context.Context) bool })
	return ok && peeker.EventReady(ctx)
}
