package contract

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
)

func TestNativeRoutingRequiresBoundResolver(t *testing.T) {
	if got := ResolveNativeRoute(t.Context(), "openai:model", false); got != (routing.ResolvedRoute{}) {
		t.Fatalf("unbound request resolved a route: %+v", got)
	}
	ctx := NativeRouteBinder([]string{"openai"}, "")(t.Context(), "")
	if got, want := ResolveNativeRoute(ctx, "openai:model", false), routing.ExplicitRoute("openai:model"); got != want {
		t.Fatalf("bound request resolved %+v, want %+v", got, want)
	}
}

func TestNativeModelRoutingRetainsIngressAuthority(t *testing.T) {
	ctx := routing.WithNamedModelPolicy(t.Context(), routing.NamedModelPolicy{
		Lookup: func(model string) routing.NamedModelMatch {
			if model == "model" {
				return routing.NamedModelMatch{BackendID: "backend", CanonicalID: "vendor/model"}
			}
			return routing.NamedModelMatch{}
		},
		RejectUnknown: true,
	})
	binder := NativeRouteBinder([]string{"backend"}, "backend:default")
	bound := binder(ctx, "")
	if got := ResolveNativeRoute(bound, "model", true); got.Selector != "backend:model" || got.Origin != routing.RouteOriginNamedModel {
		t.Fatalf("native model route: %+v", got)
	}
	if got := ResolveNativeRoute(bound, "model", false); got != routing.DefaultRoute("backend:default") {
		t.Fatalf("legacy native route changed: %+v", got)
	}
	if got := ResolveNativeRoute(bound, "unknown", true); !got.ModelFallback.Reject {
		t.Fatalf("unknown model bypassed rejection policy: %+v", got)
	}
	if got := ResolveNativeRoute(bound, "unknown", false); got != routing.DefaultRoute("backend:default") {
		t.Fatalf("legacy unknown model changed: %+v", got)
	}
	for _, namedModel := range []bool{false, true} {
		if got := ResolveNativeRoute(binder(ctx, "backend:override"), "model", namedModel); got != routing.ExplicitRoute("backend:override") {
			t.Fatalf("explicit route lost precedence (named model=%t): %+v", namedModel, got)
		}
	}
	if got := ResolveNativeRoute(bound, "backend:inline", true); got != routing.ExplicitRoute("backend:inline") {
		t.Fatalf("inline route lost precedence: %+v", got)
	}
	if got := ResolveNativeRoute(t.Context(), "model", true); got != (routing.ResolvedRoute{}) {
		t.Fatalf("unbound request resolved a route: %+v", got)
	}
}
