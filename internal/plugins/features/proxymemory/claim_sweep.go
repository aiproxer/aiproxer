package proxymemory

import "errors"

type claimSweep struct {
	after *ClaimCandidate
}

func (s *claimSweep) arm() {
	if s.after == nil {
		s.after = &ClaimCandidate{}
	}
}

func (s *claimSweep) advance(next ClaimCandidate) {
	s.after = &next
}

func (s *claimSweep) advanceChanged(err error) bool {
	if step, ok := errors.AsType[*ClaimSweepAdvance](err); ok {
		s.advance(step.After)
		return true
	}
	return false
}

func (s *claimSweep) isolate(active bool, isolation *ClaimIsolation) {
	if active {
		s.advance(isolation.isolated[len(isolation.isolated)-1])
	} else {
		s.arm()
	}
}

func (w *Worker) noteAttemptPanic(sweep *claimSweep, operation panicOperation, err error) {
	if isRecoveredDependencyPanic(err) {
		w.countWorkerPanic(operation)
	}
	if isIsolatedPanic(err) {
		sweep.arm()
	}
}
