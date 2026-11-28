package refbackend_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/refbackend"
	"github.com/aiproxer/aiproxer/internal/refbackend/anthropicmessages"
	"github.com/aiproxer/aiproxer/internal/refbackend/gemini"
	"github.com/aiproxer/aiproxer/internal/refbackend/openaichat"
	"github.com/aiproxer/aiproxer/internal/refbackend/openairesponses"
)

func TestEmulatorRejectsInvalidWireRequests(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		handler   http.Handler
		path      string
		body      string
		wantError string
	}{
		{"Anthropic leading system role", anthropicmessages.NewHandler(anthropicmessages.Config{AllowMissingAPIKey: true}), "/v1/messages", `{"model":"claude-test","max_tokens":16,"messages":[{"role":"system","content":"Read carefully"},{"role":"user","content":"hello"}]}`, "invalid_request_error"},
		{"Anthropic malformed thinking", anthropicmessages.NewHandler(anthropicmessages.Config{AllowMissingAPIKey: true}), "/v1/messages", `{"model":"claude-test","max_tokens":2048,"messages":[{"role":"user","content":"hello"}],"thinking":{"type":"enabled","budget_tokens":"1024"}}`, "invalid_request_error"},
		{"Anthropic malformed stop sequences", anthropicmessages.NewHandler(anthropicmessages.Config{AllowMissingAPIKey: true}), "/v1/messages", `{"model":"claude-test","max_tokens":16,"messages":[{"role":"user","content":"hello"}],"stop_sequences":"stop"}`, "invalid_request_error"},
		{"Chat missing messages", openaichat.NewHandler(openaichat.Config{AllowMissingBearer: true}), "/v1/chat/completions", `{"model":"gpt-test"}`, "invalid_request_error"},
		{"Chat malformed tool message", openaichat.NewHandler(openaichat.Config{AllowMissingBearer: true}), "/v1/chat/completions", `{"model":"gpt-test","messages":[{"role":"tool","content":"result"}]}`, "invalid_request_error"},
		{"Responses invalid input role", openairesponses.NewHandler(openairesponses.Config{AllowMissingBearer: true}), "/v1/responses", `{"model":"gpt-test","input":[{"type":"message","role":"tool","content":"result"}]}`, "invalid_request_error"},
		{"Responses malformed stream flag", openairesponses.NewHandler(openairesponses.Config{AllowMissingBearer: true}), "/v1/responses", `{"model":"gpt-test","input":"hello","stream":"true"}`, "invalid_request_error"},
		{"Gemini missing contents", gemini.NewHandler(gemini.Config{AllowMissingAPIKey: true}), "/v1beta/models/test:generateContent", `{"systemInstruction":{"parts":[{"text":"hello"}]}}`, "INVALID_ARGUMENT"},
		{"Gemini system role in contents", gemini.NewHandler(gemini.Config{AllowMissingAPIKey: true}), "/v1beta/models/test:streamGenerateContent", `{"contents":[{"role":"system","parts":[{"text":"hello"}]}]}`, "INVALID_ARGUMENT"},
		{"Gemini non-text system instruction", gemini.NewHandler(gemini.Config{AllowMissingAPIKey: true}), "/v1beta/models/test:generateContent", `{"contents":[{"parts":[{"text":"hello"}]}],"systemInstruction":{"parts":[{"inlineData":{"mimeType":"image/png","data":"eA=="}}]}}`, "INVALID_ARGUMENT"},
		{"Anthropic enabled thinking requires a budget", anthropicmessages.NewHandler(anthropicmessages.Config{AllowMissingAPIKey: true}), "/v1/messages", `{"model":"claude-test","max_tokens":2048,"messages":[{"role":"user","content":"hello"}],"thinking":{"type":"enabled"}}`, "invalid_request_error"},
		{"Anthropic system before a user turn", anthropicmessages.NewHandler(anthropicmessages.Config{AllowMissingAPIKey: true}), "/v1/messages", `{"model":"claude-test","max_tokens":16,"messages":[{"role":"user","content":"hello"},{"role":"system","content":"Read carefully"},{"role":"user","content":"again"}]}`, "invalid_request_error"},
		{"Chat assistant missing content and calls", openaichat.NewHandler(openaichat.Config{AllowMissingBearer: true}), "/v1/chat/completions", `{"model":"gpt-test","messages":[{"role":"assistant"}]}`, "invalid_request_error"},
		{"Responses conflicting continuation fields", openairesponses.NewHandler(openairesponses.Config{AllowMissingBearer: true}), "/v1/responses", `{"model":"gpt-test","input":"hello","conversation":"conv_123","previous_response_id":"resp_123"}`, "invalid_request_error"},
		{"Gemini conflicting part data", gemini.NewHandler(gemini.Config{AllowMissingAPIKey: true}), "/v1beta/models/test:generateContent", `{"contents":[{"parts":[{"text":"hello","inlineData":{"mimeType":"image/png","data":"eA=="}}]}]}`, "INVALID_ARGUMENT"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := httptest.NewRecorder()
			tc.handler.ServeHTTP(res, httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body)))
			if res.Code != http.StatusBadRequest || res.Header().Get("Content-Type") != "application/json" {
				t.Fatalf("got %d %q, want JSON 400: %s", res.Code, res.Header().Get("Content-Type"), res.Body)
			}
			var envelope struct {
				Error struct {
					Type    string `json:"type"`
					Status  string `json:"status"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(res.Body.Bytes(), &envelope); err != nil {
				t.Fatal(err)
			}
			if (envelope.Error.Type != tc.wantError && envelope.Error.Status != tc.wantError) || envelope.Error.Message == "" {
				t.Fatalf("expected %q error envelope: %s", tc.wantError, res.Body)
			}
		})
	}
}

type requestServer interface {
	http.Handler
	Requests() []refbackend.Request
}

func TestEmulatorRecordsRequestsAndUsesExplicitScenarios(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		handler    requestServer
		path       string
		body       string
		credential string
		usage      string
		zeroUsage  string
	}{
		{
			"Chat Completions", openaichat.NewHandler(openaichat.Config{}), "/v1/chat/completions",
			`{"model":"gpt-test","messages":[{"role":"user","content":"hello"}],"temperature":0.11,"max_tokens":1,"stream": true}`,
			"Authorization", `"prompt_tokens":3`, `"prompt_tokens":0`,
		},
		{
			"Responses", openairesponses.NewHandler(openairesponses.Config{}), "/v1/responses",
			`{"model":"gpt-test","input":"hello","temperature":0.22,"max_output_tokens":16,"stream": true}`,
			"Authorization", `"input_tokens":10`, `"input_tokens":0`,
		},
		{
			"Anthropic Messages", anthropicmessages.NewHandler(anthropicmessages.Config{}), "/v1/messages",
			`{"model":"claude-test","max_tokens":1,"system":"initial instructions","messages":[{"role":"user","content":"hello"},{"role":"system","content":"later instructions"}],"temperature":0.11,"stop_sequences":["stop"],"stream": true}`,
			"X-Api-Key", `"input_tokens":10`, `"input_tokens":0`,
		},
		{
			"Gemini", gemini.NewHandler(gemini.Config{}), "/v1beta/models/test:streamGenerateContent",
			`{"contents":[{"parts":[{"text":"hello"}]}],"systemInstruction":{"parts":[{"text":"initial instructions"}]},"generationConfig":{"temperature":0.11,"maxOutputTokens":1}}`,
			"X-Goog-Api-Key", `"promptTokenCount":10`, `"promptTokenCount":0`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			post := func(body, marker, scenario string) *httptest.ResponseRecorder {
				t.Helper()
				req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(body))
				req.Header.Set(tc.credential, "Bearer synthetic-secret")
				req.Header.Set("X-Request-Marker", marker)
				if scenario != "" {
					req.Header.Set(refbackend.ScenarioHeader, scenario)
				}
				rec := httptest.NewRecorder()
				tc.handler.ServeHTTP(rec, req)
				return rec
			}
			for _, run := range []struct{ marker, scenario, usage string }{
				{"first", "", tc.usage},
				{"second", refbackend.ScenarioZeroUsage, tc.zeroUsage},
			} {
				rec := post(tc.body, run.marker, run.scenario)
				if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/event-stream") || !strings.Contains(rec.Body.String(), run.usage) {
					t.Fatalf("%s: got %d %q: %s", run.marker, rec.Code, rec.Header().Get("Content-Type"), rec.Body)
				}
			}
			rec := post(`{"bad":`, "third", refbackend.ScenarioTerminalError)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "expected a JSON request object") {
				t.Fatalf("scenario masked malformed JSON: %d %s", rec.Code, rec.Body)
			}
			requests := tc.handler.Requests()
			if len(requests) != 3 {
				t.Fatalf("recorded %d requests, want 3", len(requests))
			}
			for i, want := range []struct{ body, marker string }{
				{tc.body, "first"}, {tc.body, "second"}, {`{"bad":`, "third"},
			} {
				got := requests[i]
				if string(got.Body) != want.body || got.Header.Get("X-Request-Marker") != want.marker || got.Header.Get(tc.credential) != "" {
					t.Fatalf("recorded request %d has incorrect body or headers", i)
				}
			}
			requests[0].Body[0] = 'X'
			requests[0].Header["X-Request-Marker"][0] = "changed"
			original := tc.handler.Requests()[0]
			if string(original.Body) != tc.body || original.Header.Get("X-Request-Marker") != "first" {
				t.Fatal("mutating the returned request changed the recorder")
			}
		})
	}
}
