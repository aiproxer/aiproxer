package policydecision

import (
	"context"
	"sync"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

// RouteProvenance records why a logical route may select policy. A zero value
// is not authority, even when the canonical call names a permitted route.
type RouteProvenance uint8

const (
	RouteUnverified RouteProvenance = iota
	RouteAuthorizedALegOverride
)

// TurnFacts are frozen by the canonical turn owner before policy execution.
// SessionKnown distinguishes a verified absence (empty ID) from missing authority.
type TurnFacts struct {
	Scope            scope.PrincipalScopeView
	LogicalRoute     string
	RouteProvenance  RouteProvenance
	SessionKnown     bool
	SessionID        string
	SessionTenant    string
	SessionIssuer    string
	SessionPrincipal string
	SessionWorkspace string
}

// Turn holds the shared policy state of one canonical turn. It is not serialized.
type Turn struct {
	facts    TurnFacts
	mu       sync.Mutex
	bindings map[*BindingKey]func() any
}

// BindingKey is a generation participant's private identity in the turn store.
// A participant owns a distinct pointer, reused across that generation's stages.
type BindingKey struct{ _ byte }

type turnKey struct{}

// NewTurn is for trusted turn owners, not for input reconstruction from a call.
func NewTurn(facts TurnFacts) *Turn {
	facts.Scope = facts.Scope.Clone()
	return &Turn{facts: facts}
}

func WithTurn(ctx context.Context, turn *Turn) context.Context {
	if ctx == nil {
		ctx = context.TODO()
	}
	return context.WithValue(ctx, turnKey{}, turn)
}

func TurnFromContext(ctx context.Context) *Turn {
	if ctx == nil {
		return nil
	}
	t, _ := ctx.Value(turnKey{}).(*Turn)
	return t
}

func (t *Turn) Facts() TurnFacts {
	facts := t.facts
	facts.Scope = facts.Scope.Clone()
	return facts
}

// Bind computes an immutable decision once under a private, comparable feature key.
func (t *Turn) Bind(key *BindingKey, decide func() any) any {
	t.mu.Lock()
	bind := t.bindings[key]
	if bind == nil {
		bind = sync.OnceValue(decide)
		if t.bindings == nil {
			t.bindings = make(map[*BindingKey]func() any)
		}
		t.bindings[key] = bind
	}
	t.mu.Unlock()
	return bind()
}

// Binding reads the exact decision installed by Bind, if present.
func (t *Turn) Binding(key *BindingKey) (any, bool) {
	t.mu.Lock()
	bind := t.bindings[key]
	t.mu.Unlock()
	if bind != nil {
		return bind(), true
	}
	return nil, false
}

// TurnScopedStage is an optional capability on a request policy participant.
// PrepareStage must be synchronous and bounded. The runner alone
// calls StageUnavailable, after discarding a failed or late result. These
// methods never receive a mutable canonical call.
type TurnScopedStage interface {
	PrepareStage(context.Context) hooks.StagePreparation
	StageUnavailable(context.Context, Context, hooks.FailureMode) (*Record, error)
}

// AcceptedDecision describes the outcome accepted by the stage runner.
// HadTools is populated only for catalog evaluation.
type AcceptedDecision struct {
	Outcome    Outcome
	Effect     Effect
	ReasonCode string
	HadTools   bool
}

// DecisionReporter projects accepted outcomes. The runner owns publication.
type DecisionReporter interface {
	ReportDecision(context.Context, Context, AcceptedDecision) *Record
}

// StreamDecisionObserver is an optional final-stream observer capability. The
// runner invokes the returned report only after accepting a successful result.
// Unavailable is called instead when the evaluation fails or times out.
type StreamDecisionObserver interface {
	ObserveDecision(context.Context, aipapi.Event) (func(context.Context, Context), error)
	ObservationUnavailable(context.Context, Context)
}

// NativeBatchParticipant can prove policy inapplicability on native Batch.
// BeginNativeBatch snapshots one generation participant for the submission;
// the returned function assesses each item and may return an observation to
// publish once after the submission acquires its durable admission intent.
type NativeBatchParticipant interface {
	NativeBatchKey() *BindingKey
	BeginNativeBatch() func(TurnFacts) (allowed bool, observation func(context.Context))
}

type stageStateKey struct{}

// WithStageState installs the per-invocation preparation result for the runner.
func WithStageState(ctx context.Context, state any) context.Context {
	return context.WithValue(ctx, stageStateKey{}, state)
}

// StageState returns the result from this participant's synchronous preparation.
func StageState(ctx context.Context) any { return ctx.Value(stageStateKey{}) }
