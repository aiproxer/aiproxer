package contract

import (
	"context"

	"github.com/aiproxer/aiproxer/internal/core/routing"
)

type nativeRoutingKey struct{}

func NativeRouteBinder(prefixes []string, fallback string) func(context.Context, string) context.Context {
	set := routing.NewPrefixSet(prefixes)
	return func(ctx context.Context, header string) context.Context {
		selected := routing.ExplicitRoute(header)
		return context.WithValue(ctx, nativeRoutingKey{}, func(model string, namedModel bool) routing.ResolvedRoute {
			if selected.Selector != "" {
				return selected
			}
			if namedModel {
				return set.ResolveNativeNamedModel(ctx, model, fallback)
			}
			return set.ResolveInlineOrDefault(model, fallback)
		})
	}
}

// ResolveNativeRoute uses ingress-bound policy, optionally resolving exact wire model names.
func ResolveNativeRoute(ctx context.Context, model string, namedModel bool) routing.ResolvedRoute {
	if resolve, _ := ctx.Value(nativeRoutingKey{}).(func(string, bool) routing.ResolvedRoute); resolve != nil {
		return resolve(model, namedModel)
	}
	return routing.ResolvedRoute{}
}
