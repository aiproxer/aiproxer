package stdhttp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/refbackend"
	refchat "github.com/aiproxer/aiproxer/internal/refbackend/openaichat"
	refresponses "github.com/aiproxer/aiproxer/internal/refbackend/openairesponses"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestLegacyResponsesTruncationDegradation(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, backend, truncation, wantWire string
		strict, wantLoss, fallback          bool
		status                              int
	}{
		{name: "native auto", backend: "openai-responses", truncation: "auto", wantWire: `"auto"`, status: http.StatusOK},
		{name: "unsupported auto", backend: "openai-legacy", truncation: "auto", wantLoss: true, status: http.StatusOK},
		{name: "unsupported auto then native fallback", backend: "openai-legacy", truncation: "auto", wantLoss: true, fallback: true, status: http.StatusOK},
		{name: "strict unsupported auto", backend: "openai-legacy", truncation: "auto", strict: true, status: http.StatusBadRequest},
		{name: "strict native auto", backend: "openai-responses", truncation: "auto", wantWire: `"auto"`, strict: true, status: http.StatusOK},
		{name: "unsupported disabled", backend: "openai-legacy", truncation: "disabled", status: http.StatusOK},
		{name: "omitted", backend: "openai-legacy", status: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var provider interface {
				http.Handler
				Requests() []refbackend.Request
			} = refchat.NewHandler(refchat.Config{})
			if tc.backend == "openai-responses" {
				provider = refresponses.NewHandler(refresponses.Config{})
			}
			var upstreamHandler http.Handler = provider
			var native *refresponses.Server
			if tc.fallback {
				provider = refchat.NewHandler(refchat.Config{ForcedHTTPStatus: http.StatusTooManyRequests})
				native = refresponses.NewHandler(refresponses.Config{})
				upstreamMux := http.NewServeMux()
				upstreamMux.Handle("/v1/chat/completions", provider)
				upstreamMux.Handle("/v1/responses", native)
				upstreamHandler = upstreamMux
			}
			upstream := httptest.NewServer(upstreamHandler)
			t.Cleanup(upstream.Close)
			var backendCfg, frontendCfg yaml.Node
			require.NoError(t, yaml.Unmarshal(fmt.Appendf(nil, "base_url: %q\n", upstream.URL+"/v1"), &backendCfg))
			require.NoError(t, yaml.Unmarshal(fmt.Appendf(nil, "strict_truncation: %t\n", tc.strict), &frontendCfg))
			cfg := &config.Config{
				Server:     config.ServerConfig{Address: "127.0.0.1:0"},
				Routing:    config.RoutingConfig{DefaultRoute: "upstream:gpt-4o"},
				Continuity: config.ContinuityConfig{InMemory: true},
				Plugins: config.PluginsConfig{
					Frontends: []config.PluginConfig{{ID: "openai-responses", Enabled: true, Config: frontendCfg}},
					Backends:  []config.PluginConfig{{Kind: tc.backend, ID: "upstream", Enabled: true, Config: backendCfg}},
				},
			}
			if tc.fallback {
				cfg.Routing.DefaultRoute += "|native:gpt-4o"
				cfg.Routing.MaxAttempts = 2
				cfg.Plugins.Backends = append(cfg.Plugins.Backends,
					config.PluginConfig{Kind: "openai-responses", ID: "native", Enabled: true, Config: backendCfg})
			}
			cfg.Observability.Metrics.Enabled = true
			cfg.Observability.Metrics.Path = "/metrics"
			require.NoError(t, config.Validate(cfg))
			reg := testRegistryWithStdBundle(t)
			var logs bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logs, nil))
			candidate := compileTestCandidateWithLogger(t, cfg, reg, logger)
			mux := http.NewServeMux()
			require.NoError(t, MountBundledFrontends(MountBundledFrontendsInput{
				Mux: mux,
				Frontends: HTTPFrontendInput{
					Executor: candidate.Core.Executor, Registry: reg, DefaultRouteSelector: cfg.Routing.DefaultRoute,
					RoutePrefixes: candidate.Frontends.RoutePrefixes, Log: logger, Plugins: cfg.Plugins.Frontends,
				},
			}))

			const input = `"model":"gpt-4o","input":[{"role":"user","content":"fixture history"},{"role":"assistant","content":"fixture reply"},{"role":"user","content":"fixture private prompt"}]`
			body := "{" + input
			if tc.truncation != "" {
				body += fmt.Sprintf(",\"truncation\":%q", tc.truncation)
			}
			request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body+"}"))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, request)
			require.Equal(t, tc.status, response.Code, response.Body.String())

			outgoing := provider.Requests()
			if tc.status == http.StatusBadRequest {
				require.Empty(t, outgoing)
				require.Contains(t, response.Body.String(), "missing required capabilities: opaque_extensions")
				require.Contains(t, response.Body.String(), `"code":"unsupported_parameter"`)
			} else {
				require.Len(t, outgoing, 1)
				var wire map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(outgoing[0].Body, &wire))
				require.Equal(t, tc.wantWire, string(wire["truncation"]))
				for _, text := range []string{"fixture history", "fixture reply", "fixture private prompt"} {
					require.Contains(t, string(outgoing[0].Body), text)
				}
			}

			if tc.fallback {
				requests := native.Requests()
				require.Len(t, requests, 1)
				var wire map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(requests[0].Body, &wire))
				require.JSONEq(t, `"auto"`, string(wire["truncation"]))
			}

			const metricName = "aip_protocol_field_degradations_total"
			var metric string
			if tc.wantLoss {
				require.Equal(t, 1, strings.Count(logs.String(), `"msg":"protocol_field_degraded"`), logs.String())
				for _, field := range []string{`"level":"WARN"`, `"field":"truncation"`, `"protocol":"openai-responses"`, `"reason":"unsupported_field"`, `"policy":"serve"`} {
					require.Contains(t, logs.String(), field)
				}
				require.NotContains(t, logs.String(), "fixture private prompt")
				metric = `# HELP aip_protocol_field_degradations_total Protocol request fields lost during adaptation (bounded field, protocol, reason, and policy).
# TYPE aip_protocol_field_degradations_total counter
aip_protocol_field_degradations_total{field="truncation",policy="serve",protocol="openai-responses",reason="unsupported_field"} 1
`
			} else {
				require.NotContains(t, logs.String(), "protocol_field_degraded")
			}
			require.NotContains(t, logs.String(), "routes without automatic truncation support receive full input")
			require.NoError(t, testutil.GatherAndCompare(candidate.Operations.Metrics.Registry, strings.NewReader(metric), metricName))
		})
	}
}
