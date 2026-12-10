package extensions

import (
	"context"
	"errors"
	"log/slog"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/feature"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/request"
)

func RunPreOpenValidator(ctx context.Context, log *slog.Logger, obs StageMetrics, tr request.AttemptTransform, check request.PreOpenValidator, call aipapi.Call, meta request.PreOpenMeta) error {
	return runPreOpenValidator(ctx, log, obs, tr, check, call, meta, false)
}

// RunPreAccountingValidator checks binding policy before a backend-backed count.
// Observe evidence belongs to the final validator, not provisional counts.
func RunPreAccountingValidator(ctx context.Context, log *slog.Logger, obs StageMetrics, tr request.AttemptTransform, check request.PreOpenValidator, call aipapi.Call, meta request.PreOpenMeta) error {
	return runPreOpenValidator(ctx, log, obs, tr, check, call, meta, true)
}

func runPreOpenValidator(ctx context.Context, log *slog.Logger, obs StageMetrics, tr request.AttemptTransform, check request.PreOpenValidator, call aipapi.Call, meta request.PreOpenMeta, beforeAccounting bool) error {
	const stageID = feature.StageIDAttemptLifecycle
	ctx = context.WithValue(ctx, decisionBLegKey{}, meta.BLegID)
	scoped, _ := tr.(policydecision.TurnScopedStage)
	var prepare func(context.Context) hooks.StagePreparation
	if p, ok := tr.(request.PreOpenPreparer); ok {
		prepare = func(ctx context.Context) hooks.StagePreparation { return p.PreparePreOpen(ctx, call.Route.Selector) }
	}
	stage := prepareScopedTurnStage(ctx, scoped, tr.FailureMode(), prepare)
	if beforeAccounting && stage.err == nil && stage.readOnly {
		return nil
	}
	ev := DecisionEvidenceFromContext(ctx)
	if scoped == nil {
		call = aipapi.CloneCall(call)
	}
	meta.AttemptMeta = isolateAttemptMeta(meta.AttemptMeta)
	if meta.ControlTool != nil {
		tool := aipapi.CloneCall(aipapi.Call{Tools: []aipapi.ToolDef{*meta.ControlTool}}).Tools[0]
		meta.ControlTool = &tool
	}
	type result struct {
		reason string
		denial error
	}
	r, err := runTurnStageCall(stage, log, ev, stageID, tr.ID(), check, &call, func(ctx context.Context, c *aipapi.Call) (result, error) {
		return safety.CallValue(safety.BoundaryExtension, "validate_pre_open", func() (result, error) {
			reason, err := check.ValidatePreOpen(ctx, *c, meta)
			if errors.Is(err, aipapi.ErrPolicyDenied) {
				return result{reason, err}, nil
			}
			return result{reason: reason}, err
		})
	})
	if err != nil {
		return err
	}
	if failed, err := finishTurnStage(ctx, log, obs, ev, preOpenFailureCfg, tr.ID(), stage, r); failed {
		return err
	}
	if stage.discardBindingResult(ev, stageID, tr.ID(), r.Deadline, r.Value.denial != nil) {
		return nil
	}
	if !beforeAccounting || r.Value.denial != nil {
		outcome := policydecision.OutcomeAllow
		if r.Value.denial != nil {
			outcome = policydecision.OutcomeError
		}
		reportAccepted(r.IterCtx, ev, stageID, tr.ID(), r.Deadline, tr, policydecision.AcceptedDecision{Outcome: outcome, Effect: policydecision.EffectNone, ReasonCode: r.Value.reason})
	}
	return r.Value.denial
}

var preOpenFailureCfg = stageFailureConfig{
	Stage:        feature.StageIDAttemptLifecycle,
	MetricsStage: feature.StageIDAttemptLifecycle,
	TimeoutMsg:   "pre-open validator timed out",
	FailureMsg:   "pre-open validator failed",
	PanicStage:   "validate_pre_open",
	ProviderAttr: "validator",
}
