package routing

import (
	"context"
	"slices"
	"strings"

	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
)

type continuationConstraintKey struct{}

// WithContinuationConstraint carries the stored continuation lineage a request
// must remain compatible with into admission. A nil constraint clears none.
func WithContinuationConstraint(ctx context.Context, constraint *ContinuationConstraint) context.Context {
	if constraint == nil {
		return ctx
	}
	return context.WithValue(ctx, continuationConstraintKey{}, *constraint)
}

// ContinuationConstraintFromContext returns the stored continuation lineage
// carried for this request, if any.
func ContinuationConstraintFromContext(ctx context.Context) (ContinuationConstraint, bool) {
	if ctx == nil {
		return ContinuationConstraint{}, false
	}
	c, ok := ctx.Value(continuationConstraintKey{}).(ContinuationConstraint)
	return c, ok
}

// ContinuationConstraintFor projects stored parent lineage and native
// requirements into the routing admission constraint. Only provider-bound
// lineage is projected as a candidate pin; a portable record carrying native
// requirements keeps the constraint for those requirements without inheriting
// portable model/route fields as a pin. Portable records carrying no native
// requirements leave the constraint unset; protocol requirements are not
// projected because the materialized item trajectory re-derives them, while a
// parent turn's call-level requirements do not apply to the child turn.
func ContinuationConstraintFor(lineage aipcont.Lineage, native []aipcont.NativeRequirement) *ContinuationConstraint {
	native = NormalizeNativeRequirements(native)
	if !lineage.ProviderBound && len(native) == 0 {
		return nil
	}
	constraint := &ContinuationConstraint{NativeRequirements: native}
	if lineage.ProviderBound {
		constraint.Lineage = lineage
	}
	return constraint
}

// InheritContinuationLineage applies a stored parent's provider-bound lineage
// and native requirements to a child continuation record.
func InheritContinuationLineage(child, parent aipcont.Lineage, parentNative []aipcont.NativeRequirement) (aipcont.Lineage, []aipcont.NativeRequirement) {
	if parent.ProviderBound {
		child.ProviderBound = true
		child.ProviderID = parent.ProviderID
		child.CandidateKey = parent.CandidateKey
		child.Model = parent.Model
		child.RouteSelector = parent.RouteSelector
		child.ResolvedModelRoute = parent.ResolvedModelRoute
	}
	return child, NormalizeNativeRequirements(parentNative)
}

type nativeRequirementIdentity struct {
	backendID string
	model     string
	kind      string
	dialect   string
}

// NormalizeNativeRequirements sorts and deduplicates native requirements,
// coalescing entries that differ only by an empty implementor while preserving
// distinct non-empty implementors.
func NormalizeNativeRequirements(in []aipcont.NativeRequirement) []aipcont.NativeRequirement {
	if len(in) == 0 {
		return nil
	}
	positions := make(map[nativeRequirementIdentity][]int, len(in))
	out := make([]aipcont.NativeRequirement, 0, len(in))
	for _, raw := range in {
		req := aipcont.NativeRequirement{
			BackendID:   strings.TrimSpace(raw.BackendID),
			Model:       strings.TrimSpace(raw.Model),
			Kind:        strings.TrimSpace(raw.Kind),
			Dialect:     strings.TrimSpace(raw.Dialect),
			Implementor: strings.TrimSpace(raw.Implementor),
		}
		key := nativeRequirementIdentity{req.BackendID, req.Model, req.Kind, req.Dialect}
		indexes := positions[key]
		if req.Implementor == "" {
			if len(indexes) > 0 {
				continue
			}
			positions[key] = append(indexes, len(out))
			out = append(out, req)
			continue
		}
		duplicate := false
		for _, index := range indexes {
			if out[index].Implementor == req.Implementor {
				duplicate = true
				break
			}
		}
		if duplicate {
			continue
		}
		if len(indexes) == 1 && out[indexes[0]].Implementor == "" {
			out[indexes[0]].Implementor = req.Implementor
			continue
		}
		positions[key] = append(indexes, len(out))
		out = append(out, req)
	}
	slices.SortFunc(out, func(a, b aipcont.NativeRequirement) int {
		if c := strings.Compare(a.BackendID, b.BackendID); c != 0 {
			return c
		}
		if c := strings.Compare(a.Model, b.Model); c != 0 {
			return c
		}
		if c := strings.Compare(a.Kind, b.Kind); c != 0 {
			return c
		}
		if c := strings.Compare(a.Dialect, b.Dialect); c != 0 {
			return c
		}
		return strings.Compare(a.Implementor, b.Implementor)
	})
	return out
}

// MergeNativeRequirements returns the normalized union of two requirement sets.
func MergeNativeRequirements(existing, incoming []aipcont.NativeRequirement) []aipcont.NativeRequirement {
	if len(existing) == 0 {
		return NormalizeNativeRequirements(incoming)
	}
	if len(incoming) == 0 {
		return NormalizeNativeRequirements(existing)
	}
	merged := make([]aipcont.NativeRequirement, 0, len(existing)+len(incoming))
	merged = append(merged, existing...)
	merged = append(merged, incoming...)
	return NormalizeNativeRequirements(merged)
}
