package request

import (
	"context"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/session"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/workspace"
)

type AttemptDecisionKind string

const (
	AttemptContinue         AttemptDecisionKind = "continue"
	AttemptExcludeCandidate AttemptDecisionKind = "exclude_candidate"
	// AttemptPolicyExcludeCandidate excludes a candidate by binding policy.
	AttemptPolicyExcludeCandidate AttemptDecisionKind = "policy_exclude_candidate"
)

type AttemptDecision struct {
	Kind       AttemptDecisionKind
	ReasonCode string
}

type AttemptMeta struct {
	TraceID         string
	ALegID          string
	BLegID          string
	CandidateKey    string
	BackendID       string
	BackendPrefixes []string
	Model           string
	UpstreamModel   string
	ReplaySupport   aipapi.ReasoningReplaySupport
	// AttemptPolicy is the executor-resolved per-attempt policy for
	// unrepresentable client-sent reasoning. When log_skip, attempt
	// transforms withhold unrepresentable restores (continue without
	// restore) instead of excluding the candidate, unifying restored and
	// client-sent reasoning under one per-candidate rule. Empty/reject
	// preserves existing feature-config behaviour.
	AttemptPolicy aipapi.AttemptPolicy
	Scope         scope.PrincipalScopeView
	Session       session.SessionView
	Workspace     workspace.WorkspaceView
}

// PreOpenMeta carries the candidate and the exact runtime-owned tool, if projected.
type PreOpenMeta struct {
	AttemptMeta
	ControlTool *aipapi.ToolDef
}

// PreOpenValidator is an optional read-only check on an attempt transform.
// It runs on the final projection and before provider-backed token accounting.
// A refusal prevents provider open and rolls back any provisional attempt.
type PreOpenValidator interface {
	ValidatePreOpen(context.Context, aipapi.Call, PreOpenMeta) (reasonCode string, err error)
}

// PreOpenPreparer lets a turn-scoped participant select the validation posture
// from admitted state and the current logical selector before the bounded check.
type PreOpenPreparer interface {
	PreparePreOpen(ctx context.Context, selector string) sdkhooks.StagePreparation
}

type AttemptTransform interface {
	ID() string
	Order() int
	FailureMode() sdkhooks.FailureMode
	HandleAttempt(context.Context, *aipapi.Call, AttemptMeta, Services) (AttemptDecision, error)
}
