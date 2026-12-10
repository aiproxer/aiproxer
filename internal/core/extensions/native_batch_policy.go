package extensions

import (
	"context"
	"errors"
	"sync"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

type (
	nativeBatchPolicyKey struct{}
	nativeBatchProof     func(policydecision.TurnFacts) (bool, func(context.Context))
)

type nativeBatchPolicy struct {
	mu           sync.Mutex
	generation   any
	emitter      *EvidenceEmitter
	proofs       []nativeBatchProof
	observations []func(context.Context)
	sent         bool
	denied       bool
}

// WithNativeBatchPlanning scopes immutable participant proofs to one new Batch submission.
func WithNativeBatchPlanning(ctx context.Context) context.Context {
	return context.WithValue(ctx, nativeBatchPolicyKey{}, &nativeBatchPolicy{})
}

func nativeBatchPlanning(ctx context.Context) *nativeBatchPolicy {
	p, _ := ctx.Value(nativeBatchPolicyKey{}).(*nativeBatchPolicy)
	return p
}

var errNativePolicyProof = errors.New("extensions: native submission policy proof unavailable")

// PermitsNativeRequest keeps the existing native vetoes unless each relevant
// participant proves inapplicability for this Batch item. generation is
// the comparable identity of the already-admitted request plane.
func (snap *RequestRuntimeSnapshot) PermitsNativeRequest(ctx context.Context, generation any, selector string, authorizedRoute bool) (allowed bool) {
	planning := nativeBatchPlanning(ctx)
	if planning == nil {
		return len(snap.PreRequestHandlers()) == 0 && len(snap.AttemptTransforms()) == 0 && len(snap.nativeBatchOutputParticipants()) == 0
	}
	planning.mu.Lock()
	defer func() {
		if !allowed {
			planning.denied = true
		}
		planning.mu.Unlock()
	}()
	if planning.denied || planning.sent {
		return false
	}
	if planning.generation != nil && planning.generation != generation {
		return false
	}
	if planning.generation == nil {
		seen := make(map[*policydecision.BindingKey]bool)
		var proofs []nativeBatchProof
		add := func(raw any) bool {
			p, ok := raw.(policydecision.NativeBatchParticipant)
			if !ok {
				return false
			}
			return safety.Call(safety.BoundaryExtension, "native_batch_policy_snapshot", func() error {
				key := p.NativeBatchKey()
				if key == nil {
					return errNativePolicyProof
				}
				if !seen[key] {
					proof := p.BeginNativeBatch()
					if proof == nil {
						return errNativePolicyProof
					}
					seen[key] = true
					proofs = append(proofs, proof)
				}
				return nil
			}) == nil
		}
		for _, p := range snap.ToolCatalogFilters() {
			// Catalog occupancy alone did not veto Batch. Honor explicit proofs
			// without requiring them of legacy catalog-only contributors.
			if _, optedIn := p.(policydecision.NativeBatchParticipant); optedIn && !add(p) {
				return false
			}
		}
		for _, p := range snap.PreRequestHandlers() {
			if !add(p) {
				return false
			}
		}
		for _, p := range snap.AttemptTransforms() {
			if !add(p) {
				return false
			}
		}
		for _, p := range snap.nativeBatchOutputParticipants() {
			if !add(p) {
				return false
			}
		}
		planning.generation = generation
		planning.emitter = NewEvidenceEmitter(snap.PolicyObserver(), nil, false)
		planning.proofs = proofs
		planning.observations = make([]func(context.Context), len(proofs))
	}
	if len(planning.proofs) == 0 {
		return true
	}
	s, ok := scope.ScopeFromContext(ctx)
	if !ok {
		return false
	}
	s.Origin = scope.OriginClient
	f := policydecision.TurnFacts{Scope: s, SessionKnown: true}
	if authorizedRoute {
		f.LogicalRoute = selector
		f.RouteProvenance = policydecision.RouteAuthorizedALegOverride
	}
	for i, proof := range planning.proofs {
		if err := safety.Call(safety.BoundaryExtension, "native_batch_policy_proof", func() error {
			facts := f
			facts.Scope = f.Scope.Clone()
			allow, observe := proof(facts)
			if !allow {
				return errNativePolicyProof
			}
			if planning.observations[i] == nil {
				planning.observations[i] = observe
			}
			return nil
		}); err != nil {
			return false
		}
	}
	return true
}

// Legacy optional output transforms remain subject to the existing native
// degradation policy. Binding output participants opt into the same proof as
// catalog participants, independently of request-plane occupancy.
func (snap *RequestRuntimeSnapshot) nativeBatchOutputParticipants() []policydecision.NativeBatchParticipant {
	var out []policydecision.NativeBatchParticipant
	for _, p := range snap.ToolCallPolicies() {
		if proof, ok := p.(policydecision.NativeBatchParticipant); ok {
			out = append(out, proof)
		}
	}
	for _, p := range snap.ToolCallFinalizers() {
		if proof, ok := p.(policydecision.NativeBatchParticipant); ok {
			out = append(out, proof)
		}
	}
	return out
}

// NativeBatchPlanMatches requires exact generation continuity for submitted Batch work.
func NativeBatchPlanMatches(ctx context.Context, generation any) bool {
	p := nativeBatchPlanning(ctx)
	if p == nil {
		return true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.denied && !p.sent && p.generation != nil && p.generation == generation
}

// FinishNativeBatchPlanning publishes an accepted observation once, outside
// the host's publication gate, and leaves the admission result unchanged.
func FinishNativeBatchPlanning(ctx context.Context, err error) error {
	p := nativeBatchPlanning(ctx)
	if p == nil || err != nil {
		return err
	}
	p.mu.Lock()
	if p.sent {
		p.mu.Unlock()
		return nil
	}
	p.sent = true
	observations := p.observations
	emitter := p.emitter
	p.observations = nil
	p.emitter = nil
	p.mu.Unlock()
	ctx = WithDecisionEvidence(ctx, &DecisionEvidence{Emitter: emitter})
	for _, notice := range observations {
		if notice != nil {
			_ = safety.Call(safety.BoundaryExtension, "native_batch_policy_observation", func() error { notice(ctx); return nil })
		}
	}
	return nil
}
