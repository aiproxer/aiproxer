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
	refanthropic "github.com/aiproxer/aiproxer/internal/refbackend/anthropicmessages"
	refchat "github.com/aiproxer/aiproxer/internal/refbackend/openaichat"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestNativeRequestControls(t *testing.T) {
	t.Parallel()
	const chat = `"model":"gpt-4o","messages":[{"role":"user","content":"fixture"}]`
	const messages = `"model":"claude-sonnet-5-5","max_tokens":64,"messages":[{"role":"user","content":"fixture"}]`
	const output = `{"effort":"high","format":{"type":"json_schema","schema":{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"],"additionalProperties":false}}}`
	const optional = `{"type":"object","properties":{"file_path":{"type":"string"},"allow_large":{"type":"boolean"}},"required":["file_path"],"additionalProperties":false}`
	const required = `{"type":"object","properties":{"file_path":{"type":"string"}},"required":["file_path"],"additionalProperties":false}`
	const email = `{"type":"object","properties":{"email":{"type":"string","format":"email"}},"required":["email"],"additionalProperties":false}`
	const uri = `{"type":"object","properties":{"url":{"type":"string","format":"uri"}},"required":["url"],"additionalProperties":false}`
	messagesTool := func(schema string) string {
		return messages + `,"tools":[{"name":"Read","strict":true,"input_schema":` + schema + `}]`
	}
	chatTool := func(schema, strict string) string {
		return `[{"type":"function","function":{"name":"Read","parameters":` + schema + `,"strict":` + strict + `}}]`
	}

	for _, tc := range []struct {
		name, frontend, backend, body          string
		wire                                   map[string]string
		unsupported                            []string
		strict, stream, logprobsModel, refusal bool
	}{
		{name: "Chat omitted", frontend: "openai-legacy", backend: "openai-legacy", body: chat, wire: map[string]string{"logprobs": "", "top_logprobs": ""}},
		{name: "Chat false", logprobsModel: true, frontend: "openai-legacy", backend: "openai-legacy", body: chat + `,"logprobs":false`, wire: map[string]string{"logprobs": "false", "top_logprobs": ""}},
		{name: "Chat exact count", logprobsModel: true, frontend: "openai-legacy", backend: "openai-legacy", body: chat + `,"logprobs":true,"top_logprobs":7`, wire: map[string]string{"logprobs": "true", "top_logprobs": "7"}, stream: true, strict: true},
		{name: "Chat zero count", logprobsModel: true, frontend: "openai-legacy", backend: "openai-legacy", body: chat + `,"logprobs":true,"top_logprobs":0`, wire: map[string]string{"logprobs": "true", "top_logprobs": "0"}},
		{name: "Undeclared compatible Chat model downgrades", frontend: "openai-legacy", backend: "openai-legacy", body: chat + `,"logprobs":true`, wire: map[string]string{"logprobs": ""}, unsupported: []string{"logprobs"}},
		{name: "Undeclared compatible Chat model refuses", frontend: "openai-legacy", backend: "openai-legacy", body: chat + `,"logprobs":true`, unsupported: []string{"logprobs"}, strict: true},
		{name: "Chat refusal probabilities", frontend: "openai-legacy", backend: "openai-legacy", body: chat + `,"logprobs":true`, wire: map[string]string{"logprobs": "true"}, logprobsModel: true, refusal: true},
		{name: "Chat refusal probabilities streaming", frontend: "openai-legacy", backend: "openai-legacy", body: chat + `,"logprobs":true`, wire: map[string]string{"logprobs": "true"}, logprobsModel: true, refusal: true, stream: true},
		{name: "Compatible Messages strict tool", frontend: "anthropic", backend: "openai-legacy", body: messagesTool(required), wire: map[string]string{"tools": chatTool(required, "true")}, strict: true},
		{name: "Messages strict tool downgrades for optional arguments", frontend: "anthropic", backend: "openai-legacy", body: messagesTool(optional), wire: map[string]string{"tools": chatTool(optional, "false")}, unsupported: []string{"tools.strict"}},
		{name: "Messages strict tool refuses before dispatch", frontend: "anthropic", backend: "openai-legacy", body: messagesTool(optional), unsupported: []string{"tools.strict"}, strict: true},
		{name: "Messages email strict tool supported", frontend: "anthropic", backend: "openai-legacy", body: messagesTool(email), wire: map[string]string{"tools": chatTool(email, "true")}, strict: true},
		{name: "Messages URI strict tool downgrades", frontend: "anthropic", backend: "openai-legacy", body: messagesTool(uri), wire: map[string]string{"tools": chatTool(uri, "false")}, unsupported: []string{"tools.strict"}},
		{name: "Messages URI strict tool refuses before dispatch", frontend: "anthropic", backend: "openai-legacy", body: messagesTool(uri), unsupported: []string{"tools.strict"}, strict: true},
		{name: "Chat downgrade", frontend: "openai-legacy", backend: "anthropic", body: chat + `,"logprobs":true,"top_logprobs":7`, wire: map[string]string{"logprobs": "", "top_logprobs": ""}, unsupported: []string{"logprobs", "top_logprobs"}},
		{name: "Chat refusal", frontend: "openai-legacy", backend: "anthropic", body: chat + `,"logprobs":true,"top_logprobs":7`, unsupported: []string{"logprobs", "top_logprobs"}, strict: true},
		{name: "Messages format with effort", frontend: "anthropic", backend: "anthropic", body: messages + `,"output_config":` + output, wire: map[string]string{"output_config": output}},
		{name: "Messages streaming format", frontend: "anthropic", backend: "anthropic", body: messages + `,"output_config":` + output, wire: map[string]string{"output_config": output}, stream: true, strict: true},
		{name: "Messages downgrade", frontend: "anthropic", backend: "openai-legacy", body: messages + `,"output_config":` + output, wire: map[string]string{"output_config": "", "reasoning_effort": `"high"`}, unsupported: []string{"output_config.format"}},
		{name: "Messages refusal", frontend: "anthropic", backend: "openai-legacy", body: messages + `,"output_config":` + output, unsupported: []string{"output_config.format"}, strict: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			probability := `{"content":[{"token":"ok","bytes":[111,107],"logprob":-0.125,"top_logprobs":[{"token":"ok","bytes":[111,107],"logprob":-0.125}]}],"refusal":null}`
			message := `{"role":"assistant","content":"ok"}`
			if tc.refusal {
				probability = `{"content":null,"refusal":[{"token":"declined","bytes":null,"logprob":-0.25,"top_logprobs":[]}]}`
				message = `{"role":"assistant","refusal":"declined"}`
			}
			var provider interface {
				http.Handler
				Requests() []refbackend.Request
			} = refchat.NewHandler(refchat.Config{
				NonStreamJSON: `{"id":"c","object":"chat.completion","model":"gpt-4o","choices":[{"index":0,"message":` + message + `,"finish_reason":"stop","logprobs":` + probability + `}]}`,
				StreamSSE: "data: " + `{"id":"c","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":` + message + `,"finish_reason":null,"logprobs":` + probability + `}]}` +
					"\n\ndata: " + `{"id":"c","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{},"finish_reason":"stop","logprobs":null}]}` + "\n\ndata: [DONE]\n\n",
			})
			if tc.backend == "anthropic" {
				provider = refanthropic.NewHandler(refanthropic.Config{})
			}
			upstream := httptest.NewServer(provider)
			t.Cleanup(upstream.Close)
			baseURL, model := upstream.URL+"/v1", "gpt-4o"
			if tc.backend == "anthropic" {
				baseURL, model = upstream.URL, "claude-sonnet-5-5"
			}
			var backendCfg yaml.Node
			backendYAML := fmt.Sprintf("base_url: %q\n", baseURL)
			if tc.logprobsModel {
				backendYAML += "logprobs_models: [gpt-4o]\n"
			}
			require.NoError(t, yaml.Unmarshal([]byte(backendYAML), &backendCfg))
			cfg := &config.Config{
				Server:     config.ServerConfig{Address: "127.0.0.1:0"},
				Routing:    config.RoutingConfig{DefaultRoute: "upstream:" + model},
				Continuity: config.ContinuityConfig{InMemory: true},
				Plugins: config.PluginsConfig{
					Frontends: []config.PluginConfig{{ID: tc.frontend, Enabled: true}},
					Backends:  []config.PluginConfig{{Kind: tc.backend, ID: "upstream", Enabled: true, Config: backendCfg}},
				},
			}
			if tc.strict {
				cfg.Routing.ProtocolCompatibility = config.ProtocolReject
			}
			require.NoError(t, config.Validate(cfg))
			reg := testRegistryWithStdBundle(t)
			var logs bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logs, nil))
			candidate := compileTestCandidateWithLogger(t, cfg, reg, logger)
			mux := http.NewServeMux()
			require.NoError(t, MountBundledFrontends(MountBundledFrontendsInput{Mux: mux, Frontends: HTTPFrontendInput{
				Executor: candidate.Core.Executor, Registry: reg, DefaultRouteSelector: cfg.Routing.DefaultRoute,
				RoutePrefixes: candidate.Frontends.RoutePrefixes, Log: logger, Plugins: cfg.Plugins.Frontends,
			}}))
			path := "/v1/chat/completions"
			if tc.frontend == "anthropic" {
				path = "/v1/messages"
			}
			body := fmt.Sprintf(`{%s,"stream":%t}`, tc.body, tc.stream)
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Anthropic-Version", "2023-06-01")
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, req)
			requests := provider.Requests()
			if tc.strict && len(tc.unsupported) > 0 {
				require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
				for _, field := range tc.unsupported {
					require.Contains(t, response.Body.String(), field)
				}
				require.Empty(t, requests)
				return
			}
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			if tc.stream {
				terminal := "data: [DONE]"
				if tc.frontend == "anthropic" {
					terminal = "event: message_stop"
				}
				require.Contains(t, response.Body.String(), terminal)
			}
			var probabilities []json.RawMessage
			if tc.stream {
				for line := range strings.SplitSeq(response.Body.String(), "\n") {
					if data, ok := strings.CutPrefix(line, "data: "); ok && data != "[DONE]" && tc.frontend == "openai-legacy" {
						probabilities = append(probabilities, chatResponseLogprobs(t, data)...)
					}
				}
			} else if tc.frontend == "openai-legacy" {
				probabilities = chatResponseLogprobs(t, response.Body.String())
			}
			if tc.wire["logprobs"] == "true" {
				require.Len(t, probabilities, 1)
				require.JSONEq(t, probability, string(probabilities[0]))
				if tc.refusal {
					require.Contains(t, response.Body.String(), `"refusal":"declined"`)
				}
			} else {
				require.Empty(t, probabilities)
			}
			require.Len(t, requests, 1)
			var wire map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(requests[0].Body, &wire))
			for name, expected := range tc.wire {
				if expected == "" {
					require.NotContains(t, wire, name)
				} else {
					require.JSONEq(t, expected, string(wire[name]), name)
				}
			}
			require.Equal(t, len(tc.unsupported), strings.Count(logs.String(), `"msg":"protocol_field_degraded"`), logs.String())
			for _, field := range tc.unsupported {
				require.Contains(t, logs.String(), `"field":"`+field+`"`)
			}
		})
	}
}

func chatResponseLogprobs(t *testing.T, body string) []json.RawMessage {
	t.Helper()
	var response struct {
		Choices []struct {
			Logprobs json.RawMessage `json:"logprobs"`
		} `json:"choices"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &response))
	var values []json.RawMessage
	for _, choice := range response.Choices {
		if len(choice.Logprobs) != 0 && string(choice.Logprobs) != "null" {
			values = append(values, choice.Logprobs)
		}
	}
	return values
}
