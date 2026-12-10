package extensions

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/execview"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/request"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/session"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/workspace"
)

type turnStage struct {
	ctx         context.Context
	participant policydecision.TurnScopedStage
	mode        hooks.FailureMode
	readOnly    bool
	err         error
}

func isolateTurnStageMetadata(annotations *map[string]string, principal *execview.PrincipalView, session *session.SessionView, workspace *workspace.WorkspaceView) {
	*annotations = maps.Clone(*annotations)
	principal.Roles = slices.Clone(principal.Roles)
	principal.Claims = maps.Clone(principal.Claims)
	session.Labels = maps.Clone(session.Labels)
	workspace.Markers = slices.Clone(workspace.Markers)
	workspace.Labels = maps.Clone(workspace.Labels)
}

func isolateAttemptMeta(meta request.AttemptMeta) request.AttemptMeta {
	meta.Scope = meta.Scope.Clone()
	meta.Session.Labels = maps.Clone(meta.Session.Labels)
	meta.Workspace.Markers = slices.Clone(meta.Workspace.Markers)
	meta.Workspace.Labels = maps.Clone(meta.Workspace.Labels)
	meta.ReplaySupport.Dialects = slices.Clone(meta.ReplaySupport.Dialects)
	meta.BackendPrefixes = slices.Clone(meta.BackendPrefixes)
	return meta
}

func prepareTurnStage(ctx context.Context, provider any, mode hooks.FailureMode) turnStage {
	scoped, _ := provider.(policydecision.TurnScopedStage)
	return prepareScopedTurnStage(ctx, scoped, mode, nil)
}

func prepareScopedTurnStage(ctx context.Context, scoped policydecision.TurnScopedStage, mode hooks.FailureMode, prepare func(context.Context) hooks.StagePreparation) turnStage {
	result := turnStage{ctx: ctx, participant: scoped, mode: mode}
	if scoped != nil {
		if prepare == nil {
			prepare = scoped.PrepareStage
		}
		result.err = safety.Call(safety.BoundaryExtension, "prepare_turn_stage", func() error {
			prep := prepare(ctx)
			if prep.FailureMode != hooks.FailureModeUnspecified {
				result.mode = prep.FailureMode
			}
			result.readOnly = prep.ReadOnly
			result.ctx = policydecision.WithStageState(ctx, prep.State)
			return nil
		})
	}
	if result.mode == hooks.FailureModeUnspecified {
		result.mode = hooks.FailOpen
	}
	return result
}

func reportUnavailable(ctx context.Context, ev *DecisionEvidence, scoped policydecision.TurnScopedStage, stage, id string, deadline time.Time, mode hooks.FailureMode) error {
	if scoped == nil {
		return nil
	}
	if ev == nil {
		ev = &DecisionEvidence{}
	}
	var reported error
	_ = safety.Call(safety.BoundaryExtension, "turn_stage_unavailable", func() error {
		record, err := scoped.StageUnavailable(ctx, decisionContextForDeadline(ctx, ev, stage, id, false, deadline), mode)
		reported = err
		if record != nil {
			emitDecisionRecord(ctx, ev, *record)
		}
		return nil
	})
	return reported
}

func (s turnStage) discardBindingResult(ev *DecisionEvidence, stage, id string, deadline time.Time, binding bool) bool {
	if !s.readOnly || !binding {
		return false
	}
	_ = reportUnavailable(s.ctx, ev, s.participant, stage, id, deadline, s.mode)
	return true
}

func publishAcceptedDecision(ctx context.Context, ev *DecisionEvidence, stage, id string, deadline time.Time, report func(policydecision.Context)) {
	if ev == nil {
		ev = &DecisionEvidence{}
	}
	_ = safety.Call(safety.BoundaryExtension, "turn_stage_accepted", func() error {
		report(decisionContextForDeadline(ctx, ev, stage, id, false, deadline))
		return nil
	})
}

func reportAccepted(ctx context.Context, ev *DecisionEvidence, stage, id string, deadline time.Time, provider any, result policydecision.AcceptedDecision) {
	reporter, ok := provider.(policydecision.DecisionReporter)
	if !ok {
		return
	}
	publishAcceptedDecision(ctx, ev, stage, id, deadline, func(d policydecision.Context) {
		if record := reporter.ReportDecision(ctx, d, result); record != nil {
			emitDecisionRecord(ctx, ev, *record)
		}
	})
}

func runTurnStageCall[T any](stage turnStage, log *slog.Logger, ev *DecisionEvidence, name, id string, consumer any, call *aipapi.Call, run func(context.Context, *aipapi.Call) (T, error)) (boundedProviderResult[T], error) {
	if stage.err != nil {
		return boundedProviderResult[T]{IterCtx: stage.ctx, Err: stage.err}, nil
	}
	execution := legacyCall
	if stage.readOnly {
		execution = isolatedObservation
	} else if stage.participant != nil {
		execution = isolatedBinding
	}
	return runBoundedCallPolicy(stage.ctx, log, ev, name, id, consumer, call, execution, run)
}

func finishTurnStage[T any](ctx context.Context, log *slog.Logger, obs StageMetrics, ev *DecisionEvidence, cfg stageFailureConfig, id string, stage turnStage, r boundedProviderResult[T]) (failed bool, err error) {
	if r.ParentCanceled {
		return true, r.Err
	}
	if stage.participant != nil {
		if canceled := ctx.Err(); canceled != nil {
			return true, canceled
		}
	}
	if !r.TimedOut && r.Err == nil {
		return false, nil
	}
	if stage.participant != nil {
		cfg.EmitTimeout, cfg.EmitFailure = nil, nil
	}
	var cont bool
	if r.TimedOut {
		cont, err = handleProviderTimeout(ctx, log, obs, ev, cfg, r.IterCtx, id, r.Deadline, stage.mode)
	} else if stage.participant != nil {
		cont, err = handleActiveProviderFailure(ctx, log, obs, ev, cfg, r.IterCtx, id, r.Deadline, stage.mode, r.Err)
	} else {
		cont, err = handleProviderFailure(ctx, log, obs, ev, cfg, r.IterCtx, id, r.Deadline, stage.mode, r.Err)
	}
	if replacement := reportUnavailable(r.IterCtx, ev, stage.participant, cfg.Stage, id, r.Deadline, stage.mode); replacement != nil && !cont {
		err = replacement
	}
	return true, err
}
