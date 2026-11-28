package keepwarm

import (
	"log/slog"
	"reflect"
	"runtime/debug"
)

// Static operation names and bounded event names for isolated failures. They
// are fixed strings: no session, target, tenant or provider text can become a
// log value or a metric label.
const (
	operationRenewalJob        = "keepwarm_renewal_job"
	operationRenewalCompletion = "keepwarm_renewal_completion"
	operationRenew             = "keepwarm_renew"
	operationAccounting        = "keepwarm_accounting"
	operationRelease           = "keepwarm_release"
	operationSchedulerLoop     = "keepwarm_scheduler_loop"
	operationRunDue            = "keepwarm_run_due"
	operationMetricObserver    = "keepwarm_metric_observer"

	metricRenewalJobPanic = "renewal_job_panic"
	metricRenewPanic      = "renew_panic"
	metricCompletionPanic = "completion_panic"
	metricAccountingPanic = "accounting_panic"
	metricObserverPanic   = "metric_observer_panic"
	metricSchedulerPanic  = "scheduler_panic"
	metricReleasePanic    = "release_panic"
)

// panicFailure is a recovered panic reported through the ordinary failure path.
// It carries only bounded metadata: a static operation name and the panic
// value's type. A panic payload may hold credentials or session text, so the
// value itself never reaches the error, a log record, or a metric label.
//
// The keep-warm feature tree must not import internal/core (archtest closure
// rules), so it cannot reuse internal/core/safety.Call; this is the smallest
// equivalent boundary for this feature's scheduler, renewal, accounting and
// release callbacks.
type panicFailure struct {
	operation string
	valueType string
}

func (e *panicFailure) Error() string {
	if e == nil {
		return ""
	}
	return "keepwarm: isolated panic in " + e.operation
}

func isPanicFailure(err error) bool {
	// Do not invoke any methods on a provider-owned error.
	failure, ok := err.(*panicFailure)
	return ok && failure != nil
}

func panicValueType(value any) string {
	typ := reflect.TypeOf(value)
	if typ == nil {
		return "any"
	}
	return typ.String()
}

// reportIsolatedPanic builds the bounded failure and emits the operator
// diagnostic. A diagnostic sink may itself panic; that panic is contained here
// so it can never escape the recovery boundary that is already reporting a
// failure.
func reportIsolatedPanic(operation string, value any) (failure *panicFailure) {
	failure = &panicFailure{operation: operation, valueType: panicValueType(value)}
	stack := debug.Stack()
	defer func() { _ = recover() }()
	slog.Default().Error("keepwarm isolated panic",
		"operation", failure.operation,
		"panic_value_type", failure.valueType,
		"panic_stack", string(stack),
	)
	return failure
}

// guardedCall runs fn and turns a panic into a *panicFailure, so a panicking
// provider callback or observer follows the ordinary failure path instead of
// terminating the process.
func guardedCall(operation string, fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = reportIsolatedPanic(operation, r)
		}
	}()
	return fn()
}

// contain isolates one owned scheduler/worker boundary. A recovered panic is
// reported, counted under event, and returned as a bounded failure; nil means
// fn returned normally. The counter is incremented without re-entering the
// metric observer, so a panicking observer cannot recurse through the
// recovery that reports it.
//
// fn must not return while holding m.mu: the recovery handler takes the lock to
// count the event. Every mutating path in this package releases m.mu with defer
// or before invoking user-owned callbacks, which keeps that contract.
func (m *Manager) contain(event, operation string, fn func()) (failure *panicFailure) {
	defer func() {
		if r := recover(); r != nil {
			failure = reportIsolatedPanic(operation, r)
			m.countContainedPanic(event, failure)
		}
	}()
	fn()
	return nil
}

func (m *Manager) countContainedPanic(event string, failure *panicFailure) {
	if failure == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.metrics[event]++
}
