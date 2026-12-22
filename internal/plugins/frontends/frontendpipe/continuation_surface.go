package frontendpipe

import (
	"strings"
	"sync"
	"sync/atomic"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
)

// ContinuationSurfaceTracker stores the latest runtime-observed attempt
// surface evidence for one request. It is safe for the single frontend writer
// and for snapshot reads from the persistence owner.
type ContinuationSurfaceTracker struct {
	mu       sync.Mutex
	surface  routing.ContinuationSurface
	ok       bool
	revision atomic.Uint64
}

// ObserveContinuationSurface records one runtime notification. A replacement
// attempt supersedes prior evidence; any other notification extends the
// committed provider-bound surface for the turn.
func (t *ContinuationSurfaceTracker) ObserveContinuationSurface(surface routing.ContinuationSurface) {
	if t == nil {
		return
	}
	surface.NativeRequirements = append([]aipcont.NativeRequirement(nil), surface.NativeRequirements...)
	surface.ReasoningDialects = append([]aipapi.ReasoningDialect(nil), surface.ReasoningDialects...)
	t.mu.Lock()
	if t.ok && !surface.Replace {
		surface = mergeContinuationSurfaces(t.surface, surface)
	}
	surface.Replace = false
	t.surface = surface
	t.ok = true
	t.revision.Add(1)
	t.mu.Unlock()
}

// Snapshot returns a defensive copy of the latest observed evidence.
func (t *ContinuationSurfaceTracker) Snapshot() (routing.ContinuationSurface, bool) {
	surface, ok, _ := t.SnapshotRevision()
	return surface, ok
}

// SnapshotRevision returns a defensive copy of the latest observed evidence
// and the revision it reflects.
func (t *ContinuationSurfaceTracker) SnapshotRevision() (routing.ContinuationSurface, bool, uint64) {
	if t == nil {
		return routing.ContinuationSurface{}, false, 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	out := t.surface
	out.NativeRequirements = append([]aipcont.NativeRequirement(nil), t.surface.NativeRequirements...)
	out.ReasoningDialects = append([]aipapi.ReasoningDialect(nil), t.surface.ReasoningDialects...)
	return out, t.ok, t.revision.Load()
}

// Revision returns the current observation revision without copying state.
func (t *ContinuationSurfaceTracker) Revision() uint64 {
	if t == nil {
		return 0
	}
	return t.revision.Load()
}

func compatibleNativeRequirements(reqs []aipcont.NativeRequirement, backendID, model string) []aipcont.NativeRequirement {
	compatible := make([]aipcont.NativeRequirement, 0, len(reqs))
	for _, req := range reqs {
		if req.BackendID != "" && backendID != "" && strings.TrimSpace(req.BackendID) != strings.TrimSpace(backendID) {
			continue
		}
		if req.Model != "" && model != "" && strings.TrimSpace(req.Model) != strings.TrimSpace(model) {
			continue
		}
		compatible = append(compatible, req)
	}
	return compatible
}

func mergeContinuationSurfaces(prior, next routing.ContinuationSurface) routing.ContinuationSurface {
	out := next
	out.Replace = false
	if len(next.ReasoningDialects) > 0 {
		out.ReasoningDialects = aipapi.NormalizeReasoningDialects(append([]aipapi.ReasoningDialect(nil), next.ReasoningDialects...))
	} else {
		out.ReasoningDialects = aipapi.NormalizeReasoningDialects(append([]aipapi.ReasoningDialect(nil), prior.ReasoningDialects...))
	}
	if prior.ProviderBound {
		out.ProviderBound = true
		if prior.BackendID != "" {
			out.BackendID = prior.BackendID
		}
		if prior.CandidateKey != "" {
			out.CandidateKey = prior.CandidateKey
		}
		if prior.Model != "" {
			out.Model = prior.Model
		}
		out.NativeRequirements = routing.MergeNativeRequirements(prior.NativeRequirements,
			compatibleNativeRequirements(next.NativeRequirements, out.BackendID, out.Model))
		return out
	}
	if out.BackendID == "" {
		out.BackendID = prior.BackendID
	}
	if out.CandidateKey == "" {
		out.CandidateKey = prior.CandidateKey
	}
	if out.Model == "" {
		out.Model = prior.Model
	}
	out.NativeRequirements = routing.MergeNativeRequirements(prior.NativeRequirements, next.NativeRequirements)
	return out
}

// lineagePinnedModel recovers the candidate model pinned by a provider-bound
// lineage. CandidateKey is the routing Primary.String() key ("backend:model"
// with optional query params); the legacy fallback is Lineage.Model itself.
func lineagePinnedModel(lineage aipcont.Lineage) string {
	key := strings.TrimSpace(lineage.CandidateKey)
	backend := strings.TrimSpace(lineage.ProviderID)
	if key != "" && backend != "" {
		if rest, ok := strings.CutPrefix(key, backend+":"); ok {
			if i := strings.IndexByte(rest, '?'); i >= 0 {
				rest = rest[:i]
			}
			if rest = strings.TrimSpace(rest); rest != "" {
				return rest
			}
		}
	}
	return strings.TrimSpace(lineage.Model)
}

// ApplyContinuationSurface stamps runtime evidence onto a record lineage and
// native requirements. Portable surfaces leave the base lineage untouched; a
// provider-bound surface fills an empty base pin or preserves an existing one.
func ApplyContinuationSurface(
	base aipcont.Lineage,
	native []aipcont.NativeRequirement,
	surface routing.ContinuationSurface,
	ok bool,
) (aipcont.Lineage, []aipcont.NativeRequirement) {
	lineage := base
	outNative := append([]aipcont.NativeRequirement(nil), native...)
	if !ok || !surface.ProviderBound {
		return lineage, outNative
	}
	lineage.ProviderBound = true
	if !base.ProviderBound {
		if backendID := strings.TrimSpace(surface.BackendID); backendID != "" {
			lineage.ProviderID = backendID
		}
		if candidateKey := strings.TrimSpace(surface.CandidateKey); candidateKey != "" {
			lineage.CandidateKey = candidateKey
		}
		// Keep the client-facing lineage model when the base record already
		// carries one; the candidate model is pinned by CandidateKey and the
		// native requirements instead of overwriting the echo/fallback model.
		if strings.TrimSpace(lineage.Model) == "" {
			if model := strings.TrimSpace(surface.Model); model != "" {
				lineage.Model = model
			}
		}
	} else {
		if lineage.ProviderID == "" {
			lineage.ProviderID = strings.TrimSpace(surface.BackendID)
		}
		if lineage.CandidateKey == "" {
			lineage.CandidateKey = strings.TrimSpace(surface.CandidateKey)
		}
		if lineage.Model == "" {
			lineage.Model = strings.TrimSpace(surface.Model)
		}
	}
	pinModel := strings.TrimSpace(surface.Model)
	if base.ProviderBound {
		if model := lineagePinnedModel(lineage); model != "" {
			pinModel = model
		}
	} else if pinModel == "" {
		pinModel = strings.TrimSpace(lineage.Model)
	}
	outNative = routing.MergeNativeRequirements(outNative,
		compatibleNativeRequirements(surface.NativeRequirements, lineage.ProviderID, pinModel))
	return lineage, outNative
}
