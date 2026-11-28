package runtime

import "context"

// parallelPreAcceptanceGate is the test-only synchronization seam for the
// pre-acceptance window of a parallel race. It parks the locally winning arm
// on its one existing production step — the offer to the coordinator — so a
// test can cancel the caller before the coordinator accepts it, instead of
// relying on the scheduler to order the two.
//
// Production requests install no gate, so the wait below is a no-op and the
// offer's ordering is unchanged. It adds no admission, lifecycle or retry
// mechanism: the only behavior it can influence is when the already-existing
// offer happens relative to a cancellation the test itself performs.
type parallelPreAcceptanceGateKey struct{}

type parallelPreAcceptanceGate struct {
	ready         chan<- struct{}
	release       <-chan struct{}
	onUsageStored func(string)
}

// withParallelPreAcceptanceGate installs the test-only gate on a request
// context. Tests pass the same channels they use to observe the offer and to
// release it.
func withParallelPreAcceptanceGate(ctx context.Context, ready chan<- struct{}, release <-chan struct{}) context.Context {
	if ctx == nil || ready == nil || release == nil {
		return ctx
	}
	return context.WithValue(ctx, parallelPreAcceptanceGateKey{}, &parallelPreAcceptanceGate{ready: ready, release: release})
}

func signalParallelUsageStored(ctx context.Context, candidate string, costStored bool) {
	if !costStored {
		return
	}
	gate, _ := ctx.Value(parallelPreAcceptanceGateKey{}).(*parallelPreAcceptanceGate)
	if gate != nil && gate.onUsageStored != nil {
		gate.onUsageStored(candidate)
	}
}

// waitParallelPreAcceptanceGate reports that the winning arm reached its offer
// and waits for the test to release it. With no gate installed it returns
// immediately, which is every production request. A request end releases the
// wait too: a canceled caller must never be parked on a test seam.
func waitParallelPreAcceptanceGate(ctx context.Context) {
	if ctx == nil {
		return
	}
	gate, _ := ctx.Value(parallelPreAcceptanceGateKey{}).(*parallelPreAcceptanceGate)
	if gate == nil {
		return
	}
	select {
	case gate.ready <- struct{}{}:
	default:
	}
	select {
	case <-gate.release:
	case <-ctx.Done():
	}
}
