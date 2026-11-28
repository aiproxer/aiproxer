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

// nativeUnsupportedEndpoint is the inert OpenAI-shaped refusal served when no
// Enterprise adapter contributed native routes. It is mounted on the data-plane
// mux only, so no upstream call can reach it through an unsupported path.
func nativeUnsupportedEndpoint(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusNotFound)
	_, _ = io.WriteString(w, nativeUnsupportedEndpointJSON)
}

// validatedNativeRoutes resolves the routes this generation will install. It
// runs before any mux mutation so malformed, admin-plane, and overlapping
// contributions fail the candidate atomically.
func validatedNativeRoutes(fe HTTPFrontendInput) ([]httpcontract.ValidatedNativeRoute, error) {
	routes, err := httpcontract.NativeRoutesForMount(fe.NativeRoutes, http.HandlerFunc(nativeUnsupportedEndpoint))
	if err != nil {
		return nil, fmt.Errorf("stdhttp: native routes: %w", err)
	}
	return routes, nil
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
			mux.HandleFunc(route.ServePattern(), func(w http.ResponseWriter, r *http.Request) {
				if maxBody > 0 && r.Body != nil {
					r.Body = http.MaxBytesReader(w, r.Body, maxBody)
				}
				ctx := bindRoute(r.Context(), fe.HTTPHeaders.RouteSelector(r.Header))
				route.Handler.ServeHTTP(w, r.WithContext(ctx))
			})
		}
		return nil
	})
}
