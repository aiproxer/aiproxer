// Package stdhttp registers bundled frontend HTTP handlers on a ServeMux (standard distribution wiring).
package stdhttp

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/toolcall"
)

// geminiFrontendID is the factory ID for the Gemini frontend plugin. It is used
// to defer Gemini route registration (broad /v1beta/ prefixes) after narrower
// protocol handlers. Sync tests in mount_constants_test.go verify alignment
// with the canonical value in the gemini package.
const geminiFrontendID = "gemini"

// MountBundledFrontendsInput carries the generic frontend composition inputs.
type MountBundledFrontendsInput struct {
	Mux          *http.ServeMux
	Frontends    HTTPFrontendInput
	hostPatterns []string
}

// MountBundledFrontends registers enabled frontend protocol handlers from config on mux.
// Gemini is mounted under /v1beta/ and /v1beta1/ only (after other prefixes when present).
// MaxRequestBodyBytes is forwarded to handlers; zero means each handler's default body cap.
// Mux, Frontends.Executor, and Frontends.Registry must be non-nil.
func MountBundledFrontends(in MountBundledFrontendsInput) error {
	fe := in.Frontends
	if in.Mux == nil {
		return fmt.Errorf("stdhttp: nil mux")
	}
	if fe.Executor == nil {
		return fmt.Errorf("stdhttp: nil exec")
	}
	if fe.Registry == nil {
		return fmt.Errorf("stdhttp: nil plugin registry")
	}
	nativeRoutes, err := httpcontract.NativeRoutesForMount(fe.NativeRoutes, http.HandlerFunc(nativeUnsupportedEndpoint))
	if err != nil {
		return fmt.Errorf("stdhttp: native routes: %w", err)
	}
	nativeRoutes, err = validateRouteClaims(fe, nativeRoutes, in.hostPatterns)
	if err != nil {
		return err
	}
	mountALegCancel(in.Mux, fe)
	plugins := slices.Clone(fe.Plugins)
	if err := callMount(func() error {
		for _, gemini := range []bool{false, true} {
			for _, p := range plugins {
				if !p.Enabled || (p.FactoryID() == geminiFrontendID) != gemini {
					continue
				}
				var report func(toolcall.OutputPreserver)
				if fe.ReportEgress != nil {
					report = func(egress toolcall.OutputPreserver) { fe.ReportEgress(p.InstanceID(), egress) }
				}
				if err := fe.Registry.MountFrontend(
					p.FactoryID(),
					in.Mux,
					aipsdk.FrontendMountOptions{
						ReportEgress:        report,
						PluginCfg:           p.Config,
						Exec:                fe.Executor,
						DefaultRoute:        fe.DefaultRouteSelector,
						RoutePrefixes:       fe.RoutePrefixes,
						MaxRequestBodyBytes: fe.MaxRequestBodyBytes, DecodeAdmission: fe.DecodeAdmission,
						TrafficPorts:            fe.TrafficPorts,
						PreRequestKeepalive:     fe.PreRequestKeepalive,
						HTTPHeaders:             fe.HTTPHeaders,
						StreamKeepaliveInterval: fe.StreamKeepaliveInterval,
						GenerationContext:       httpcontract.WithPrefixReuseMount(fe.GenerationContext, fe.PrefixReuse, p.InstanceID()), ContinuationWiringFactory: fe.ContinuationWiringFactory,
						FrontendInstanceID:  p.InstanceID(),
						NativeResponsesSeam: fe.NativeResponsesSeam,
						Log:                 fe.Log,
					},
				); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		return err
	}
	return mountNativeRoutes(in.Mux, nativeRoutes, fe)
}

// validateRouteClaims checks ownership before mounting frontends or native routes.
// An overlapping contribution fails the candidate; a stub yields to existing routes.
func validateRouteClaims(fe HTTPFrontendInput, nativeRoutes []httpcontract.ValidatedNativeRoute, hostPatterns []string) ([]httpcontract.ValidatedNativeRoute, error) {
	reg := httpcontract.NewRouteRegistry()
	unknownFrontend := ""
	hostPatterns = append([]string{aLegCancelPrefix, "/admin", "/admin/"}, hostPatterns...)
	var frontendPatterns []string
	for _, p := range fe.Plugins {
		if !p.Enabled {
			continue
		}
		provider := fe.FrontendRouteClaims[p.FactoryID()]
		if provider == nil {
			unknownFrontend = p.InstanceID()
			continue
		}
		claims, err := provider(p.InstanceID(), p.Config)
		if err != nil {
			return nil, fmt.Errorf("stdhttp: route claims for %q: %w", p.FactoryID(), err)
		}
		if err := reg.ValidateCanonicalPathTakeover(httpcontract.CanonicalLegacyBasePath, claims); err != nil {
			return nil, wrapRouteConflict(err)
		}
		if err := reg.RegisterAll(claims); err != nil {
			return nil, wrapRouteConflict(err)
		}
		for _, claim := range claims {
			if pattern := strings.TrimSpace(claim.ServePattern); pattern != "" {
				frontendPatterns = append(frontendPatterns, pattern)
			}
		}
	}
	if unknownFrontend != "" {
		if len(fe.NativeRoutes) > 0 {
			return nil, fmt.Errorf("stdhttp: native contributions require a route inventory for frontend %q", unknownFrontend)
		}
		if fe.Log != nil {
			fe.Log.Debug("native stubs skipped for frontend without a route inventory", "frontend", unknownFrontend)
		}
		return nil, nil
	}
	mounted := nativeRoutes[:0]
	for _, route := range nativeRoutes {
		parent, delegating := delegatingParent(route, frontendPatterns)
		if delegating {
			// A strict subtree shadows a frontend prefix. A contribution must
			// declare Match so it hands unrelated requests back to the frontend;
			// an inert stub owns the whole subtree and needs none.
			if route.Match == nil && !route.Stub {
				return nil, fmt.Errorf("%w: native route %q (%s) shadows frontend mount %q without a Match predicate",
					ErrRouteConflict, route.ServePattern(), route.Claim.OwnerID, parent)
			}
			route.DelegatePattern = parent
		}
		mountPatterns := hostPatterns
		if !delegating {
			mountPatterns = append(mountPatterns, frontendPatterns...)
		}
		err := nativeMountConflict(reg, route, mountPatterns)
		if err != nil {
			if route.Stub {
				if fe.Log != nil {
					fe.Log.Debug("native stub skipped for existing route", "conflict", err)
				}
				continue
			}
			return nil, err
		}
		mounted = append(mounted, route)
	}
	return mounted, nil
}

// delegatingParent returns the one frontend subtree mount a native route may
// shadow. An equal or broader overlap stays a conflict.
func delegatingParent(route httpcontract.ValidatedNativeRoute, frontendPatterns []string) (string, bool) {
	parent := ""
	for _, pattern := range frontendPatterns {
		if !route.OverlapsMount(pattern) {
			continue
		}
		if !route.DelegatesUnder(pattern) || parent != "" {
			return "", false
		}
		parent = pattern
	}
	return parent, parent != ""
}

func nativeMountConflict(reg *httpcontract.RouteRegistry, route httpcontract.ValidatedNativeRoute, patterns []string) error {
	for _, pattern := range patterns {
		if route.OverlapsMount(pattern) {
			return fmt.Errorf("%w: native route %q (%s) overlaps existing mount %q", ErrRouteConflict, route.ServePattern(), route.Claim.OwnerID, pattern)
		}
	}
	return wrapRouteConflict(reg.Register(route.Claim))
}

// wrapRouteConflict preserves both the sentinel ErrRouteConflict (so existing
// composition callers can errors.Is it) and the owner-aware
// RouteConflictError (so both owners are named) for a canonical route-claims
// collision detected before mounting.
func wrapRouteConflict(err error) error {
	if detail, ok := errors.AsType[httpcontract.RouteConflictError](err); ok {
		return fmt.Errorf("%w: %w", ErrRouteConflict, detail)
	}
	return err
}
