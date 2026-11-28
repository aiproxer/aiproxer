package compatmode

import (
	"context"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// ApplyCapabilityCeiling keeps model-aware family resolution from elevating a
// validated profile above its declared effective capability surface.
func ApplyCapabilityCeiling(be execbackend.Backend, ceiling aipapi.BackendCaps) execbackend.Backend {
	be.Caps = ceiling
	limit := func(resolved aipapi.BackendCaps) aipapi.BackendCaps {
		out := aipapi.NewBackendCaps()
		for capability := range resolved {
			if _, ok := ceiling[capability]; ok {
				out[capability] = struct{}{}
			}
		}
		return out
	}
	base := be.ResolveCaps
	be.ResolveCaps = func(ctx context.Context, call aipapi.Call, cand routing.AttemptCandidate) aipapi.BackendCaps {
		if base == nil {
			return limit(ceiling)
		}
		return limit(base(ctx, call, cand))
	}
	if observe := be.ResolveSupport; observe != nil {
		be.ResolveSupport = func(ctx context.Context, call aipapi.Call, cand routing.AttemptCandidate) execbackend.SupportObservation {
			support := observe(ctx, call, cand)
			support.Caps = limit(support.Caps)
			return support
		}
	}
	return be
}
