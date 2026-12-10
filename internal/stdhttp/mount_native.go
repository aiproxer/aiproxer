package stdhttp

import (
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/config"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
)

const nativeUnsupportedEndpointJSON = `{"error":{"message":"Native API is not supported by this build","type":"invalid_request_error","param":null,"code":"unsupported_endpoint"}}` + "\n"

const nativeUnsupportedAnthropicBatchJSON = `{"type":"error","error":{"type":"not_found_error","message":"Native API is not supported by this build"}}` + "\n"

// nativeUnsupportedGeminiJSON is the Google REST envelope the native Gemini
// surface answers with when this build has no Enterprise contribution.
const nativeUnsupportedGeminiJSON = `{"error":{"code":404,"message":"Native API is not supported by this build","status":"NOT_FOUND"}}` + "\n"

// nativeUnsupportedEndpoint serves a protocol-specific refusal for an
// unsupported native route without calling an upstream.
func nativeUnsupportedEndpoint(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusNotFound)
	body := nativeUnsupportedEndpointJSON
	if r.URL != nil && httpcontract.IsNativeGeminiSurfacePath(r.URL.Path) {
		body = nativeUnsupportedGeminiJSON
	} else if strings.HasPrefix(r.URL.Path, httpcontract.NativeAnthropicBatchBasePath) {
		body = nativeUnsupportedAnthropicBatchJSON
	}
	_, _ = io.WriteString(w, body)
}

func nativeHostPatterns(cfg *config.Config, ops HTTPOperationsInput) []string {
	paths := append(config.ConfiguredDataPlanePaths(cfg), openAIModelsPath, terminalDecisionClientPath)
	if cfg.Diagnostics.Enabled && cfg.Diagnostics.HealthPath == "" {
		paths = append(paths, defaultHealthPath)
	}
	if cfg.Observability.Metrics.Enabled && strings.TrimSpace(cfg.Observability.Metrics.Path) == "" {
		paths = append(paths, defaultMetricsPath)
	}
	if ops.ProxyMemory != nil {
		paths = append(paths, proxyMemoryPath)
	}
	patterns := make([]string, 0, 2*len(paths))
	for _, path := range paths {
		patterns = append(patterns, path, path+"/")
	}
	return patterns
}

// mountNativeRoutes installs validated data-plane routes on the shared mux.
// The mux is later wrapped by the standard ingress stack, so contributed
// handlers inherit auth, self-defense, access logging, and recovery.
func mountNativeRoutes(mux *http.ServeMux, routes []httpcontract.ValidatedNativeRoute, fe HTTPFrontendInput) error {
	bindRoute := httpcontract.NativeRouteBinder(fe.RoutePrefixes, fe.DefaultRouteSelector)
	return callMount(func() error {
		for _, route := range routes {
			maxBody := route.MaxBody
			if maxBody <= 0 {
				maxBody = fe.MaxRequestBodyBytes
			}
			var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if maxBody > 0 && r.Body != nil {
					r.Body = http.MaxBytesReader(w, r.Body, maxBody)
				}
				ctx := bindRoute(r.Context(), fe.HTTPHeaders.RouteSelector(r.Header))
				route.Handler.ServeHTTP(w, r.WithContext(ctx))
			})
			delegate := http.NotFoundHandler()
			if route.DelegatePattern != "" {
				var err error
				delegate, err = resolveFrontendHandler(mux, route.DelegatePattern)
				if err != nil {
					return err
				}
			}
			if route.Match != nil {
				handler = dispatchNativeOrFrontend(route.Match, handler, delegate)
			} else if httpcontract.IsControlRoute(route.Handler, nil) {
				handler = httpcontract.ControlRoute(handler)
			}
			mux.Handle(route.ServePattern(), handler)
		}
		return nil
	})
}

// resolveFrontendHandler returns the handler the mux already mounted for the
// frontend prefix a native route shadows. It runs before any native route is
// registered, so the lookup can only see the frontend.
func resolveFrontendHandler(mux *http.ServeMux, pattern string) (http.Handler, error) {
	method, mount := "", pattern
	if i := strings.IndexAny(pattern, " \t"); i >= 0 {
		method, mount = pattern[:i], strings.TrimLeft(pattern[i:], " \t")
	}
	if method == "" {
		method = http.MethodGet
	}
	probe, err := http.NewRequest(method, mount, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: native delegation target %q: %w", ErrRouteConflict, pattern, err)
	}
	handler, matched := mux.Handler(probe)
	if handler == nil || matched != mount {
		return nil, fmt.Errorf("%w: native delegation target %q is not mounted", ErrRouteConflict, pattern)
	}
	return handler, nil
}

// dispatchNativeOrFrontend composes the native predicate with its frontend
// delegate (or not-found handler). An unmatched request reaches it untouched.
func dispatchNativeOrFrontend(match func(*http.Request) bool, native, frontend http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if match(r) {
			native.ServeHTTP(w, r)
			return
		}
		frontend.ServeHTTP(w, r)
	})
}
