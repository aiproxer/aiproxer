package runtime

import (
	"context"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/modelcatalog"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func (e *Executor) effectiveFactsForAttempt(
	ctx context.Context,
	be execbackend.Backend,
	attempt aipapi.Call,
	c routing.AttemptCandidate,
) modelcatalog.EffectiveFacts {
	facts, _ := e.candidateCapabilityFacts(ctx, be, attempt, c)
	return facts
}

// ResolveCandidateCapabilityFacts observes only capabilities for a compiled candidate,
// returning the catalog's facts unchanged and the original pre-catalog caps separately.
// The caller must treat the returned maps as read-only.
func (e *Executor) ResolveCandidateCapabilityFacts(ctx context.Context, c routing.AttemptCandidate, call aipapi.Call) (modelcatalog.EffectiveFacts, aipapi.BackendCaps) {
	be, ok := e.Backends[c.Primary.Backend]
	if !ok {
		be.Caps = aipapi.BackendCaps{}
	}
	return e.candidateCapabilityFacts(ctx, be, call, c)
}

func (e *Executor) candidateCapabilityFacts(ctx context.Context, be execbackend.Backend, call aipapi.Call, c routing.AttemptCandidate) (modelcatalog.EffectiveFacts, aipapi.BackendCaps) {
	base := e.backendCapsForAttempt(ctx, be, call, c)
	return e.effectiveFactsWithCaps(ctx, call, c, base), base
}

func (e *Executor) effectiveFactsWithCaps(ctx context.Context, attempt aipapi.Call, c routing.AttemptCandidate, base aipapi.BackendCaps) modelcatalog.EffectiveFacts {
	if e == nil || e.CatalogResolver == nil {
		return syntheticBackendOnlyFacts(base, c)
	}
	return e.CatalogResolver.Resolve(ctx, c, attempt, base)
}

func (e *Executor) backendCapsForAttempt(
	ctx context.Context,
	be execbackend.Backend,
	attempt aipapi.Call,
	c routing.AttemptCandidate,
) aipapi.BackendCaps {
	wire := routing.BackendFacingCandidate(c)
	if e != nil && e.CapsResolver != nil {
		return e.CapsResolver.DescribeCandidate(ctx, wire, attempt)
	}
	return execbackend.EffectiveCaps(ctx, be, attempt, wire)
}

func syntheticBackendOnlyFacts(base aipapi.BackendCaps, c routing.AttemptCandidate) modelcatalog.EffectiveFacts {
	be := modelcatalog.CloneBackendCaps(base)
	input := strings.TrimSpace(c.Primary.Model)
	return modelcatalog.EffectiveFacts{
		Facts: modelcatalog.ModelFacts{
			Source:    modelcatalog.FactSourceBackendDeclaration,
			MatchKind: modelcatalog.MatchNone,
		},
		BackendCaps:   base,
		EffectiveCaps: be,
		Matched:       false,
		Match:         modelcatalog.MatchResult{Kind: modelcatalog.MatchNone, InputModel: input},
	}
}
