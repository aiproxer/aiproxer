package contract

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strings"
)

// NativeRouteClaimKind is the route-claim kind used by all contributed native
// data-plane routes. Owners remain distinct per adapter.
const NativeRouteClaimKind RouteKind = "native"

// NativeRouteOwnerOSS owns the inert native-error stubs served when no
// Enterprise adapter contributed data-plane routes.
const NativeRouteOwnerOSS = "native-batch-oss"

// NativeRoute is one cycle-neutral data-plane route contribution. Handler runs
// inside the standard auth/self-defense/access-log stack, with the authenticated
// principal in the request context. MaxBody <= 0 uses the data-plane default.
type NativeRoute struct {
	Method  string
	Pattern string
	OwnerID string
	MaxBody int64
	Handler http.Handler
}

// ValidatedNativeRoute holds the exact ServeMux registration and its pre-mount claim.
type ValidatedNativeRoute struct {
	Method  string
	Pattern string
	Claim   RouteClaim
	Handler http.Handler
	MaxBody int64
}

// ServePattern is the exact pattern registered on the serving ServeMux.
func (r ValidatedNativeRoute) ServePattern() string { return r.Method + " " + r.Pattern }

func (r NativeRoute) validated() (ValidatedNativeRoute, error) {
	method, err := NormalizeMethod(r.Method)
	if err != nil {
		return ValidatedNativeRoute{}, fmt.Errorf("native route: %w", err)
	}
	pattern := strings.TrimSpace(r.Pattern)
	claim, err := (RouteClaim{OwnerID: r.OwnerID, Method: method, Path: pattern, Kind: NativeRouteClaimKind}).NormalizedClaim()
	if err != nil {
		return ValidatedNativeRoute{}, fmt.Errorf("native route: %w", err)
	}
	if claim.Path == "/admin" || strings.HasPrefix(claim.Path, "/admin/") {
		return ValidatedNativeRoute{}, fmt.Errorf("native route: %s %s is on the admin plane", method, claim.Path)
	}
	if r.MaxBody < 0 {
		return ValidatedNativeRoute{}, fmt.Errorf("native route: negative MaxBody")
	}
	if isNilNativeHandler(r.Handler) {
		return ValidatedNativeRoute{}, fmt.Errorf("native route: %s %s has a nil handler", method, pattern)
	}
	if err := validateNativeServeMuxPattern(method + " " + pattern); err != nil {
		return ValidatedNativeRoute{}, fmt.Errorf("native route: %s %s: %w", method, pattern, err)
	}
	return ValidatedNativeRoute{
		Method: method, Pattern: pattern, Claim: claim, Handler: r.Handler, MaxBody: r.MaxBody,
	}, nil
}

// ValidateNativeRoutes normalizes and validates every route without touching a
// serving mux. Different owners cannot claim overlapping request space.
func ValidateNativeRoutes(routes []NativeRoute) ([]ValidatedNativeRoute, error) {
	out := make([]ValidatedNativeRoute, 0, len(routes))
	registry := NewRouteRegistry()
	probe := http.NewServeMux()
	for i, route := range routes {
		validated, err := route.validated()
		if err != nil {
			return nil, fmt.Errorf("native_routes[%d]: %w", i, err)
		}
		if err := registry.Register(validated.Claim); err != nil {
			if _, ok := errors.AsType[RouteConflictError](err); ok {
				return nil, fmt.Errorf("native_routes[%d]: %w: %w", i, ErrRouteConflict, err)
			}
			return nil, fmt.Errorf("native_routes[%d]: %w", i, err)
		}
		for _, prior := range out {
			if prior.Claim.OwnerID == validated.Claim.OwnerID {
				continue
			}
			if validated.OverlapsMount(prior.ServePattern()) || prior.OverlapsMount(validated.ServePattern()) {
				return nil, fmt.Errorf("native_routes[%d]: %w: %q (%s) overlaps %q (%s)", i, ErrRouteConflict,
					validated.ServePattern(), validated.Claim.OwnerID, prior.ServePattern(), prior.Claim.OwnerID)
			}
		}
		if err := registerNativeProbe(probe, validated.ServePattern()); err != nil {
			return nil, fmt.Errorf("native_routes[%d]: %w", i, err)
		}
		out = append(out, validated)
	}
	return out, nil
}

// NativeRoutesForMount returns the exact registrations to install on the
// serving mux. With no contribution it returns the inert OpenAI-stub routes.
func NativeRoutesForMount(routes []NativeRoute, stub http.Handler) ([]ValidatedNativeRoute, error) {
	if len(routes) == 0 {
		return ValidateNativeRoutes(NativeStubRoutes(stub))
	}
	return ValidateNativeRoutes(routes)
}

// validateNativeServeMuxPattern checks one pattern in isolation.
func validateNativeServeMuxPattern(pattern string) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("invalid ServeMux pattern: %v", recovered)
		}
	}()
	http.NewServeMux().Handle(pattern, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	return nil
}

// OverlapsMount reports whether an established ServeMux pattern owns any
// request the native route would match, regardless of ServeMux precedence.
func (r ValidatedNativeRoute) OverlapsMount(pattern string) bool {
	method, mount := "", pattern
	if i := strings.IndexAny(pattern, " \t"); i >= 0 {
		method, mount = pattern[:i], strings.TrimLeft(pattern[i:], " \t")
	}
	matchesHead := method == http.MethodHead && r.Method == http.MethodGet
	if method != "" && method != r.Method && !matchesHead {
		return false
	}
	// Native registrations are hostless, so an existing host qualifier can't
	// make their request sets disjoint.
	i := strings.IndexByte(mount, '/')
	if i < 0 {
		return false
	}
	mount = mount[i:]
	if nativePathsIntersect(r.Pattern, mount) {
		return true
	}
	// A subtree also owns its trailing-slash redirect at the bare root.
	i = strings.LastIndexByte(mount, '/')
	if subtreeSegment(mount[i+1:]) {
		return nativePathsIntersect(r.Pattern, mount[:i])
	}
	return false
}

func nativePathsIntersect(a, b string) bool {
	for a != "" && b != "" {
		x, _, _ := strings.Cut(a[1:], "/")
		y, _, _ := strings.Cut(b[1:], "/")
		a, b = a[1+len(x):], b[1+len(y):]
		if subtreeSegment(x) || subtreeSegment(y) {
			return true
		}
		if x == "{$}" || y == "{$}" {
			return x == y
		}
		if strings.HasPrefix(x, "{") || strings.HasPrefix(y, "{") {
			continue
		}
		if unescapeRouteSegment(x) != unescapeRouteSegment(y) {
			return false
		}
	}
	return a == b
}

func subtreeSegment(segment string) bool {
	return segment == "" || strings.HasPrefix(segment, "{") && strings.HasSuffix(segment, "...}")
}

func unescapeRouteSegment(segment string) string {
	if decoded, err := url.PathUnescape(segment); err == nil {
		return decoded
	}
	return segment
}

// registerNativeProbe checks one exact registration against all patterns
// accepted so far. A shared scratch mux catches duplicate same-owner, equivalent
// wildcard and ambiguous intersections that the claim registry permits.
func registerNativeProbe(mux *http.ServeMux, pattern string) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("native route pattern %q: %v", pattern, recovered)
		}
	}()
	mux.Handle(pattern, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	return nil
}

func isNilNativeHandler(handler http.Handler) bool {
	if handler == nil {
		return true
	}
	v := reflect.ValueOf(handler)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}

// CloneNativeRoutes snapshots a caller-owned slice; handlers are borrowed and
// must remain usable for the host lifetime.
func CloneNativeRoutes(in []NativeRoute) []NativeRoute {
	return append([]NativeRoute(nil), in...)
}

// NativeStubRoutes declares the inert OpenAI Files/Batch surface served when
// no Enterprise adapter contributes routes.
func NativeStubRoutes(handler http.Handler) []NativeRoute {
	stub := func(method, pattern string) NativeRoute {
		return NativeRoute{Method: method, Pattern: pattern, OwnerID: NativeRouteOwnerOSS, Handler: handler}
	}
	return []NativeRoute{
		stub(http.MethodGet, "/v1/files"),
		stub(http.MethodPost, "/v1/files"),
		stub(http.MethodGet, "/v1/files/"),
		stub(http.MethodDelete, "/v1/files/"),
		stub(http.MethodGet, "/v1/batches"),
		stub(http.MethodPost, "/v1/batches"),
		stub(http.MethodGet, "/v1/batches/"),
		stub(http.MethodPost, "/v1/batches/"),
	}
}
