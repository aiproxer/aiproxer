package runtime

import (
	"context"

	"github.com/aiproxer/aiproxer/internal/core/routing"
)

// wireRouteModelResolver returns the resolver the wire lane composes a route
// with.
//
// Named-model proofs use the same request-bound registry as assessment.
// The derived default route keeps its generation-frozen bindings. Other
// selectors keep the model identity the wire lane resolved on its own.
func wireRouteModelResolver(ctx context.Context) routing.NativeModelResolver {
	origin := routing.RouteOriginFromContext(ctx)
	if origin == routing.RouteOriginNamedModel {
		resolver, _ := routing.NativeModelResolverFromContext(ctx)
		return resolver
	}
	if !origin.IsDefaultRoute() {
		return nil
	}
	bindings, ok := routing.DefaultRouteBindingsFromContext(ctx)
	if !ok {
		return nil
	}
	return routing.FrozenDefaultRouteModelResolver(bindings)
}
