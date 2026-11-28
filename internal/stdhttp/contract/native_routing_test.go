package contract

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
)

func TestNativeRoutingRequiresBoundResolver(t *testing.T) {
	if got := ResolveNativeRoute(t.Context(), "openai:model"); got != (routing.ResolvedRoute{}) {
		t.Fatalf("unbound request resolved a route: %+v", got)
	}
	ctx := WithNativeRouteResolver(t.Context(), routing.ExplicitRoute)
	if got, want := ResolveNativeRoute(ctx, "openai:model"), routing.ExplicitRoute("openai:model"); got != want {
		t.Fatalf("bound request resolved %+v, want %+v", got, want)
	}
}
