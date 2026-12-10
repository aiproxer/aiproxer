package frontendpipe

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/routeselect"
)

// TestResolveRoute_reportsTheOriginOfEveryRouteSource proves the pipeline
// resolves the request's route once and reports the origin that produced it.
//
// The origin is the route's provenance: only a route the proxy chose because
// the client named none is a default route. A client that names a route keeps
// it, even when it names the route the default would have.
func TestResolveRoute_reportsTheOriginOfEveryRouteSource(t *testing.T) {
	t.Parallel()
	prefixes := routeselect.NewPrefixSet([]string{"wire-backend"})
	newRequest := func() *http.Request {
		return httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}"))
	}
	newRequestWithRouteHeader := func() *http.Request {
		req := newRequest()
		req.Header.Set("X-AIP-Route", "wire-backend:named-model")
		return req
	}

	t.Run("route header", func(t *testing.T) {
		t.Parallel()
		spec := &Spec[struct{}]{}
		resolved := resolvePreAdmissionRoute(spec, newRequestWithRouteHeader().Header, PathMatch{})
		if resolved.Selector != "wire-backend:named-model" {
			t.Fatalf("selector = %q", resolved.Selector)
		}
		if resolved.Origin != routing.RouteOriginExplicit {
			t.Fatalf("origin = %q want explicit", resolved.Origin)
		}
	})

	t.Run("frontend resolver", func(t *testing.T) {
		t.Parallel()
		spec := &Spec[struct{}]{}
		spec.ResolvePreAdmissionRoute = func(_ http.Header, _ PathMatch) routing.ResolvedRoute {
			return routing.DefaultRoute("wire-backend:default-model")
		}
		resolved := resolvePreAdmissionRoute(spec, newRequest().Header, PathMatch{})
		if resolved.Selector != "wire-backend:default-model" {
			t.Fatalf("selector = %q", resolved.Selector)
		}
		if resolved.Origin != routing.RouteOriginDefault {
			t.Fatalf("origin = %q want default", resolved.Origin)
		}
	})

	t.Run("body model", func(t *testing.T) {
		t.Parallel()
		spec := &Spec[struct{}]{}
		spec.RoutePrefixes = prefixes
		spec.RouteFromBodyModel = true
		spec.DefaultRouteSelector = "wire-backend:default-model"
		body := []byte(`{"model":"plain-model"}`)
		resolved := resolvePreAdmissionRoute(spec, newRequest().Header, PathMatch{})
		// The body-dependent half runs under the decode-admission permit.
		resolved = resolveBodyModelRoute(t.Context(), spec, resolved, body, bodyModel{})
		if resolved.Selector != "wire-backend:default-model" {
			t.Fatalf("selector = %q", resolved.Selector)
		}
		if resolved.Origin != routing.RouteOriginDefault {
			t.Fatalf("origin = %q want default", resolved.Origin)
		}
	})

	t.Run("body model with a known prefix", func(t *testing.T) {
		t.Parallel()
		spec := &Spec[struct{}]{}
		spec.RoutePrefixes = prefixes
		spec.RouteFromBodyModel = true
		spec.DefaultRouteSelector = "wire-backend:default-model"
		body := []byte(`{"model":"wire-backend:model-a"}`)
		resolved := resolvePreAdmissionRoute(spec, newRequest().Header, PathMatch{})
		// The body-dependent half runs under the decode-admission permit.
		resolved = resolveBodyModelRoute(t.Context(), spec, resolved, body, bodyModel{})
		if resolved.Selector != "wire-backend:model-a" {
			t.Fatalf("selector = %q", resolved.Selector)
		}
		if resolved.Origin != routing.RouteOriginExplicit {
			t.Fatalf("origin = %q want explicit", resolved.Origin)
		}
	})
}

// TestResolveBodyModelRoute_usesIngressScanModel proves the body-model route
// decision consumes the model value the ingress preflight scan recorded instead
// of decoding the whole request body again. The body here is deliberately
// different (and malformed) so a second full-body decode would be observable.
func TestResolveBodyModelRoute_usesIngressScanModel(t *testing.T) {
	t.Parallel()
	spec := &Spec[struct{}]{}
	spec.RoutePrefixes = routeselect.NewPrefixSet([]string{"wire-backend"})
	spec.RouteFromBodyModel = true
	spec.DefaultRouteSelector = "wire-backend:default-model"
	body := []byte(`{"model": not-json`)

	scanned := bodyModel{value: "wire-backend:from-scan", ok: true}
	resolved := resolveBodyModelRoute(t.Context(), spec, routing.ResolvedRoute{}, body, scanned)
	if resolved.Selector != "wire-backend:from-scan" || resolved.Origin != routing.RouteOriginExplicit {
		t.Fatalf("selector = %q origin = %q, want wire-backend:from-scan explicit", resolved.Selector, resolved.Origin)
	}

	// Without scan evidence the helper keeps the historical whole-body decode.
	resolved = resolveBodyModelRoute(t.Context(), spec, routing.ResolvedRoute{}, []byte(`{"model":"wire-backend:from-body"}`), bodyModel{})
	if resolved.Selector != "wire-backend:from-body" || resolved.Origin != routing.RouteOriginExplicit {
		t.Fatalf("selector = %q origin = %q, want wire-backend:from-body explicit", resolved.Selector, resolved.Origin)
	}
}

// TestResolveDecodeRoute_usesIngressScanModel proves the standard model route
// consumes scan evidence while custom body resolvers keep their payload-based
// fallback and explicit header routes still win.
func TestResolveDecodeRoute_usesIngressScanModel(t *testing.T) {
	t.Parallel()
	spec := &Spec[struct{}]{}
	spec.RoutePrefixes = routeselect.NewPrefixSet([]string{"wire-backend"})
	spec.RouteFromBodyModel = true
	spec.DefaultRouteSelector = "wire-backend:default-model"
	scanned := bodyModel{value: "wire-backend:from-scan", ok: true}
	body := []byte(`{"model":"wire-backend:from-body"}`)

	resolved := resolveDecodeRoute(t.Context(), spec, routing.ResolvedRoute{}, PathMatch{}, body, scanned)
	if resolved.Selector != "wire-backend:from-scan" || resolved.Origin != routing.RouteOriginExplicit {
		t.Fatalf("default branch: selector = %q origin = %q, want wire-backend:from-scan explicit", resolved.Selector, resolved.Origin)
	}

	spec.ResolveBodyRoute = func([]byte, PathMatch) routing.ResolvedRoute {
		return routing.ResolvedRoute{Selector: "wire-backend:hook-model"}
	}
	resolved = resolveDecodeRoute(t.Context(), spec, routing.ResolvedRoute{}, PathMatch{}, body, scanned)
	if resolved.Selector != "wire-backend:from-body" || resolved.Origin != routing.RouteOriginExplicit {
		t.Fatalf("hook branch: selector = %q origin = %q, want wire-backend:from-body explicit", resolved.Selector, resolved.Origin)
	}

	noHook := &Spec[struct{}]{Config: spec.Config}
	resolved = resolveDecodeRoute(t.Context(), noHook, routing.ExplicitRoute("wire-backend:header-model"), PathMatch{}, body, scanned)
	if resolved.Selector != "wire-backend:header-model" {
		t.Fatalf("path/header route overridden: selector = %q", resolved.Selector)
	}
}
