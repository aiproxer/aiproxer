package runtime

import "context"

// parallelCrashStage names a fixed production step on the parallel race
// coordinator, waiter or arm. A test installs a stage hook through the request
// context to make that step panic deterministically; production requests
// install no hook, so every call below is a no-op and the race path is
// unchanged.
//
// The seam exists because the steps it names run on goroutines the test cannot
// call directly: the scheduler, not the test, decides which handoff the
// coordinator receives first. Injecting through a fixed step keeps the
// recovered-panic rows deterministic instead of timing-dependent.
type parallelCrashStage string

const (
	parallelCrashCoordinatorOffer    parallelCrashStage = "coordinator_offer"
	parallelCrashCoordinatorAccepted parallelCrashStage = "coordinator_accepted"
	parallelCrashCoordinatorDecided  parallelCrashStage = "coordinator_decided"
	parallelCrashWaiter              parallelCrashStage = "waiter"
	parallelCrashArmOpened           parallelCrashStage = "arm_opened"
	parallelCrashArmAfterUsage       parallelCrashStage = "arm_after_usage"
	// parallelCrashArmBeforeOffer runs after the arm won and leased its
	// transport but before the winning outcome exists. Ownership of the ready
	// attempt has not moved yet, so the arm's recovery must dispose it.
	parallelCrashArmBeforeOffer parallelCrashStage = "arm_before_offer"
	// parallelCrashLoserDispose runs inside the loser-cleanup loop, immediately
	// before one candidate's dispose. The loser-cleanup loop must survive it and
	// still terminalize the remaining candidates.
	parallelCrashLoserDispose parallelCrashStage = "loser_dispose"
	// parallelCrashLoserWatchDispose runs inside a losing arm's cancellation
	// owner, immediately before it disposes the attempt it owns. That owner is
	// the only path that terminalizes the arm, so its recovery must dispose.
	parallelCrashLoserWatchDispose parallelCrashStage = "loser_watch_dispose"
	// parallelCrashLoserDispatcher runs inside the race's loser-cleanup
	// goroutine before it disposes any candidate. A panic here is the one the
	// race-level recovery must report, and the one no per-candidate boundary
	// can contain.
	parallelCrashLoserDispatcher parallelCrashStage = "loser_dispatcher"
)

type parallelCrashGateKey struct{}

// withParallelCrashPanic installs the test-only stage hook on a request
// context. The hook runs on the owning race goroutine; if it panics, the
// existing recovery must still publish one terminal decision and stop every
// arm.
func withParallelCrashPanic(ctx context.Context, panicAt func(parallelCrashStage)) context.Context {
	if ctx == nil || panicAt == nil {
		return ctx
	}
	return context.WithValue(ctx, parallelCrashGateKey{}, panicAt)
}

func parallelCrashPanic(ctx context.Context, stage parallelCrashStage) {
	if ctx == nil {
		return
	}
	panicAt, _ := ctx.Value(parallelCrashGateKey{}).(func(parallelCrashStage))
	if panicAt != nil {
		panicAt(stage)
	}
}
