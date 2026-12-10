package extensions

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/feature"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/toolcall"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/toolpolicy"
)

func cloneReleaseMeta(meta toolpolicy.Meta) toolpolicy.Meta {
	if meta.Approval != nil {
		copy := *meta.Approval
		meta.Approval = &copy
	}
	meta.Scope = meta.Scope.Clone()
	meta.Principal.Roles = slices.Clone(meta.Principal.Roles)
	meta.Principal.Claims = maps.Clone(meta.Principal.Claims)
	meta.Session.Labels = maps.Clone(meta.Session.Labels)
	meta.Workspace.Labels = maps.Clone(meta.Workspace.Labels)
	meta.Workspace.Markers = slices.Clone(meta.Workspace.Markers)
	return meta
}

// PublishToolValidation accepts a content-free decision at its owning runtime
// boundary. Callers must not use this for speculative allowed release.
func PublishToolValidation(ctx context.Context, id string, decision toolpolicy.Decision, evidence *toolcall.ValidationEvidence, committed bool) {
	ev := DecisionEvidenceFromContext(ctx)
	publishAcceptedDecision(ctx, ev, feature.StageIDToolEventReaction, id, time.Time{}, func(dctx policydecision.Context) {
		dctx.OutputCommitted = dctx.OutputCommitted || committed
		record := ProjectToolPolicyDecision(dctx, id, decision)
		if evidence != nil {
			record.ReasonCode = evidence.ReasonCode
			record.DecisionKey = evidence.RuleID
			record.Annotations = maps.Clone(evidence.Annotations)
			if evidence.Property != "" {
				if record.Annotations == nil {
					record.Annotations = make(map[string]string)
				}
				record.Annotations["tool_validation.property"] = evidence.Property
			}
		}
		emitDecisionRecord(ctx, ev, record)
	})
}

// RunToolReleaseStage runs optional binding release policies synchronously on
// the existing owner. Preflight invokes only validation and publishes only a
// terminating denial. Acceptance cannot outlive this call or run after a timeout
// in a detached worker. The participant contract bounds this in-memory work.
func RunToolReleaseStage(ctx context.Context, policies []toolpolicy.Policy, event aipapi.Event, meta toolpolicy.Meta, preflight, committed bool) error {
	var owner toolpolicy.Policy
	var policy toolpolicy.ReleasePolicy
	for _, p := range policies {
		release, ok := p.(toolpolicy.ReleasePolicy)
		if !ok {
			continue
		}
		if owner != nil {
			PublishToolValidation(ctx, p.ID(), toolpolicy.DecisionDeny, nil, committed)
			return aipapi.NewPolicyDeniedError(feature.StageIDToolEventReaction, p.ID(), ReasonToolPolicyDenied, CategoryDenied, "tool call validation denied", nil)
		}
		owner, policy = p, release
	}
	if owner == nil {
		return ctx.Err()
	}
	p := owner
	stage := prepareTurnStage(ctx, p, sdkhooks.FailClosed)
	result, err := safety.CallValue(safety.BoundaryExtension, "tool_release_validate", func() (toolpolicy.ReleaseResult, error) {
		if stage.readOnly {
			return toolpolicy.ReleaseResult{Decision: toolpolicy.DecisionDeny}, nil
		}
		if stage.err != nil {
			return toolpolicy.ReleaseResult{}, stage.err
		}
		if err := ctx.Err(); err != nil {
			return toolpolicy.ReleaseResult{}, err
		}
		return policy.ValidateRelease(stage.ctx, event.Clone(), cloneReleaseMeta(meta))
	})
	if err == nil && result.Decision == toolpolicy.DecisionAllow && !preflight {
		result, err = safety.CallValue(safety.BoundaryExtension, "tool_release_accept", func() (toolpolicy.ReleaseResult, error) {
			if err := ctx.Err(); err != nil {
				return toolpolicy.ReleaseResult{}, err
			}
			return policy.AcceptRelease(stage.ctx, event.Clone(), cloneReleaseMeta(meta))
		})
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil || result.Decision != toolpolicy.DecisionAllow {
		PublishToolValidation(ctx, p.ID(), toolpolicy.DecisionDeny, result.Evidence, committed)
		return aipapi.NewPolicyDeniedError(feature.StageIDToolEventReaction, p.ID(), ReasonToolPolicyDenied, CategoryDenied, "tool call validation denied", nil)
	}
	if !preflight {
		PublishToolValidation(ctx, p.ID(), toolpolicy.DecisionAllow, result.Evidence, committed)
	}
	return nil
}
