package frontendpipe

import (
	"context"
	"net/http"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/routing"
)

// resolvePreAdmissionRoute resolves the request's route from the inputs the
// pipeline can inspect before it admits decode resources: the frontend's own
// metadata-only resolver (a URL-path model, for example) and the route header.
//
// The route origin is the route's provenance: it is the default origin only
// when the proxy chose the route because the client named none. A client that
// names a route keeps it, even when it names the route the default would have.
//
// A route that depends on the request body is resolved separately, under the
// decode-admission permit: parsing a full request body is exactly the work that
// permit bounds, so it must never run before the permit is granted.
func resolvePreAdmissionRoute[Opts any](spec *Spec[Opts], headers http.Header, pm PathMatch) routing.ResolvedRoute {
	if spec.ResolvePreAdmissionRoute != nil {
		if resolved := spec.ResolvePreAdmissionRoute(headers, pm); strings.TrimSpace(resolved.Selector) != "" {
			return resolved
		}
	}
	header := strings.TrimSpace(spec.HTTPHeaders.RouteSelector(headers))
	if header == "" {
		return routing.ResolvedRoute{}
	}
	return routing.ExplicitRoute(header)
}

// resolveDecodeRoute runs under the admission permit. Frontend hooks own plan
// selection when configured. A bare model may resolve against the bound inventory
// once the frontend has allowed it to supply the route. model carries the value
// the ingress scan recorded for the request's top-level model member.
func resolveDecodeRoute[Opts any](ctx context.Context, spec *Spec[Opts], current routing.ResolvedRoute, pm PathMatch, body []byte, model bodyModel) routing.ResolvedRoute {
	switch {
	case spec.ResolveBodyRoute != nil:
		resolved := spec.ResolveBodyRoute(body, pm)
		if spec.RouteFromBodyModel && resolved.Origin != routing.RouteOriginExplicit {
			return spec.RoutePrefixes.ResolveNamedModelFromBody(ctx, body, spec.DefaultRouteSelector)
		}
		return resolved
	case current.Origin != routing.RouteOriginExplicit && pm.Model != "":
		return spec.RoutePrefixes.ResolveNamedModel(ctx, pm.Model, spec.DefaultRouteSelector)
	default:
		return resolveBodyModelRoute(ctx, spec, current, body, model)
	}
}

// resolveBodyModelRoute resolves the route from the body model when the request
// does not already name one. It must run under the decode-admission permit,
// together with the protocol decode it prepares.
func resolveBodyModelRoute[Opts any](ctx context.Context, spec *Spec[Opts], current routing.ResolvedRoute, body []byte, model bodyModel) routing.ResolvedRoute {
	if current.Selector != "" || !spec.RouteFromBodyModel {
		return current
	}
	return namedModelRoute(ctx, spec, body, model)
}

// bindDecodedRoute installs the final route after frontend decode and continuation hooks.
//
// It also carries a parent continuation's pinned lineage into admission, so
// provider-bound continuation state cannot silently reroute to another
// candidate.
func bindDecodedRoute(ctx context.Context, decoded *Decoded, resolved routing.ResolvedRoute) context.Context {
	if decoded != nil && decoded.Continuation != nil {
		ctx = routing.WithContinuationConstraint(ctx, decoded.Continuation)
	}
	if decoded != nil && decoded.ContinuationObserver != nil {
		ctx = routing.WithContinuationSurfaceObserver(ctx, decoded.ContinuationObserver)
	}
	origin := resolved.Origin
	if decoded != nil && decoded.RouteOrigin != routing.RouteOriginUnset {
		origin = decoded.RouteOrigin
	}
	ctx = routing.WithRouteOrigin(ctx, origin)
	if origin.IsDefaultRoute() {
		fallback := decoded.ModelFallback
		if fallback.Reason == "" {
			fallback = resolved.ModelFallback
		}
		ctx = routing.WithModelFallback(ctx, fallback)
	} else if origin == routing.RouteOriginNamedModel {
		if decoded != nil && decoded.registryModelRoute.RegistryModel != "" {
			resolved = decoded.registryModelRoute
		}
		ctx = resolved.BindRegistryModel(ctx)
	}
	return ctx
}

func applyRetainedRoute(decoded *Decoded, resolved routing.ResolvedRoute) {
	if decoded == nil {
		return
	}
	if decoded.RouteOrigin == routing.RouteOriginUnset {
		decoded.RouteOrigin = resolved.Origin
		decoded.ModelFallback = resolved.ModelFallback
	}
	decoded.registryModelRoute = resolved
}
