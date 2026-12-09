package extensions

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
)

// boundedProviderResult carries the outcome of a stage runner's bounded decision
// provider call (requirements 6.1, 6.3, 6.4). IterCtx is the context runners must
// use for evidence emission (execctx views and emit dispatch); it carries no deadline
// value. Deadline is the exact time.Time used to bound the provider call on the bounded
// path (the same value passed to [RunDecisionProviderWithDeadline]); it is zero on the
// legacy synchronous (zero-timeout) path. Runners thread Deadline explicitly into
// timeout/bounded evidence projection so policydecision.Context.EvaluationDeadline
// equals the bounding deadline without carrying a business value through context.
// UsedTimeout distinguishes the bounded path from the legacy synchronous (zero-timeout)
// path; runners that mutate a clone commit it back only when UsedTimeout is true and
// neither TimedOut nor ParentCanceled is set.
type boundedProviderResult[T any] struct {
	IterCtx              context.Context
	Value                T
	Err                  error
	TimedOut             bool
	ParentCanceled       bool
	UsedTimeout          bool
	Deadline             time.Time
	ProviderStillRunning bool
	GuardRejected        bool
}

type callExecution uint8

const (
	legacyCall callExecution = iota
	isolatedBinding
	isolatedObservation
)

// runBoundedCall preserves the synchronous live-call path for legacy stages
// without an evaluation timeout.
func runBoundedCall[T any](ctx context.Context, log *slog.Logger, ev *DecisionEvidence, stage string, provider interface{ ID() string }, call *aipapi.Call, run func(context.Context, *aipapi.Call) (T, error)) (boundedProviderResult[T], error) {
	return runBoundedCallPolicy(ctx, log, ev, stage, provider.ID(), provider, call, legacyCall, run)
}

func runBoundedCallPolicy[T any](ctx context.Context, log *slog.Logger, ev *DecisionEvidence, stage, providerID string, consumer any, call *aipapi.Call, execution callExecution, run func(context.Context, *aipapi.Call) (T, error)) (boundedProviderResult[T], error) {
	state := conversationprojection.DirectiveStateFromContext(ctx)
	if state != nil {
		ctx = policydecision.WithDirectiveOwnership(ctx, state.Facts(*call))
	}
	var capture *conversationprojection.DirectiveCapture
	if execution != isolatedObservation {
		ctx, capture = conversationprojection.BeginDirectiveMutation(ctx, *call)
	}
	if capture != nil {
		defer capture.Discard()
	}
	timeout, _ := stageTimeoutFor(ev, stage, providerID)
	isolated := execution != legacyCall
	target := call
	if isolated || timeout > 0 {
		clone := aipapi.CloneCall(*call)
		target = &clone
	}
	restore, err := blobread.PrepareConsumer(target, consumer, timeout > 0, blobread.MaterializeDiag{Log: log, Stage: stage})
	if err != nil {
		return boundedProviderResult[T]{}, err
	}
	var deadline time.Time
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
	}
	result := runProviderAt(ctx, ev, stage, providerID, timeout, deadline, isolated, func(c context.Context) (T, error) {
		return run(c, target)
	})
	if execution != isolatedObservation && !result.TimedOut && !result.ParentCanceled && (!isolated || result.Err == nil) {
		restore()
		*call = *target
		if capture != nil {
			if result.Err == nil {
				capture.Commit(ctx, *call)
			} else if state != nil {
				state.Invalidate(*call)
			}
		}
	}
	return result, nil
}

func runScopedDecisionWithDeadline[T any](ctx context.Context, deadline time.Time, guard *ProviderTimeoutGuard, stage, providerID string, invoke func(context.Context) (T, error)) TimeoutResult[T] {
	type completion struct {
		value T
		err   error
		late  bool
	}
	res := RunDecisionProviderWithDeadlineGuarded(ctx, deadline, guard, stage, providerID, func(child context.Context) (completion, error) {
		due, _ := child.Deadline()
		value, err := invoke(child)
		return completion{value: value, err: err, late: !time.Now().Before(due)}, nil
	})
	out := TimeoutResult[T]{
		Err:                  res.Err,
		TimedOut:             res.TimedOut || res.Value.late,
		ParentCanceled:       res.ParentCanceled,
		ProviderStillRunning: res.ProviderStillRunning,
		GuardRejected:        res.GuardRejected,
	}
	if !out.TimedOut && !out.ParentCanceled && out.Err == nil {
		out.Value, out.Err = res.Value.value, res.Value.err
	}
	return out
}

// runBoundedProvider centralizes timeout orchestration for immutable stage runners
// (route hints, tool policy, completion gates). Zero timeout invokes run directly with
// no child context, no goroutine, and no deadline.
func runBoundedProvider[T any](ctx context.Context, ev *DecisionEvidence, stage, providerID string, call func(context.Context) (T, error)) boundedProviderResult[T] {
	return runBoundedProviderPolicy(ctx, ev, stage, providerID, false, call)
}

func runBoundedProviderPolicy[T any](ctx context.Context, ev *DecisionEvidence, stage, providerID string, strict bool, call func(context.Context) (T, error)) boundedProviderResult[T] {
	timeout, deadline := stageTimeoutFor(ev, stage, providerID)
	return runProviderAt(ctx, ev, stage, providerID, timeout, deadline, strict, call)
}

func runProviderAt[T any](ctx context.Context, ev *DecisionEvidence, stage, providerID string, timeout time.Duration, deadline time.Time, strict bool, call func(context.Context) (T, error)) boundedProviderResult[T] {
	if timeout <= 0 {
		if strict && ctx.Err() != nil {
			return boundedProviderResult[T]{IterCtx: ctx, Err: ctx.Err(), ParentCanceled: true}
		}
		v, err := call(ctx)
		if strict && ctx.Err() != nil {
			return boundedProviderResult[T]{IterCtx: ctx, Err: ctx.Err(), ParentCanceled: true}
		}
		return boundedProviderResult[T]{IterCtx: ctx, Value: v, Err: err}
	}
	guard := providerTimeoutGuard(ev)
	run := RunDecisionProviderWithDeadlineGuarded[T]
	if strict {
		run = runScopedDecisionWithDeadline[T]
	}
	res := run(ctx, deadline, guard, stage, providerID, call)
	return boundedProviderResult[T]{
		IterCtx:              ctx,
		Value:                res.Value,
		Err:                  res.Err,
		TimedOut:             res.TimedOut,
		ParentCanceled:       res.ParentCanceled,
		UsedTimeout:          true,
		Deadline:             deadline,
		ProviderStillRunning: res.ProviderStillRunning,
		GuardRejected:        res.GuardRejected,
	}
}

func providerTimeoutGuard(ev *DecisionEvidence) *ProviderTimeoutGuard {
	if ev == nil || ev.TimeoutGuard == nil {
		return nil
	}
	return ev.TimeoutGuard
}

// stageFailureConfig carries the per-stage naming and evidence hooks used by the
// shared timeout/failure handlers (requirements 6.1, 6.3, 6.5). Per-stage log
// messages, metric labels, and provider-attr keys are passed here so the shared
// helpers do not hardcode them.
//
//   - Stage is the feature stage id used to build fail-closed policy errors.
//   - MetricsStage is the metric label passed to obs.IncFailOpenSkip on fail-open;
//     empty skips the metric (e.g. advisory stages without fail-open counters).
//   - TimeoutMsg is the fail-open timeout warn log message; empty skips logging
//     (e.g. the completion gate, which logs nothing on timeout).
//   - FailureMsg is the fail-open non-panic provider-error warn log message; empty
//     skips the non-panic warn (panics are still routed through
//     [logFailOpenExtensionPanic] when log is non-nil).
//   - PanicStage is the extension_stage attr passed to [logFailOpenExtensionPanic].
//   - ProviderAttr is the slog attr key carrying the provider id in warn logs
//     (e.g. "handler", "transform", "filter", "policy", "provider").
//   - EmitTimeout / EmitFailure project timeout / failure evidence through the seam.
//     deadline is the exact evaluation deadline used to bound the provider call (zero
//     on the direct path) so projected records carry the same EvaluationDeadline that
//     bounded the provider (requirement 6.3).
type stageFailureConfig struct {
	Stage        string
	MetricsStage string
	TimeoutMsg   string
	FailureMsg   string
	PanicStage   string
	ProviderAttr string
	EmitTimeout  func(ctx context.Context, ev *DecisionEvidence, providerID string, deadline time.Time, mode sdkhooks.FailureMode)
	EmitFailure  func(ctx context.Context, ev *DecisionEvidence, providerID string, err error, deadline time.Time, mode sdkhooks.FailureMode)
}

// handleProviderTimeout performs the shared evaluation-timeout outcome handling
// (requirements 6.1, 6.3): it emits timeout evidence, applies fail-open
// logging/metrics/continue, and returns a fail-closed [PolicyErrorFromTimeout]. It
// never converts parent cancellation to a policy timeout; callers must check
// ParentCanceled on the bounded result before calling this helper.
//
// deadline is the exact evaluation deadline used to bound the provider call (the
// bounded result's Deadline); it is projected onto the emitted timeout record so the
// record's EvaluationDeadline equals the bounding deadline.
//
// Returns cont=true when the chain should continue (fail-open skip); err is non-nil
// when the caller should return (fail-closed). cont and err are mutually exclusive.
func handleProviderTimeout(ctx context.Context, log *slog.Logger, obs StageMetrics, ev *DecisionEvidence, cfg stageFailureConfig, iterCtx context.Context, providerID string, deadline time.Time, mode sdkhooks.FailureMode) (cont bool, err error) { //nolint:revive // context-as-argument: iterCtx is the evidence-emission iteration context, threaded at the seam.
	if cfg.EmitTimeout != nil {
		cfg.EmitTimeout(iterCtx, ev, providerID, deadline, mode)
	}
	if mode == sdkhooks.FailOpen {
		if cfg.TimeoutMsg != "" && log != nil {
			log.WarnContext(ctx, cfg.TimeoutMsg, cfg.ProviderAttr, providerID)
		}
		if cfg.MetricsStage != "" && obs != nil {
			obs.IncFailOpenSkip(cfg.MetricsStage)
		}
		return true, nil
	}
	return false, PolicyErrorFromTimeout(cfg.Stage, providerID, failureBehaviorFromMode(mode))
}

// handleProviderFailure performs the shared provider-failure outcome handling
// (requirements 6.1, 6.2, 6.4, 6.5): it emits failure evidence, applies fail-open
// panic-vs-warn logging/metrics/continue, preserves parent cancellation, and returns
// a fail-closed [PolicyErrorFromProviderFailure].
//
// deadline is the exact evaluation deadline used to bound the provider call (the
// bounded result's Deadline); it is projected onto the emitted failure record so a
// bounded-path failure records the same EvaluationDeadline that bounded the provider.
// It is zero on the direct path.
//
// Parent cancellation is preserved: when [IsContextCancellation] reports the parent
// context was canceled/expired, the original err is returned unchanged so the
// runtime keeps cancellation as cancellation rather than converting it to a policy
// failure (requirement 6.4).
//
// Returns cont=true when the chain should continue (fail-open skip); err is non-nil
// when the caller should return (fail-closed or parent cancellation). cont and err
// are mutually exclusive.
//
// The completion-gate panic special case is intentionally NOT routed through this
// helper: completion panics return through the stream boundary as fail-closed policy
// provider failures, which the completion runner keeps inline.
func handleProviderFailure(ctx context.Context, log *slog.Logger, obs StageMetrics, ev *DecisionEvidence, cfg stageFailureConfig, iterCtx context.Context, providerID string, deadline time.Time, mode sdkhooks.FailureMode, err error) (cont bool, retErr error) { //nolint:revive // context-as-argument: iterCtx is the evidence-emission iteration context, threaded at the seam.
	// Preserve parent cancellation before evidence emission and fail-open: a
	// cancellation-derived error must short-circuit the chain as cancellation
	// (requirement 6.4), not be swallowed as a fail-open continue or recorded as
	// a provider-failure record.
	if IsContextCancellation(ctx, err) {
		return false, err
	}
	return handleActiveProviderFailure(ctx, log, obs, ev, cfg, iterCtx, providerID, deadline, mode, err)
}

func handleActiveProviderFailure(ctx context.Context, log *slog.Logger, obs StageMetrics, ev *DecisionEvidence, cfg stageFailureConfig, iterCtx context.Context, providerID string, deadline time.Time, mode sdkhooks.FailureMode, err error) (cont bool, retErr error) { //nolint:revive // context-as-argument: iterCtx is the evidence-emission iteration context, threaded at the seam.
	if cfg.EmitFailure != nil {
		cfg.EmitFailure(iterCtx, ev, providerID, err, deadline, mode)
	}
	if mode == sdkhooks.FailOpen {
		if log != nil {
			if _, ok := errors.AsType[*safety.PanicError](err); ok {
				logFailOpenExtensionPanic(ctx, log, cfg.PanicStage, providerID, err)
			} else if cfg.FailureMsg != "" {
				log.WarnContext(ctx, cfg.FailureMsg, cfg.ProviderAttr, providerID, "error", err)
			}
		}
		if cfg.MetricsStage != "" && obs != nil {
			obs.IncFailOpenSkip(cfg.MetricsStage)
		}
		return true, nil
	}
	return false, PolicyErrorFromProviderFailure(cfg.Stage, providerID, failureBehaviorFromMode(mode), err)
}
