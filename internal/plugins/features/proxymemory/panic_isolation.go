package proxymemory

import (
	"errors"
	"log/slog"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/auxiliary"
)

// Panic isolation of the feature's owned work (crash safety CS10): one capture
// writer job and its writer loop, one worker tick and its loop, one claimed
// session or bank, and the claim-release writes that follow them.
//
// The feature tree must not import internal/core (doc.go), so this file keeps
// the boundary locally instead of reusing safety.Call from the core. The rules
// are the repository's ones: the recovered panic value is never formatted,
// wrapped or logged, because a store, an auxiliary client or an
// operator-installed log handler can carry content or a hostile payload. A
// panic is classified by one static operation name only.
//
// Isolation never turns a panic into a success. A captured turn whose write
// panicked is counted as a failed capture; a first-turn decision whose durable
// write panicked moves to the cache's terminal failed state, because its
// durable outcome is unknown and must never be read as committed; a claimed
// item whose attempt panicked is released through that item's existing failure
// path, or left to its lease expiry when that release write panics too. Both
// loops keep running, so one broken dependency never stops unrelated work, and
// every recovery is counted on a closed, bounded event, so the degradation is
// never hidden from operators.

// panicOperation is the static name of one isolated feature boundary. The set
// is closed and compile-time constant, so no request, owner, A-leg or memory
// content can become a log value.
type panicOperation string

const (
	panicOpCaptureWrite             panicOperation = "capture_write"
	panicOpCaptureFirstTurn         panicOperation = "capture_first_turn"
	panicOpCaptureWriterLoop        panicOperation = "capture_writer_loop"
	panicOpWorkerLoop               panicOperation = "worker_loop"
	panicOpWorkerTick               panicOperation = "worker_tick"
	panicOpWorkerPurge              panicOperation = "worker_purge"
	panicOpWorkerPhase1             panicOperation = "worker_phase1"
	panicOpWorkerPhase2             panicOperation = "worker_phase2"
	panicOpWorkerClaimSessions      panicOperation = "worker_claim_sessions"
	panicOpWorkerClaimBanks         panicOperation = "worker_claim_banks"
	panicOpWorkerExtraction         panicOperation = "worker_extraction"
	panicOpWorkerExtractionRelease  panicOperation = "worker_extraction_release"
	panicOpWorkerConsolidation      panicOperation = "worker_consolidation"
	panicOpWorkerConsolidationReset panicOperation = "worker_consolidation_reset"
	panicOpWorkerFailureEvidence    panicOperation = "worker_failure_evidence"
	panicOpWorkerAuxForget          panicOperation = "worker_aux_forget"
	panicOpFeatureDiagnostic        panicOperation = "feature_diagnostic"
)

// isolatedPanic is one recovered feature panic. The operation is static at its
// call site, so Error is bounded and safe to log; the panic value and its stack
// are deliberately absent.
type isolatedPanic struct {
	operation panicOperation
}

var _ error = (*isolatedPanic)(nil)

// Error returns the bounded classification only, never the panic value.
func (p *isolatedPanic) Error() string {
	if p == nil {
		return ""
	}
	return ID + ": isolated panic: operation=" + string(p.operation)
}

func isIsolatedPanic(err error) bool {
	_, local := errors.AsType[*isolatedPanic](err)
	return local || isRecoveredDependencyPanic(err)
}

func isRecoveredDependencyPanic(err error) bool {
	_, recovered := errors.AsType[interface {
		error
		RecoveredPanic()
	}](err)
	return recovered
}

// isolate runs fn and turns a panic into one classified [isolatedPanic]; fn's
// own error passes through unchanged. The recovered value is only compared to
// nil: it can embed store or model content.
func isolate(operation panicOperation, fn func() error) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = &isolatedPanic{operation: operation}
		}
	}()
	return fn()
}

// isolateValue runs fn like [isolate] and returns the typed zero value when the
// call panicked, so a caller can never read a panic as a result.
func isolateValue[T any](operation panicOperation, fn func() (T, error)) (value T, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			var zero T
			value = zero
			err = &isolatedPanic{operation: operation}
		}
	}()
	return fn()
}

// warnSafe emits one degradation record under its own boundary. The log handler
// is operator-installed and may panic; a diagnostic must never take down the
// work that reports it. A panic raised while reporting is deliberately not
// counted again, because counting would go through the same handler.
func warnSafe(log *slog.Logger, msg string, args ...any) {
	_ = isolate(panicOpFeatureDiagnostic, func() error {
		log.Warn(msg, args...)
		return nil
	})
}

// debugSafe emits one informational record like [warnSafe].
func debugSafe(log *slog.Logger, msg string, args ...any) {
	_ = isolate(panicOpFeatureDiagnostic, func() error {
		log.Debug(msg, args...)
		return nil
	})
}

// isolated runs fn under its boundary and counts a recovered panic as
// worker_panic, so the caller's existing error path stays the single owner of
// the item's or step's outcome.
func (w *Worker) isolated(operation panicOperation, fn func() error) error {
	err := isolate(operation, fn)
	if isIsolatedPanic(err) {
		w.countWorkerPanic(operation)
	}
	return err
}

// isolateWorkerValue is [isolateValue] with the worker's panic reporting: the
// caller receives the typed zero value and the classified error, so its existing
// failure path stays the single owner of the item's or step's outcome. Go has no
// type parameters on methods, so this stays a package-level function.
func isolateWorkerValue[T any](w *Worker, operation panicOperation, fn func() (T, error)) (T, error) {
	value, err := isolateValue(operation, fn)
	if isIsolatedPanic(err) {
		w.countWorkerPanic(operation)
	}
	return value, err
}

// isolateStep runs one tick step under its own boundary, so a panic discovered
// there ends only that step: the remaining steps of the same tick still run.
func (w *Worker) isolateStep(operation panicOperation, step func()) {
	_ = w.isolated(operation, func() error {
		step()
		return nil
	})
}

// countWorkerPanic records one recovered worker panic: the bounded worker_panic
// event and one content-free line naming the static operation. It stays the one
// event that reports a recovered panic; an attempt a panic made fail is counted
// on the phase's own failure event by its ordinary path, so the two series never
// report the same recovery twice.
func (w *Worker) countWorkerPanic(operation panicOperation) {
	w.metrics.Inc(EventWorkerPanic)
	w.warn("proxy-memory worker isolated a panic",
		"event", EventWorkerPanic, "error_kind", "panic", "operation", string(operation))
}

// warn emits one worker degradation record without letting the handler's own
// panic escape.
func (w *Worker) warn(msg string, args ...any) { warnSafe(w.log, msg, args...) }

// debug emits one worker informational record without letting the handler's own
// panic escape.
func (w *Worker) debug(msg string, args ...any) { debugSafe(w.log, msg, args...) }

// forgetCollection releases one submitted auxiliary job under its own boundary:
// a panicking Forget must not fail an otherwise complete attempt, and the loss
// of the job's retention stays the scheduler's own concern.
func (w *Worker) forgetCollection(id auxiliary.JobID) {
	_ = w.isolated(panicOpWorkerAuxForget, func() error {
		w.aux.Forget(id)
		return nil
	})
}

// countCapturePanic reports one recovered panic of the writer's own plumbing on
// the existing failed-capture event, so a writer that died is counted and
// logged instead of disappearing behind a stalled queue.
func (c *Capture) countCapturePanic(operation panicOperation) {
	c.metrics.Inc(EventCaptureError)
	c.warn("proxy-memory capture isolated a panic",
		"event", EventCaptureError, "error_kind", "panic", "operation", string(operation))
}

// warn emits one capture degradation record without letting the handler's own
// panic escape.
func (c *Capture) warn(msg string, args ...any) { warnSafe(c.log, msg, args...) }

// debug emits one capture informational record without letting the handler's own
// panic escape.
func (c *Capture) debug(msg string, args ...any) { debugSafe(c.log, msg, args...) }
