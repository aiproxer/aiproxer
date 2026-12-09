package routing_test

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
)

// currentRegistryResolver is a request-bound registry that knows one model.
type currentRegistryResolver struct {
	rows map[string]string // "backend\x00model" -> native
}

func (c currentRegistryResolver) ResolveModelBinding(backendID, model string) routing.ModelBinding {
	if native, ok := c.rows[backendID+"\x00"+model]; ok {
		return routing.ModelBinding{Kind: routing.ModelBindingExactCanonical, Native: native}
	}
	return routing.ModelBinding{Kind: routing.ModelBindingUnknown}
}

// TestFrozenDefaultModelResolver_prefersTheFrozenBinding proves the
// generation's frozen binding wins for the leaf of its derived default route.
// The proxy chose that route, so it keeps the mapping it was compiled with even
// when the inventory moved on.
func TestFrozenDefaultModelResolver_prefersTheFrozenBinding(t *testing.T) {
	t.Parallel()
	inner := currentRegistryResolver{rows: map[string]string{
		"backend\x00vendor/a": "native-v2",
	}}
	resolver := routing.NewFrozenDefaultModelResolver(inner, routing.DefaultRouteBindings{{
		Backend: "backend",
		Model:   "vendor/a",
		Native:  "native-v1",
	}})
	got := resolver.ResolveModelBinding("backend", "vendor/a")
	if got.Kind != routing.ModelBindingExactCanonical || got.Native != "native-v1" {
		t.Fatalf("binding = %+v want the frozen native-v1", got)
	}
}

// TestFrozenDefaultModelResolver_usesTheCurrentRegistryForOtherRoutes proves
// the frozen binding never overrides the current registry for a route it does
// not own.
func TestFrozenDefaultModelResolver_usesTheCurrentRegistryForOtherRoutes(t *testing.T) {
	t.Parallel()
	inner := currentRegistryResolver{rows: map[string]string{
		"backend\x00vendor/b": "native-b",
	}}
	resolver := routing.NewFrozenDefaultModelResolver(inner, routing.DefaultRouteBindings{{
		Backend: "backend",
		Model:   "vendor/a",
		Native:  "native-v1",
	}})
	got := resolver.ResolveModelBinding("backend", "vendor/b")
	if got.Kind != routing.ModelBindingExactCanonical || got.Native != "native-b" {
		t.Fatalf("binding = %+v want the current native-b", got)
	}
	got = resolver.ResolveModelBinding("backend", "vendor/unknown")
	if got.Kind != routing.ModelBindingUnknown {
		t.Fatalf("binding = %+v want unknown", got)
	}
}

// TestFrozenDefaultModelResolver_keepsTheCurrentWrongBackendRejection proves
// the frozen binding never resurrects a mapping the current registry rejects.
// The executor's wrong-backend protection stays authoritative.
func TestFrozenDefaultModelResolver_keepsTheCurrentWrongBackendRejection(t *testing.T) {
	t.Parallel()
	inner := wrongBackendResolver{}
	resolver := routing.NewFrozenDefaultModelResolver(inner, routing.DefaultRouteBindings{{
		Backend: "backend-a",
		Model:   "vendor/a",
		Native:  "native-v1",
	}})
	got := resolver.ResolveModelBinding("backend-b", "vendor/a")
	if got.Kind != routing.ModelBindingWrongBackend {
		t.Fatalf("binding = %+v want the wrong-backend rejection", got)
	}
}

// wrongBackendResolver rejects every model: the canonical id belongs to
// another backend.
type wrongBackendResolver struct{}

func (wrongBackendResolver) ResolveModelBinding(string, string) routing.ModelBinding {
	return routing.ModelBinding{Kind: routing.ModelBindingWrongBackend}
}

// TestDefaultRouteModelResolver_usesTheFrozenBindingsOnlyForTheDefaultRoute
// proves the request-bound registry stays authoritative for every route except
// the one the proxy chose itself.
//
// The generation's frozen bindings are the mapping its own default route needs.
// A request whose route origin is that default route keeps them; a request the
// client routed, and a request whose route came from a continuation parent's
// lineage, use the current registry.
func TestDefaultRouteModelResolver_usesTheFrozenBindingsOnlyForTheDefaultRoute(t *testing.T) {
	t.Parallel()
	inner := currentRegistryResolver{rows: map[string]string{
		"backend\x00vendor/a": "native-v2",
	}}
	bindings := routing.DefaultRouteBindings{{
		Backend: "backend",
		Model:   "vendor/a",
		Native:  "native-v1",
	}}
	for name, origin := range map[string]routing.RouteOrigin{
		"explicit": routing.RouteOriginExplicit,
		"lineage":  routing.RouteOriginLineage,
		"unset":    routing.RouteOriginUnset,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := routing.WithRouteOrigin(context.Background(), origin)
			resolver := routing.DefaultRouteModelResolver(ctx, inner)
			got := resolver.ResolveModelBinding("backend", "vendor/a")
			if got.Kind != routing.ModelBindingExactCanonical || got.Native != "native-v2" {
				t.Fatalf("binding = %+v want the current native-v2", got)
			}
		})
	}
	t.Run("default route", func(t *testing.T) {
		t.Parallel()
		ctx := routing.WithRouteOrigin(context.Background(), routing.RouteOriginDefault)
		ctx = routing.WithDefaultRouteBindings(ctx, bindings)
		resolver := routing.DefaultRouteModelResolver(ctx, inner)
		got := resolver.ResolveModelBinding("backend", "vendor/a")
		if got.Kind != routing.ModelBindingExactCanonical || got.Native != "native-v1" {
			t.Fatalf("binding = %+v want the frozen native-v1", got)
		}
	})
}
