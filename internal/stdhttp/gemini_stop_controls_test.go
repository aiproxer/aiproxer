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
	refgemini "github.com/aiproxer/aiproxer/internal/refbackend/gemini"
	refresponses "github.com/aiproxer/aiproxer/internal/refbackend/openairesponses"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestGeminiStopControlsAcrossProtocolPairs(t *testing.T) {
	t.Parallel()

	const stopField = `"stopSequences":[" stop-probe-α ","stop-probe-β"]`
	const model = "gemini-2.5-flash"
	const metric = "aip_protocol_field_degradations_total"
	for _, tc := range []struct {
		name, kind, prefix, stops string
		policy                    config.ProtocolCompatibility
		wantStops                 []any
		wantStatus                int
		wantDegradation           bool
	}{
		{name: "native", kind: "gemini", stops: stopField, policy: config.ProtocolReject, wantStops: []any{" stop-probe-α ", "stop-probe-β"}, wantStatus: http.StatusOK},
		{name: "native empty", kind: "gemini", stops: `"stopSequences":[]`, policy: config.ProtocolReject, wantStops: []any{}, wantStatus: http.StatusOK},
		{name: "native omitted", kind: "gemini", wantStatus: http.StatusOK},
		{name: "unsupported serve", kind: "openai-responses", prefix: "/v1", stops: stopField, wantStatus: http.StatusOK, wantDegradation: true},
		{name: "unsupported strict", kind: "openai-responses", prefix: "/v1", stops: stopField, policy: config.ProtocolReject, wantStatus: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var capture interface {
				http.Handler
				Requests() []refbackend.Request
			} = refgemini.NewHandler(refgemini.Config{})
			upstreamModel := model
			if tc.kind == "openai-responses" {
				upstreamModel = "gpt-5.4-mini"
				capture = refresponses.NewHandler(refresponses.Config{})
			}
			upstream := httptest.NewServer(capture)
			t.Cleanup(upstream.Close)

			var backendCfg yaml.Node
			require.NoError(t, yaml.Unmarshal(fmt.Appendf(nil, "base_url: %q\n", upstream.URL+tc.prefix), &backendCfg))
			cfg := &config.Config{
				Server:     config.ServerConfig{Address: "127.0.0.1:0"},
				Routing:    config.RoutingConfig{DefaultRoute: "upstream:" + upstreamModel, ProtocolCompatibility: tc.policy},
				Continuity: config.ContinuityConfig{InMemory: true},
				Plugins: config.PluginsConfig{
					Frontends: []config.PluginConfig{{ID: "gemini", Enabled: true}},
					Backends:  []config.PluginConfig{{Kind: tc.kind, ID: "upstream", Enabled: true, Config: backendCfg}},
				},
			}
			cfg.Observability.Metrics.Enabled = true
			cfg.Observability.Metrics.Path = "/metrics"
			require.NoError(t, config.Validate(cfg))
			reg := testRegistryWithStdBundle(t)
			var logs bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logs, nil))
			candidate := compileTestCandidateWithLogger(t, cfg, reg, logger)
			require.NotNil(t, candidate.Operations.Metrics)
			mux := http.NewServeMux()
			require.NoError(t, MountBundledFrontends(MountBundledFrontendsInput{
				Mux: mux,
				Frontends: HTTPFrontendInput{
					Executor: candidate.Core.Executor, Registry: reg, DefaultRouteSelector: cfg.Routing.DefaultRoute,
					RoutePrefixes: candidate.Frontends.RoutePrefixes, Log: logger, Plugins: cfg.Plugins.Frontends,
				},
			}))
			body := `{"contents":[{"role":"user","parts":[{"text":"fixture request"}]}],"generationConfig":{` + tc.stops + `}}`
			req := httptest.NewRequest(http.MethodPost, "/v1beta/models/"+model+":generateContent", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			resp := httptest.NewRecorder()
			mux.ServeHTTP(resp, req)
			require.Equal(t, tc.wantStatus, resp.Code, resp.Body.String())

			requests := capture.Requests()
			if tc.wantStatus == http.StatusBadRequest {
				require.Contains(t, resp.Body.String(), "stopSequences")
				require.Empty(t, requests)
			} else {
				require.Len(t, requests, 1)
				var got map[string]any
				require.NoError(t, json.Unmarshal(requests[0].Body, &got))
				generation, _ := got["generationConfig"].(map[string]any)
				if tc.wantStops != nil {
					require.Equal(t, tc.wantStops, generation["stopSequences"])
				} else {
					require.NotContains(t, generation, "stopSequences")
					require.NotContains(t, got, "stop")
					require.NotContains(t, got, "stop_sequences")
				}
			}

			var expectedMetric string
			if tc.wantDegradation {
				log := logs.String()
				require.Equal(t, 1, strings.Count(log, `"msg":"protocol_field_degraded"`), log)
				require.Contains(t, log, `"level":"WARN"`)
				require.Contains(t, log, `"field":"stopSequences"`)
				require.Contains(t, log, `"protocol":"gemini"`)
				require.Contains(t, log, `"reason":"unsupported_field"`)
				require.Contains(t, log, `"policy":"serve"`)
				require.NotContains(t, log, "stop-probe")
				expectedMetric = "# HELP " + metric + " Protocol request fields lost during adaptation (bounded field, protocol, reason, and policy).\n" +
					"# TYPE " + metric + " counter\n" +
					metric + `{field="stopSequences",policy="serve",protocol="gemini",reason="unsupported_field"} 1` + "\n"
			} else {
				require.NotContains(t, logs.String(), "protocol_field_degraded")
			}
			require.NoError(t, testutil.GatherAndCompare(candidate.Operations.Metrics.Registry, strings.NewReader(expectedMetric), metric))
		})
	}
}
