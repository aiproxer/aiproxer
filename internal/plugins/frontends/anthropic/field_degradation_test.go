package anthropic_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/infra/metrics"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/anthropic"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

type fieldDegradationExecutor struct {
	cacheControlContextExecutor
	diag.ProtocolDegradationObserver
}

func TestMount_ReportsServedFrontendFieldDegradations(t *testing.T) {
	t.Parallel()
	const controls = `{
		"model":"claude-opus-5-5","max_tokens":64,
		"output_config":{"effort":"high","format":{"type":"json_schema","schema":{
			"type":"object","properties":{"private_schema_key":{"type":"string"}},
			"required":["private_schema_key"],"additionalProperties":false
		}}},
		"messages":[
			{"role":"user","content":"first question"},
			{"role":"system","content":[{"type":"text","text":"private_carrier_text"}],"clear_at":"next_user_message"},
			{"role":"assistant","content":"first answer"},
			{"role":"user","content":"second question"},
			{"role":"system","content":"another instruction","output_config":{"effort":"medium"}},
			{"role":"assistant","content":"second answer"},
			{"role":"system","content":[],"output_config":{"effort":"low"}}
		]
	}`
	const cache = `{
		"model":"claude-opus-5-5","max_tokens":64,
		"messages":[{"role":"user","content":[
			{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGP4z8AAAAMBAQDJ/pLvAAAAAElFTkSuQmCC"},"cache_control":{"type":"ephemeral"}},
			{"type":"text","text":"private_cache_text","cache_control":{"type":"ephemeral"}}
		]}]
	}`
	const validNested = `{"type":"text","text":"private_tool_result","cache_control":{"type":"ephemeral"}}`
	const ambiguousNested = `{"type":"text","text":"result","cache_control":7,"cache_control":{"type":"ephemeral"}}`
	nestedCache := func(blocks string) string {
		return `{
			"model":"claude-opus-5-5","max_tokens":64,
			"tools":[{"name":"lookup","input_schema":{"type":"object"}}],
			"messages":[
				{"role":"user","content":"look up the answer"},
				{"role":"assistant","content":[{"type":"tool_use","id":"toolu_fixture","name":"lookup","input":{}}]},
				{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_fixture","content":[` + blocks + `]}]}
			]
		}`
	}
	const noLoss = `{
		"model":"claude-opus-5-5","max_tokens":64,
		"output_config":{"format":null,"effort":"high","private_unknown_name":"secret"},
		"messages":[
			{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGP4z8AAAAMBAQDJ/pLvAAAAAElFTkSuQmCC"},"cache_control":7}]},
			{"role":"system","content":"persistent context","clear_at":"never"},
			{"role":"assistant","content":"answer"},
			{"role":"system","content":[],"output_config":{}},
			{"role":"system","content":[],"output_config":{"effort":"private_invalid_effort"}}
		]
	}`
	for _, tc := range []struct {
		name, input, policy string
		wantFields          map[string]string
		wantStatus          int
		wantEffort          string
		wantHistory         []aipapi.Role
		wantAnchors         bool
		wantLegacyClass     string
	}{
		{
			name: "serve controls", input: controls, wantStatus: http.StatusOK,
			wantEffort: "high",
			wantFields: map[string]string{
				"output_config.format":          "unsupported_field",
				"messages.output_config.effort": "unsupported_field",
				"messages.clear_at":             "unsupported_field",
			},
			wantHistory: []aipapi.Role{aipapi.RoleUser, aipapi.RoleSystem, aipapi.RoleAssistant, aipapi.RoleUser, aipapi.RoleSystem, aipapi.RoleAssistant},
		},
		{
			name: "serve unsupported breakpoint", input: cache, wantStatus: http.StatusOK,
			wantFields:  map[string]string{"cache_control": "cache_breakpoint_unsupported_placement"},
			wantHistory: []aipapi.Role{aipapi.RoleUser}, wantAnchors: true,
		},
		{
			name: "serve nested tool result breakpoint", input: nestedCache(validNested), wantStatus: http.StatusOK,
			wantFields:  map[string]string{"cache_control": "cache_breakpoint_unsupported_placement"},
			wantHistory: []aipapi.Role{aipapi.RoleUser, aipapi.RoleAssistant, aipapi.RoleUser},
		},
		{
			name:       "invalid clear_at on image",
			input:      `{"model":"claude-opus-5-5","max_tokens":64,"messages":[{"role":"user","content":"a"},{"role":"system","content":[{"type":"image","source":{"type":"url","url":"https://example.com/fixture.png"}}],"clear_at":"next_user_message"}]}`,
			wantStatus: http.StatusOK, wantHistory: []aipapi.Role{aipapi.RoleUser, aipapi.RoleSystem},
			wantLegacyClass: "content_system_fields_not_forwarded",
		},
		{
			name:       "invalid clear_at with output config",
			input:      `{"model":"claude-opus-5-5","max_tokens":64,"messages":[{"role":"user","content":"a"},{"role":"system","content":"text","clear_at":"next_user_message","output_config":{"effort":"medium"}}]}`,
			wantStatus: http.StatusOK, wantHistory: []aipapi.Role{aipapi.RoleUser, aipapi.RoleSystem},
			wantLegacyClass: "content_system_fields_not_forwarded",
		},
		{
			name: "invalid clear_at with cache marker",
			input: `{"model":"claude-opus-5-5","max_tokens":64,"messages":[
                {"role":"user","content":"a"},
                {"role":"system","content":[{"type":"text","text":"text","cache_control":{"type":"ephemeral"}}],"clear_at":"next_user_message"}
            ]}`,
			wantStatus: http.StatusOK, wantHistory: []aipapi.Role{aipapi.RoleUser, aipapi.RoleSystem}, wantAnchors: true,
			wantLegacyClass: "content_system_fields_not_forwarded",
		},
		{
			name: "ambiguous nested cache field", input: nestedCache(ambiguousNested),
			wantStatus: http.StatusOK, wantHistory: []aipapi.Role{aipapi.RoleUser, aipapi.RoleAssistant, aipapi.RoleUser},
			wantLegacyClass: "message_content",
		},
		{
			name:       "malformed nested text",
			input:      nestedCache(`{"type":"text","text":7,"cache_control":{"type":"ephemeral"}}`),
			wantStatus: http.StatusOK, wantHistory: []aipapi.Role{aipapi.RoleUser, aipapi.RoleAssistant, aipapi.RoleUser},
			wantLegacyClass: "message_content",
		},
		{
			name: "valid nested sibling after ambiguous marker", input: nestedCache(ambiguousNested + "," + validNested),
			wantFields: map[string]string{"cache_control": "cache_breakpoint_unsupported_placement"},
			wantStatus: http.StatusOK, wantHistory: []aipapi.Role{aipapi.RoleUser, aipapi.RoleAssistant, aipapi.RoleUser},
		},
		{
			name: "strict ambiguous breakpoint", input: nestedCache(ambiguousNested),
			policy: "cache_control_policy: reject", wantStatus: http.StatusBadRequest,
		},
		{
			name:       "partial siblings keep valid format and effort",
			input:      `{"model":"claude-opus-5-5","max_tokens":64,"output_config":{"effort":7,"format":{"type":"json_schema","schema":{"type":"object"}},"unknown":false},"messages":[{"role":"user","content":"a"},{"role":"system","content":"text","output_config":{"effort":"medium","format":{"type":"json_schema","schema":{"type":"object"}}}}]}`,
			wantStatus: http.StatusOK, wantHistory: []aipapi.Role{aipapi.RoleUser, aipapi.RoleSystem},
			wantFields: map[string]string{"output_config.format": "unsupported_field", "messages.output_config.effort": "unsupported_field"},
		},
		{
			name:       "wrong format member case",
			input:      `{"model":"claude-opus-5-5","max_tokens":64,"output_config":{"format":{"TYPE":"json_schema","SCHEMA":{"type":"object"}}},"messages":[{"role":"user","content":"a"}]}`,
			wantStatus: http.StatusOK, wantHistory: []aipapi.Role{aipapi.RoleUser},
			wantLegacyClass: "request_output_config_fields_not_forwarded",
		},
		{name: "strict controls", input: controls, policy: "per_message_controls: reject", wantStatus: http.StatusBadRequest},
		{name: "strict empty carrier", input: controls, policy: "empty_system_messages: reject", wantStatus: http.StatusBadRequest},
		{name: "strict breakpoint", input: cache, policy: "cache_control_policy: reject", wantStatus: http.StatusBadRequest},
		{
			name: "no known semantic loss", input: noLoss, wantStatus: http.StatusOK, wantEffort: "high",
			wantHistory: []aipapi.Role{aipapi.RoleUser, aipapi.RoleSystem, aipapi.RoleAssistant},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reg := prometheus.NewRegistry()
			sink := metrics.NewExecutorPromSink(metrics.RegisterExecutorProm(reg))
			observer, ok := sink.(diag.ProtocolDegradationObserver)
			require.True(t, ok)
			exec := &fieldDegradationExecutor{ProtocolDegradationObserver: observer}
			var logs bytes.Buffer
			var cfg yaml.Node
			if tc.policy != "" {
				require.NoError(t, yaml.Unmarshal([]byte(tc.policy), &cfg))
			}
			mux := http.NewServeMux()
			require.NoError(t, anthropic.Mount(mux, aipsdk.FrontendMountOptions{
				Exec: exec, DefaultRoute: "stub:claude-opus-5-5", PluginCfg: cfg,
				Log: slog.New(slog.NewTextHandler(&logs, nil)),
			}))
			mux.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))

			for range 2 {
				req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(tc.input))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("anthropic-version", "2023-06-01")
				req.Header.Set("anthropic-beta", "mid-conversation-output-config-2026-07-01,mid-conversation-system-clear-at-2026-08-21")
				resp := httptest.NewRecorder()
				mux.ServeHTTP(resp, req)
				require.Equal(t, tc.wantStatus, resp.Code, resp.Body.String())
			}
			require.Equal(t, tc.wantStatus == http.StatusOK, exec.called)
			if exec.called {
				require.Equal(t, tc.wantEffort, exec.call.Options.ReasoningEffort)
				roles := make([]aipapi.Role, 0, len(exec.call.Messages))
				for _, msg := range exec.call.Messages {
					roles = append(roles, msg.Role)
				}
				require.Equal(t, tc.wantHistory, roles)
				anchors, present, err := exec.call.OrderedCacheBreakpoints()
				require.NoError(t, err)
				require.Equal(t, tc.wantAnchors, present)
				if tc.wantAnchors {
					require.Len(t, anchors, 1)
				}
				wireProjection, err := json.Marshal(exec.call)
				require.NoError(t, err)
				require.NotContains(t, string(wireProjection), "private_schema_key")
				require.NotContains(t, string(wireProjection), "next_user_message")
			}

			if tc.wantLegacyClass != "" {
				assert.Equal(t, 1, strings.Count(logs.String(), " class="+tc.wantLegacyClass+" "))
			}
			records := 0
			for line := range strings.SplitSeq(logs.String(), "\n") {
				if !strings.Contains(line, "msg=protocol_field_degraded") {
					continue
				}
				records++
				field := fieldValue(line, "field")
				require.Equal(t, "WARN", fieldValue(line, "level"))
				require.Equal(t, "anthropic", fieldValue(line, "protocol"))
				require.Equal(t, "serve", fieldValue(line, "policy"))
				assert.Contains(t, tc.wantFields, field)
				assert.Equal(t, tc.wantFields[field], fieldValue(line, "reason"))
				require.NotContains(t, line, "private_")
			}
			assert.Equal(t, 2*len(tc.wantFields), records, logs.String())
			scrape := httptest.NewRecorder()
			mux.ServeHTTP(scrape, httptest.NewRequest(http.MethodGet, "/metrics", nil))
			require.Equal(t, http.StatusOK, scrape.Code)
			const metric = "aip_protocol_field_degradations_total"
			for field, reason := range tc.wantFields {
				want := fmt.Sprintf(`%s{field=%q,policy="serve",protocol="anthropic",reason=%q} 2`+"\n", metric, field, reason)
				assert.Contains(t, scrape.Body.String(), want)
			}
			require.Equal(t, len(tc.wantFields), strings.Count(scrape.Body.String(), "\n"+metric+"{"))
		})
	}
}
