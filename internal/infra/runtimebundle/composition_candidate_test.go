package runtimebundle_test

import (
	"context"
	"maps"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func openCompositionCandidate(ctx context.Context, backend execbackend.Backend, call aipapi.Call, candidate routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
	// These fixtures retain their legacy connector wire contract even when the
	// fake advertises a superset or negotiates no ordered-item transport.
	caps := maps.Clone(execbackend.EffectiveCaps(ctx, backend, call, candidate))
	delete(caps, aipapi.CapabilityOrderedItems)
	replay, dialect := execbackend.EffectiveReplayDialectSupport(ctx, backend, call, candidate)
	target := aipapi.LegacyProjectionTargetFromCaps(caps, replay)
	target.SupportedExtensions = append([]aipapi.ExtensionRequirement(nil), dialect.ExtensionTypes...)
	adapted, err := aipapi.AdaptCallForCandidate(aipapi.CloneCall(call), target)
	if err != nil {
		return nil, err
	}
	return backend.Open(ctx, adapted, candidate)
}
