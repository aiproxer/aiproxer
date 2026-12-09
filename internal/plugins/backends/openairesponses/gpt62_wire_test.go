package openairesponses_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/execctx"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	chatbackend "github.com/aiproxer/aiproxer/internal/plugins/backends/openailegacy"
	responsesbackend "github.com/aiproxer/aiproxer/internal/plugins/backends/openairesponses"
	chatfrontend "github.com/aiproxer/aiproxer/internal/plugins/frontends/openailegacy"
	responsesfrontend "github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

type gpt62Transport func(*http.Request) (*http.Response, error)

func (f gpt62Transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestGPT62OfficialWire(t *testing.T) {
	for _, model := range []string{"gpt-6.2-astra", "gpt-6.2-sol"} {
		t.Run(model, func(t *testing.T) {
			testGPT62WireCases(t, model)
		})
	}
}

func testGPT62WireCases(t *testing.T, model string) {
	const tool = `{"type":"function","name":"lookup","parameters":{"type":"object"}}`
	const chatTool = `{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}`
	for _, tc := range []struct {
		name, extras, reject string
		chatIn, chatOut      bool
		want                 map[string]string
	}{
		{name: "responses plain"},
		{name: "chat plain", chatIn: true, chatOut: true},
		{name: "chat legacy cap", chatIn: true, chatOut: true, extras: `,"max_tokens":64`, want: map[string]string{"max_completion_tokens": "64"}},
		{name: "chat native cap", chatIn: true, chatOut: true, extras: `,"max_completion_tokens":64`, want: map[string]string{"max_completion_tokens": "64"}},
		{name: "translated native cap", chatIn: true, extras: `,"max_completion_tokens":64`, want: map[string]string{"max_output_tokens": "64"}},
		{name: "responses tools", extras: `,"tools":[` + tool + `]`, want: map[string]string{"tools.0.name": `"lookup"`}},
		{name: "translated tools", chatIn: true, extras: `,"tools":[` + chatTool + `]`, want: map[string]string{"tools.0.name": `"lookup"`}},
		{name: "chat tools", chatIn: true, chatOut: true, extras: `,"tools":[` + chatTool + `]`, reject: "tools"},
		{name: "responses temperature", extras: `,"temperature":0`, reject: "temperature"},
		{name: "chat top_p", chatIn: true, chatOut: true, extras: `,"top_p":1`, reject: "top_p"},
		{name: "responses logprobs", extras: `,"top_logprobs":0`, reject: "top_logprobs"},
		{name: "chat logprobs", chatIn: true, chatOut: true, extras: `,"logprobs":false`, reject: "logprobs"},
		{name: "translated logprobs", chatIn: true, extras: `,"logprobs":true`, reject: "logprobs"},
		{name: "chat top_logprobs", chatIn: true, chatOut: true, extras: `,"top_logprobs":1`, reject: "top_logprobs"},
		{name: "responses include", extras: `,"include":["message.output_text.logprobs"]`, reject: "message.output_text.logprobs"},
		{name: "responses none", extras: `,"reasoning":{"effort":"none"}`, reject: "reasoning.effort"},
		{name: "chat minimal", chatIn: true, chatOut: true, extras: `,"reasoning_effort":"minimal"`, reject: "reasoning_effort"},
		{name: "responses effort", extras: `,"reasoning":{"effort":"high"}`, want: map[string]string{"reasoning.effort": `"high"`}},
		{name: "responses flex", extras: `,"service_tier":"flex"`, reject: "service_tier"},
		{name: "chat flex", chatIn: true, chatOut: true, extras: `,"service_tier":"flex"`, reject: "service_tier"},
		{name: "responses fast", extras: `,"service_tier":"fast"`, want: map[string]string{"service_tier": `"fast"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := decodeGPT62Call(t, tc.chatIn, tc.extras)
			sends := 0
			client := &http.Client{Transport: gpt62Transport(func(req *http.Request) (*http.Response, error) {
				sends++
				body, err := io.ReadAll(req.Body)
				require.NoError(t, err)
				checkGPT62Body(t, body, model, tc.want)
				path, output := "/v1/responses", `{"id":"resp_test","status":"completed","output":[]}`
				if tc.chatOut {
					path, output = "/v1/chat/completions", `{"id":"chat_test","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`
				}
				require.Equal(t, path, req.URL.Path)
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(output))}, nil
			})}
			candidate := routing.AttemptCandidate{Primary: routing.Primary{Model: model}}
			open := responsesbackend.New(responsesbackend.Config{BaseURL: responsesbackend.DefaultBaseURL, APIKey: "fixture", HTTPClient: client}).Open
			if tc.chatOut {
				open = chatbackend.New(chatbackend.Config{BaseURL: chatbackend.DefaultBaseURL, APIKey: "fixture", HTTPClient: client}).Open
			}
			stream, err := open(context.Background(), call, candidate)
			if tc.reject != "" {
				require.ErrorIs(t, err, aipapi.ErrCapabilityReject)
				require.ErrorContains(t, err, tc.reject)
				require.True(t, aipapi.IsRecoverablePreOutput(err))
				require.Zero(t, sends)
				return
			}
			require.NoError(t, err)
			defer func() { require.NoError(t, stream.Close()) }()
			require.Equal(t, 1, sends)
		})
	}
}

func TestGPT62ChatSourceLogprobsRejectedBeforeProjection(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ extras, field string }{
		{`,"logprobs":false`, "logprobs"},
		{`,"top_logprobs":0`, "top_logprobs"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			t.Parallel()
			client := &http.Client{Transport: gpt62Transport(func(*http.Request) (*http.Response, error) {
				t.Error("incompatible logprobs reached the provider")
				return nil, aipapi.ErrCapabilityReject
			})}
			backend := responsesbackend.New(responsesbackend.Config{
				BaseURL: responsesbackend.DefaultBaseURL, APIKey: "fixture", HTTPClient: client,
			})
			ex := runtime.TestExecutor()
			store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
			require.NoError(t, err)
			ex.Store = store
			ex.Bus = hooks.New(hooks.Config{})
			ex.Rand = routing.NewSeededRng(1)
			ex.ProtocolCompatibility = config.ProtocolDegrade
			ex.Backends = map[string]execbackend.Backend{"target": backend}
			call := decodeGPT62Call(t, true, tc.extras)
			call.Route.Selector = "target:gpt-6.2-astra"
			ctx := execctx.WithDetachedSession(t.Context(), execctx.DetachedSession{})
			stream, err := ex.Execute(ctx, &call)
			if stream != nil {
				require.NoError(t, stream.Close())
			}
			require.ErrorIs(t, err, aipapi.ErrCapabilityReject)
			require.ErrorContains(t, err, "official OpenAI GPT-6.2 does not support the requested "+tc.field)
		})
	}
}

func TestChatLegacyCapUnchangedOutsideOfficialGPT62(t *testing.T) {
	for _, tc := range []struct{ name, model, base string }{
		{"official older model", "gpt-4o", chatbackend.DefaultBaseURL},
		{"custom endpoint", "gpt-6.2-astra", "https://fixture.invalid/v1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := decodeGPT62Call(t, true, `,"max_tokens":64`)
			sends := 0
			be := chatbackend.New(chatbackend.Config{
				BaseURL: tc.base, APIKey: "fixture",
				HTTPClient: &http.Client{Transport: gpt62Transport(func(req *http.Request) (*http.Response, error) {
					sends++
					var body map[string]json.RawMessage
					require.NoError(t, json.NewDecoder(req.Body).Decode(&body))
					require.JSONEq(t, "64", string(body["max_tokens"]))
					require.NotContains(t, body, "max_completion_tokens")
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"id":"chat_test","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))}, nil
				})},
			})
			stream, err := be.Open(context.Background(), call, routing.AttemptCandidate{Primary: routing.Primary{Model: tc.model}})
			require.NoError(t, err)
			require.NoError(t, stream.Close())
			require.Equal(t, 1, sends)
		})
	}
}

func TestLogprobPresenceIsNotAGenericProtocolRequirement(t *testing.T) {
	call := decodeGPT62Call(t, true, `,"logprobs":true,"top_logprobs":1`)
	requirements := aipapi.DeriveProtocolRequirements(call)
	require.Empty(t, requirements.ExtensionTypes)
	require.NotContains(t, requirements.Capabilities, aipapi.CapabilityOpaqueExtensions)
}

func TestGPT62ChatDoesNotSendLegacyCapForConfiguredProfile(t *testing.T) {
	call := decodeGPT62Call(t, true, `,"max_completion_tokens":64`)
	be := chatbackend.New(chatbackend.Config{
		BaseURL: chatbackend.DefaultBaseURL,
		APIKey:  "fixture",
		FinancialProfile: &chatbackend.FinancialProfile{
			ID:                      chatbackend.FinancialProfileOpenAIChatTextFS1,
			InputCeilingSource:      chatbackend.FinancialInputCeilingProviderContext,
			InputCeilingTokens:      4096,
			CatalogOutputTokens:     8000,
			OutputCapEnforced:       true,
			OutputIncludesReasoning: false,
		},
		HTTPClient: &http.Client{Transport: gpt62Transport(func(*http.Request) (*http.Response, error) {
			t.Fatal("incompatible output-cap profile must not send")
			return nil, nil
		})},
	})
	_, err := be.Open(context.Background(), call, routing.AttemptCandidate{Primary: routing.Primary{Model: "gpt-6.2-astra"}})
	require.ErrorIs(t, err, aipapi.ErrCapabilityReject)
}

func decodeGPT62Call(t *testing.T, chat bool, extras string) aipapi.Call {
	t.Helper()
	var call *aipapi.Call
	if chat {
		d, err := chatfrontend.DecodeChatRequest([]byte(`{"model":"alias","messages":[{"role":"user","content":"hi"}]`+extras+`}`), chatfrontend.DecodeOptions{RouteSelector: "fixture:alias"})
		require.NoError(t, err)
		call = d.Call
	} else {
		d, err := responsesfrontend.DecodeCreateRequest([]byte(`{"model":"alias","input":"hi"`+extras+`}`), responsesfrontend.DecodeOptions{RouteSelector: "fixture:alias"})
		require.NoError(t, err)
		call = d.Call
	}
	call.Invocation.TransportMode = aipapi.TransportModeNonStreaming
	return *call
}

func checkGPT62Body(t *testing.T, body []byte, model string, want map[string]string) {
	t.Helper()
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body, &fields))
	require.JSONEq(t, `"`+model+`"`, string(fields["model"]))
	for _, k := range []string{"temperature", "top_p", "logprobs", "top_logprobs", "max_tokens"} {
		require.NotContains(t, fields, k)
	}
	for _, k := range []string{"max_completion_tokens", "max_output_tokens"} {
		if _, explicit := want[k]; !explicit {
			require.NotContains(t, fields, k)
		}
	}
	for path, value := range want {
		raw := json.RawMessage(body)
		for k := range strings.SplitSeq(path, ".") {
			if k == "0" {
				var items []json.RawMessage
				require.NoError(t, json.Unmarshal(raw, &items))
				require.NotEmpty(t, items)
				raw = items[0]
				continue
			}
			var object map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(raw, &object))
			raw = object[k]
		}
		require.JSONEq(t, value, string(raw))
	}
	if _, explicit := want["reasoning.effort"]; !explicit {
		require.NotContains(t, fields, "reasoning")
	}
	require.NotContains(t, fields, "reasoning_effort")
	require.NotContains(t, fields, "stream_options")
}
