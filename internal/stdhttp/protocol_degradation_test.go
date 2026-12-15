package stdhttp

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"

	"github.com/aiproxer/aiproxer/internal/core/config"
	refbackend "github.com/aiproxer/aiproxer/internal/refbackend/openairesponses"
	refclient "github.com/aiproxer/aiproxer/internal/refclient/anthropicmessages"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// The stock Anthropic SDK uses the 2023-06-01 Messages wire contract.
// https://platform.claude.com/docs/en/api/messages/create?version=2023-06-01
// OpenAI's Responses store control requests response retention.
// https://developers.openai.com/api/reference/resources/responses/methods/create
func TestProtocolPairFieldDegradation(t *testing.T) {
	t.Parallel()

	upstreamHandler := refbackend.NewHandler(refbackend.Config{})
	upstream := httptest.NewServer(upstreamHandler)
	t.Cleanup(upstream.Close)

	var backendCfg yaml.Node
	require.NoError(t, yaml.Unmarshal(fmt.Appendf(nil, `base_url: %q
models:
  source: inline
  items:
    - canonical_id: openai/gpt-5.4-mini
      native_id: gpt-5.4-mini
`, upstream.URL+"/v1"), &backendCfg))
	cfg := &config.Config{
		Server:     config.ServerConfig{Address: "127.0.0.1:0"},
		Routing:    config.RoutingConfig{DefaultRoute: "upstream:gpt-5.4-mini"},
		Continuity: config.ContinuityConfig{InMemory: true},
		Plugins: config.PluginsConfig{
			Backends: []config.PluginConfig{{Kind: "openai-responses", ID: "upstream", Enabled: true, Config: backendCfg}},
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
	strictConfig := *cfg
	strictConfig.Routing.ProtocolCompatibility = config.ProtocolReject
	strictCandidate := compileTestCandidate(t, &strictConfig, reg)

	mount := func(executor aipsdk.ExecutorView, strictStore bool) *http.ServeMux {
		var options yaml.Node
		if strictStore {
			require.NoError(t, yaml.Unmarshal([]byte("strict_store: true"), &options))
		}
		mux := http.NewServeMux()
		require.NoError(t, MountBundledFrontends(MountBundledFrontendsInput{
			Mux: mux,
			Frontends: HTTPFrontendInput{
				Executor:             executor,
				Registry:             reg,
				DefaultRouteSelector: cfg.Routing.DefaultRoute,
				RoutePrefixes:        candidate.Frontends.RoutePrefixes,
				Log:                  logger,
				Plugins: []config.PluginConfig{
					{ID: "openai-responses", Enabled: true, Config: options},
					{ID: "anthropic", Enabled: true},
				},
			},
		}))
		return mux
	}

	mux := mount(candidate.Core.Executor, false)
	strictMux := mount(strictCandidate.Core.Executor, true)
	anthropicServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Anthropic-Version"); got != "2023-06-01" {
			t.Errorf("SDK sent Anthropic-Version %q, want the 2023-06-01 wire contract", got)
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(anthropicServer.Close)
	anthropicClient := refclient.New(refclient.Config{
		BaseURL: anthropicServer.URL, APIKey: "fixture-key", HTTPClient: anthropicServer.Client(), DisableSDKRetries: true,
	})
	cases := []struct {
		name, path, body, wantUpstream, field, protocol, reason string
		handler                                                 http.Handler
		status                                                  int
		version, wantError                                      string
	}{
		{
			name: "store degraded", path: "/v1/responses", body: `{"model":"gpt-5.4-mini","input":"fixture private prompt","store":true}`,
			handler: mux, status: http.StatusOK, wantUpstream: `"store":false`,
			field: "store", protocol: "openai-responses", reason: "store_not_retained",
		},
		{
			name: "explicit opt out", path: "/v1/responses", body: `{"model":"gpt-5.4-mini","input":"fixture private prompt","store":false}`,
			handler: mux, status: http.StatusOK, wantUpstream: `"store":false`,
		},
		{
			name: "strict store refusal", path: "/v1/responses", body: `{"model":"gpt-5.4-mini","input":"fixture private prompt","store":true}`,
			handler: strictMux, status: http.StatusBadRequest,
		},
		{
			name: "top k degraded", path: "/v1/messages", wantUpstream: `"model":"gpt-5.4-mini"`,
			field: "top_k", protocol: "anthropic", reason: "unsupported_field",
		},
		{
			name: "top k refused before dispatch", path: "/v1/messages", handler: strictMux, status: http.StatusBadRequest,
			body:      `{"model":"gpt-5.4-mini","max_tokens":64,"messages":[{"role":"user","content":"fixture private prompt"}],"top_k":40}`,
			wantError: "top_k",
		},
		{
			name: "budget approximation logged", path: "/v1/messages", handler: mux, status: http.StatusOK,
			body:         `{"model":"gpt-5.4-mini","max_tokens":2048,"messages":[{"role":"user","content":"fixture private prompt"}],"thinking":{"type":"enabled","budget_tokens":1024}}`,
			wantUpstream: `"reasoning":{"effort":"low"}`, field: "thinking", protocol: "anthropic", reason: "thinking_mapped_to_effort",
		},
		{
			name: "stop degraded", path: "/v1/messages", handler: mux, status: http.StatusOK,
			body:         `{"model":"gpt-5.4-mini","max_tokens":64,"messages":[{"role":"user","content":"fixture private prompt"}],"stop_sequences":["END"]}`,
			wantUpstream: `"model":"gpt-5.4-mini"`, field: "stop_sequences", protocol: "anthropic", reason: "unsupported_field",
		},
		{
			name: "budget approximation refused before dispatch", path: "/v1/messages", handler: strictMux, status: http.StatusBadRequest,
			body:      `{"model":"gpt-5.4-mini","max_tokens":2048,"messages":[{"role":"user","content":"fixture private prompt"}],"thinking":{"type":"enabled","budget_tokens":1024}}`,
			wantError: "thinking",
		},
		{
			name: "disabled thinking exact under strict policy", path: "/v1/messages", handler: strictMux, status: http.StatusOK,
			body:         `{"model":"gpt-5.4-mini","max_tokens":64,"messages":[{"role":"user","content":"fixture private prompt"}],"thinking":{"type":"disabled"}}`,
			wantUpstream: `"reasoning":{"effort":"none"}`,
		},
		{
			name: "stop refused before dispatch", path: "/v1/messages", handler: strictMux, status: http.StatusBadRequest,
			body:      `{"model":"gpt-5.4-mini","max_tokens":64,"messages":[{"role":"user","content":"fixture private prompt"}],"stop_sequences":["END"]}`,
			wantError: "stop_sequences",
		},
		{
			name: "top k rejected under newer version", path: "/v1/messages", handler: mux, status: http.StatusBadRequest,
			body:    `{"model":"gpt-5.4-mini","max_tokens":64,"messages":[{"role":"user","content":"fixture private prompt"}],"top_k":0}`,
			version: "2026-10-21", wantError: "top_k was removed",
		},
		{
			name: "top k is absent", path: "/v1/messages", wantUpstream: `"model":"gpt-5.4-mini"`,
		},
	}
	var expectedEvents int
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			before := len(upstreamHandler.Requests())
			if tc.path == "/v1/messages" && tc.body == "" {
				params := anthropic.MessageNewParams{
					Model: "gpt-5.4-mini", MaxTokens: 64,
					Messages: []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock("fixture private prompt"))},
				}
				if tc.field == "top_k" {
					params.TopK = anthropic.Int(0)
				}
				response, err := anthropicClient.CreateMessage(t.Context(), params)
				require.NoError(t, err)
				require.NotEmpty(t, response.Content)
			} else {
				req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
				req.Header.Set("Content-Type", "application/json")
				if tc.version != "" {
					req.Header.Set("Anthropic-Version", tc.version)
				}
				response := httptest.NewRecorder()
				tc.handler.ServeHTTP(response, req)
				require.Equal(t, tc.status, response.Code, response.Body.String())
				if tc.wantError != "" {
					require.Contains(t, response.Body.String(), tc.wantError)
					require.NotContains(t, response.Body.String(), "fixture private prompt")
				}
			}

			requests := upstreamHandler.Requests()[before:]
			if tc.wantUpstream == "" {
				require.Empty(t, requests)
			} else {
				require.Len(t, requests, 1)
				require.Contains(t, string(requests[0].Body), tc.wantUpstream)
				require.NotContains(t, string(requests[0].Body), `"top_k"`)
				require.NotContains(t, string(requests[0].Body), `"stop_sequences"`)
				require.NotContains(t, string(requests[0].Body), `"thinking"`)
			}

			if tc.field != "" {
				expectedEvents++
			}
			families, err := candidate.Operations.Metrics.Registry.Gather()
			require.NoError(t, err)
			var count float64
			var eventSeriesFound bool
			for _, family := range families {
				if family.GetName() != "aip_protocol_field_degradations_total" {
					continue
				}
				for _, metric := range family.GetMetric() {
					count += metric.GetCounter().GetValue()
					if tc.field == "" {
						continue
					}
					labels := make(map[string]string, len(metric.GetLabel()))
					for _, label := range metric.GetLabel() {
						labels[label.GetName()] = label.GetValue()
					}
					if labels["field"] == tc.field {
						eventSeriesFound = true
						require.Equal(t, map[string]string{"field": tc.field, "protocol": tc.protocol, "reason": tc.reason, "policy": "serve"}, labels)
						require.Equal(t, float64(1), metric.GetCounter().GetValue())
					}
				}
			}
			require.Equal(t, float64(expectedEvents), count, "unexpected protocol degradation metric count")
			if tc.field == "" {
				require.NotContains(t, logs.String(), "protocol_field_degraded")
				return
			}
			require.True(t, eventSeriesFound, "expected a labeled metric series for %s", tc.field)
			log := logs.String()
			require.Equal(t, 1, strings.Count(log, `"msg":"protocol_field_degraded"`))
			require.Contains(t, log, `"field":"`+tc.field+`"`)
			require.Contains(t, log, `"protocol":"`+tc.protocol+`"`)
			require.Contains(t, log, `"reason":"`+tc.reason+`"`)
			require.Contains(t, log, `"policy":"serve"`)
			require.NotContains(t, log, "fixture private prompt")
			require.NotContains(t, log, "budget_tokens")
		})
	}
}
