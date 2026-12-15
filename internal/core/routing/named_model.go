package routing

import (
	"context"
	"fmt"
	"strings"
)

// NamedModelMatch is the registry's exact lookup result for a bare model name.
type NamedModelMatch struct {
	BackendID   string
	CanonicalID string
	Ambiguous   bool
}

// ExactSelector returns a route only when parsing preserves the complete registry ID.
func (m NamedModelMatch) ExactSelector() string {
	if m.Ambiguous || m.BackendID == "" || m.CanonicalID == "" {
		return ""
	}
	selector := m.BackendID + ":" + m.CanonicalID
	parsed, err := Parse(selector)
	if err != nil || len(parsed.Alternatives) != 1 {
		return ""
	}
	primary := parsed.Alternatives[0].Primary
	if primary == nil || primary.Backend != m.BackendID || primary.Model != m.CanonicalID {
		return ""
	}
	return selector
}

// NamedModelPolicy binds the request's registry publication to the compiled
// model aliases and the configured handling for missing models.
type NamedModelPolicy struct {
	Lookup        func(string) NamedModelMatch
	Aliases       *AliasResolver
	RejectUnknown bool
}

type namedModelPolicyKey struct{}

type namedModelIntentKey struct{}

// BindRegistryModel keeps the logical request name beside the bound selector.
func (r ResolvedRoute) BindRegistryModel(ctx context.Context) context.Context {
	if r.RegistryModel == "" {
		return ctx
	}
	return context.WithValue(ctx, namedModelIntentKey{}, r)
}

// RegistryModelIntent returns the logical name while its registry route is authoritative.
func RegistryModelIntent(ctx context.Context, selector string) string {
	if RouteOriginFromContext(ctx) != RouteOriginNamedModel {
		return ""
	}
	route, _ := ctx.Value(namedModelIntentKey{}).(ResolvedRoute)
	if route.Selector != selector {
		return ""
	}
	return route.RegistryModel
}

func WithNamedModelPolicy(ctx context.Context, policy NamedModelPolicy) context.Context {
	return context.WithValue(ctx, namedModelPolicyKey{}, policy)
}

func HasNamedModelPolicy(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	_, ok := ctx.Value(namedModelPolicyKey{}).(NamedModelPolicy)
	return ok
}

type ModelFallbackReason string

const (
	ModelFallbackUnknown    ModelFallbackReason = "unknown"
	ModelFallbackAmbiguous  ModelFallbackReason = "ambiguous"
	ModelFallbackUnroutable ModelFallbackReason = "unroutable"
)

// ModelFallback describes an unresolved bare model and the operator policy
// to apply if a higher-priority route does not replace the decision.
type ModelFallback struct {
	Requested string
	Reason    ModelFallbackReason
	Reject    bool
}

type modelFallbackKey struct{}

func WithModelFallback(ctx context.Context, fallback ModelFallback) context.Context {
	if fallback.Reason == "" {
		return ctx
	}
	return context.WithValue(ctx, modelFallbackKey{}, fallback)
}

func ModelFallbackFromContext(ctx context.Context) (ModelFallback, bool) {
	fallback, ok := ctx.Value(modelFallbackKey{}).(ModelFallback)
	return fallback, ok
}

// ModelNotFoundError rejects a bare model before selecting a backend.
type ModelNotFoundError struct {
	Model  string
	Reason ModelFallbackReason
}

func (e *ModelNotFoundError) Error() string {
	switch e.Reason {
	case ModelFallbackAmbiguous:
		return fmt.Sprintf("model %q is ambiguous", e.Model)
	case ModelFallbackUnroutable:
		return fmt.Sprintf("model %q cannot be routed exactly", e.Model)
	default:
		return fmt.Sprintf("model %q was not found", e.Model)
	}
}

// DefaultRouteFallback returns the model fallback carried for the default
// route and, when the operator's unknown-model policy rejects the bare
// model that matched no route, the *ModelNotFoundError every request-route
// compile must refuse with instead of serving the default route the
// operator refused. It is the one enforcement of that policy: candidate
// planning, prefix-reuse scope proof, and conversation-bootstrap intent
// all refuse here. The fallback is reported only for the default route: a
// route a later authority replaced (origin override) is not the default
// route, so neither the fallback nor the refusal applies to it, even if a
// stale fallback remains in ctx.
func DefaultRouteFallback(ctx context.Context) (ModelFallback, error) {
	if !RouteOriginFromContext(ctx).IsDefaultRoute() {
		return ModelFallback{}, nil
	}
	fallback, _ := ModelFallbackFromContext(ctx)
	if !fallback.Reject {
		return fallback, nil
	}
	return fallback, &ModelNotFoundError{Model: fallback.Requested, Reason: fallback.Reason}
}

// ResolveNamedModel leaves inline selectors and unnamed defaults with their
// existing authority. It resolves bare names only for generation-bound traffic.
func (p PrefixSet) ResolveNamedModel(ctx context.Context, model, defaultRoute string) ResolvedRoute {
	return p.resolveNamedModel(ctx, model, defaultRoute, false)
}

// ResolveNativeNamedModel resolves the registry destination without replacing
// the client's native wire model with a canonical identifier. The caller
// must verify the planned wire model against the original request.
func (p PrefixSet) ResolveNativeNamedModel(ctx context.Context, model, defaultRoute string) ResolvedRoute {
	return p.resolveNamedModel(ctx, model, defaultRoute, true)
}

func (p PrefixSet) resolveNamedModel(ctx context.Context, model, defaultRoute string, native bool) ResolvedRoute {
	model = strings.TrimSpace(model)
	route := p.ResolveInlineOrDefault(model, defaultRoute)
	if ctx == nil || model == "" || route.Origin == RouteOriginExplicit {
		return route
	}
	policy, bound := ctx.Value(namedModelPolicyKey{}).(NamedModelPolicy)
	if !bound {
		return route
	}

	match := policy.Lookup(model)
	switch {
	case match.Ambiguous:
		route.ModelFallback = ModelFallback{Requested: model, Reason: ModelFallbackAmbiguous}
	case match.BackendID != "":
		if native {
			match.CanonicalID = model
		}
		if selector := match.ExactSelector(); selector != "" {
			return ResolvedRoute{Selector: selector, Origin: RouteOriginNamedModel, RegistryModel: model}
		}
		route.ModelFallback = ModelFallback{Requested: model, Reason: ModelFallbackUnroutable}
	default:
		if alias := policy.Aliases.Resolve(model); alias != model {
			return ResolvedRoute{Selector: alias, Origin: RouteOriginNamedModel}
		}
		route.ModelFallback = ModelFallback{Requested: model, Reason: ModelFallbackUnknown}
	}

	route.ModelFallback.Reject = policy.RejectUnknown || route.Selector == ""
	if route.Selector == "" {
		// Preserve a route intent until the final route authority has run.
		route.Selector, route.Origin = model, RouteOriginDefault
	}
	return route
}
