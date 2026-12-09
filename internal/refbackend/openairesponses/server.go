// Package openairesponses is a reference backend emulator for the OpenAI Responses API.
// It serves POST /v1/responses (or any path suffix /responses) with JSON or SSE bodies
// compatible with github.com/openai/openai-go/v3.
package openairesponses

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/aiproxer/aiproxer/internal/refbackend"
	"github.com/aiproxer/aiproxer/internal/refbackend/jsonprobe"
	"github.com/aiproxer/aiproxer/internal/refbackend/wire"
)

const maxBodyBytes = 10 << 20

// Config tunes the emulator handler.
//
// Response precedence after route, authentication, and request validation succeed:
//  1. ForcedHTTPStatus (when non-zero) — Responder is not invoked
//  2. StrictToolOutputAdjacency violation — 400 missing tool output error
//  3. Responder (when non-nil) — overrides NonStreamJSON / StreamSSE / defaults
//  4. NonStreamJSON / StreamSSE fixed overrides
//  5. built-in default JSON / SSE bodies
type Config struct {
	// AllowMissingBearer, if true, skips the Authorization: Bearer check.
	AllowMissingBearer bool
	// OnAuthorizedCredential is invoked after local auth passes with the raw bearer
	// secret (Authorization without the "Bearer " prefix). Do not log this value.
	OnAuthorizedCredential func(secret string)
	// ForcedHTTPStatus, when http.StatusUnauthorized or http.StatusTooManyRequests, returns
	// that status with a provider-shaped JSON error instead of success (stream or JSON).
	ForcedHTTPStatus int
	// ForcedRetryAfter is sent as Retry-After when ForcedHTTPStatus is 429.
	ForcedRetryAfter string
	// ForcedErrorJSON overrides the forced-error JSON body; when empty a minimal default is used.
	ForcedErrorJSON string
	// OnRequestBody is invoked with the full request body after a successful route/auth
	// check and before the response is written.
	OnRequestBody func(body []byte)
	// Responder, when non-nil and ForcedHTTPStatus is zero, builds the HTTP response
	// per request. Must be safe for concurrent use.
	Responder Responder
	// NonStreamJSON overrides the JSON body for non-streaming responses. When empty, a
	// minimal completed response is returned.
	NonStreamJSON string
	// StreamSSE overrides the full SSE payload for streaming responses. When empty, a
	// minimal response.completed plus [DONE] stream is returned.
	StreamSSE string
	// StrictToolOutputAdjacency, when true, emulates strict tool-output adjacency:
	// any non-call, non-output item between a function_call and its matching
	// function_call_output returns 400. Off by default.
	StrictToolOutputAdjacency bool
}

// Server emulates the provider API and records its received requests.
type Server struct {
	cfg      Config
	recorder refbackend.Recorder
	seq      atomic.Int64
}

// Requests returns the captured request bodies and redacted headers.
func (s *Server) Requests() []refbackend.Request { return s.recorder.Requests() }

// NewHandler returns an http.Handler that emulates POST …/responses for the official SDK.
func NewHandler(cfg Config) *Server {
	return &Server{cfg: cfg}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg
	if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/responses") {
		http.NotFound(w, r)
		return
	}
	if !cfg.AllowMissingBearer {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			http.Error(w, "missing bearer", http.StatusUnauthorized)
			return
		}
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		wire.WriteOpenAIError(w, errors.New("read body"))
		return
	}
	s.recorder.Record(r.Header, body)
	if cfg.OnRequestBody != nil {
		cfg.OnRequestBody(append([]byte(nil), body...))
	}

	secret := strings.TrimPrefix(strings.TrimSpace(r.Header.Get("Authorization")), "Bearer ")
	secret = strings.TrimSpace(secret)
	if cfg.OnAuthorizedCredential != nil {
		cfg.OnAuthorizedCredential(secret)
	}
	object, err := wire.ValidateResponses(body)
	if err != nil {
		wire.WriteOpenAIError(w, err)
		return
	}
	if jsonprobe.TryWriteForcedHTTPError(w, cfg.ForcedHTTPStatus, cfg.ForcedRetryAfter, cfg.ForcedErrorJSON, defaultForcedErrorJSON) {
		return
	}
	if cfg.StrictToolOutputAdjacency {
		if callID, bad := strictAdjacencyViolation(body); bad {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, strictAdjacencyError(callID))
			return
		}
	}
	switch r.Header.Get(refbackend.ScenarioHeader) {
	case refbackend.ScenarioRecoverableError, refbackend.ScenarioCancellation:
		_ = jsonprobe.TryWriteForcedHTTPError(w, http.StatusTooManyRequests, "60", "", defaultForcedErrorJSON)
		return
	case refbackend.ScenarioTerminalError:
		_ = jsonprobe.TryWriteForcedHTTPError(w, http.StatusBadRequest, "", "", defaultForcedErrorJSON)
		return
	}

	stream, _ := object["stream"].(bool)
	if cfg.Responder != nil {
		req := Request{
			Sequence: s.seq.Add(1),
			Body:     append([]byte(nil), body...),
			Stream:   stream,
		}
		writeResponder(r.Context(), w, req, cfg.Responder(req))
		return
	}
	if stream {
		writeStream(r.Context(), w, cfg, wire.HasTools(object), r.Header.Get(refbackend.ScenarioHeader))
		return
	}
	writeJSON(r.Context(), w, cfg, wire.HasTools(object))
}

func defaultForcedErrorJSON(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return `{"error":{"message":"incorrect api key","type":"invalid_request_error","code":"invalid_api_key"}}`
	case http.StatusTooManyRequests:
		return `{"error":{"message":"rate limit exceeded","type":"requests","code":"rate_limit_exceeded"}}`
	default:
		return `{"error":{"message":"error","type":"invalid_request_error"}}`
	}
}

func writeResponder(ctx context.Context, w http.ResponseWriter, req Request, resp Response) {
	status := resp.Status
	if status == 0 {
		status = http.StatusOK
	}
	if resp.Headers != nil {
		for k, vals := range resp.Headers.Clone() {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
	}
	if req.Stream {
		if w.Header().Get("Content-Type") == "" {
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		}
		w.WriteHeader(status)
		if _, err := io.WriteString(w, resp.SSE); err != nil {
			slog.ErrorContext(ctx, "refbackend openairesponses: write sse body", "error", err)
		}
		return
	}
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(status)
	if _, err := io.WriteString(w, resp.JSON); err != nil {
		slog.ErrorContext(ctx, "refbackend openairesponses: write json body", "error", err)
	}
}

func writeJSON(ctx context.Context, w http.ResponseWriter, cfg Config, hasTools bool) {
	body := cfg.NonStreamJSON
	if body == "" {
		body = nonStreamWithUsageJSON
		if hasTools {
			body = nonStreamWithToolCallJSON
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if _, err := io.WriteString(w, body); err != nil {
		slog.ErrorContext(ctx, "refbackend openairesponses: write json body", "error", err)
	}
}

func writeStream(ctx context.Context, w http.ResponseWriter, cfg Config, hasTools bool, scenario string) {
	body := cfg.StreamSSE
	if body == "" {
		body = streamWithUsageSSE
		if hasTools {
			body = streamWithToolCallSSE
		}
		if scenario == refbackend.ScenarioZeroUsage {
			body = streamWithZeroUsageSSE
		}
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if _, err := io.WriteString(w, body); err != nil {
		slog.ErrorContext(ctx, "refbackend openairesponses: write sse body", "error", err)
	}
}

const defaultNonStreamJSON = `{
  "id": "resp_refbackend_1",
  "object": "response",
  "created_at": 1715620000,
  "status": "completed",
  "model": "gpt-4o-mini",
  "output": [
    {
      "type": "message",
      "id": "msg_out",
      "status": "completed",
      "role": "assistant",
      "content": [
        {"type": "output_text", "text": "ok"}
      ]
    }
  ]
}`

const nonStreamWithUsageJSON = `{
  "id": "resp_refbackend_1",
  "object": "response",
  "created_at": 1715620000,
  "status": "completed",
  "model": "gpt-4o-mini",
  "output": [{"type":"message","id":"msg_out","status":"completed","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],
  "usage": {"input_tokens": 10, "output_tokens": 5, "total_tokens": 15}
}`

const nonStreamWithZeroUsageJSON = `{
  "id": "resp_refbackend_1",
  "object": "response",
  "created_at": 1715620000,
  "status": "completed",
  "model": "gpt-4o-mini",
  "output": [{"type":"message","id":"msg_out","status":"completed","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],
  "usage": {"input_tokens": 0, "output_tokens": 0, "total_tokens": 0}
}`

const nonStreamWithToolCallJSON = `{
  "id": "resp_refbackend_1",
  "object": "response",
  "created_at": 1715620000,
  "status": "completed",
  "model": "gpt-4o-mini",
  "output": [{"type":"function_call","id":"call_1","name":"weather","arguments":"{}"}],
  "usage": {"input_tokens": 10, "output_tokens": 5, "total_tokens": 15}
}`

const defaultStreamSSE = "event: response.completed\n" +
	"data: {\"type\":\"response.completed\",\"sequence_number\":1,\"response\":{\"id\":\"resp_refbackend_stream\",\"object\":\"response\",\"created_at\":1715620000,\"status\":\"completed\",\"model\":\"gpt-4o-mini\",\"output\":[{\"type\":\"message\",\"id\":\"m1\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"stream-ok\"}]}]}}\n\n" +
	"data: [DONE]\n\n"

const streamWithUsageSSE = "event: response.completed\n" +
	"data: {\"type\":\"response.completed\",\"sequence_number\":1,\"response\":{\"id\":\"resp_refbackend_stream\",\"object\":\"response\",\"created_at\":1715620000,\"status\":\"completed\",\"model\":\"gpt-4o-mini\",\"output\":[{\"type\":\"message\",\"id\":\"m1\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"stream-ok\"}]}],\"usage\":{\"input_tokens\":10,\"output_tokens\":5,\"total_tokens\":15}}}\n\n" +
	"data: [DONE]\n\n"

const streamWithZeroUsageSSE = "event: response.completed\n" +
	"data: {\"type\":\"response.completed\",\"sequence_number\":1,\"response\":{\"id\":\"resp_refbackend_stream\",\"object\":\"response\",\"created_at\":1715620000,\"status\":\"completed\",\"model\":\"gpt-4o-mini\",\"output\":[{\"type\":\"message\",\"id\":\"m1\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"stream-ok\"}]}],\"usage\":{\"input_tokens\":0,\"output_tokens\":0,\"total_tokens\":0}}}\n\n" +
	"data: [DONE]\n\n"

const streamWithToolCallSSE = "event: response.created\n" +
	"data: {\"type\":\"response.created\",\"sequence_number\":1,\"response\":{\"id\":\"resp_refbackend_stream\",\"object\":\"response\",\"created_at\":1715620000,\"status\":\"in_progress\",\"model\":\"gpt-4o-mini\"}}\n\n" +
	"event: response.output_item.added\n" +
	"data: {\"type\":\"response.output_item.added\",\"sequence_number\":2,\"output_index\":0,\"item\":{\"type\":\"function_call\",\"id\":\"call_1\",\"name\":\"weather\",\"arguments\":\"{}\"}}\n\n" +
	"event: response.output_item.done\n" +
	"data: {\"type\":\"response.output_item.done\",\"sequence_number\":3,\"output_index\":0,\"item\":{\"type\":\"function_call\",\"id\":\"call_1\",\"name\":\"weather\",\"arguments\":\"{}\"}}\n\n" +
	"event: response.completed\n" +
	"data: {\"type\":\"response.completed\",\"sequence_number\":4,\"response\":{\"id\":\"resp_refbackend_stream\",\"object\":\"response\",\"created_at\":1715620000,\"status\":\"completed\",\"model\":\"gpt-4o-mini\",\"usage\":{\"input_tokens\":10,\"output_tokens\":5,\"total_tokens\":15}}}\n\n" +
	"data: [DONE]\n\n"
