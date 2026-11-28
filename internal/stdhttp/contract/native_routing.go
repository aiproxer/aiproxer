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
		return WithNativeRouteResolver(ctx, func(model string) routing.ResolvedRoute {
			if selected.Selector != "" {
				return selected
			}
			return set.ResolveInlineOrDefault(model, fallback)
		})
	}
}

func WithNativeRouteResolver(ctx context.Context, resolve func(string) routing.ResolvedRoute) context.Context {
	return context.WithValue(ctx, nativeRoutingKey{}, resolve)
}

func ResolveNativeRoute(ctx context.Context, model string) routing.ResolvedRoute {
	if resolve, _ := ctx.Value(nativeRoutingKey{}).(func(string) routing.ResolvedRoute); resolve != nil {
		return resolve(model)
	}
	return routing.ResolvedRoute{}
}
