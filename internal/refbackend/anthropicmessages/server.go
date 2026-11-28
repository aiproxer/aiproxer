// Package anthropicmessages is a reference backend emulator for the Anthropic Messages API.
// It serves POST /v1/messages with JSON or SSE bodies compatible with
// github.com/anthropics/anthropic-sdk-go.
package anthropicmessages

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/aiproxer/aiproxer/internal/refbackend"
	"github.com/aiproxer/aiproxer/internal/refbackend/jsonprobe"
	"github.com/aiproxer/aiproxer/internal/refbackend/wire"
)

const maxBodyBytes = 10 << 20

// Config tunes the emulator handler.
type Config struct {
	// AllowMissingAPIKey, if true, skips the x-api-key header check.
	AllowMissingAPIKey bool
	// OptionalThinkingBudget emulates compatible providers such as Alibaba Model
	// Studio that permit thinking.type "enabled" without a budget_tokens field.
	OptionalThinkingBudget bool
	// OnAuthorizedCredential is invoked after local auth passes with the raw x-api-key value.
	// Do not log this value.
	OnAuthorizedCredential func(secret string)
	// ForcedHTTPStatus, when 401 or 429, returns that status with provider-shaped JSON instead of success.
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
	// minimal completed message is returned.
	NonStreamJSON string
	// StreamSSE overrides the full SSE payload for streaming responses. When empty, a
	// minimal message_start plus message_stop stream is returned.
	StreamSSE string
}

// Server emulates the provider API and records its received requests.
type Server struct {
	cfg      Config
	recorder refbackend.Recorder
	seq      atomic.Int64
}

// Requests returns the captured request bodies and redacted headers.
func (s *Server) Requests() []refbackend.Request { return s.recorder.Requests() }

// NewHandler returns an http.Handler that emulates POST …/v1/messages for the official SDK.
func NewHandler(cfg Config) *Server {
	return &Server{cfg: cfg}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg
	if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/v1/messages") {
		http.NotFound(w, r)
		return
	}
	if !cfg.AllowMissingAPIKey {
		if r.Header.Get("x-api-key") == "" {
			http.Error(w, "missing api key", http.StatusUnauthorized)
			return
		}
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		wire.WriteAnthropicError(w, errors.New("read body"))
		return
	}
	s.recorder.Record(r.Header, body)
	if cfg.OnRequestBody != nil {
		cfg.OnRequestBody(append([]byte(nil), body...))
	}

	key := strings.TrimSpace(r.Header.Get("x-api-key"))
	if cfg.OnAuthorizedCredential != nil {
		cfg.OnAuthorizedCredential(key)
	}
	object, err := wire.ValidateMessages(body, cfg.OptionalThinkingBudget)
	if err != nil {
		wire.WriteAnthropicError(w, err)
		return
	}
	if jsonprobe.TryWriteForcedHTTPError(w, cfg.ForcedHTTPStatus, cfg.ForcedRetryAfter, cfg.ForcedErrorJSON, defaultForcedErrorJSON) {
		return
	}
	stream, _ := object["stream"].(bool)
	if cfg.Responder != nil {
		cloned := append([]byte(nil), body...)
		req := Request{
			Sequence: s.seq.Add(1),
			Body:     cloned,
			Stream:   stream,
		}
		writeResponder(w, req, cfg.Responder(req))
		return
	}
	if stream {
		writeStream(w, cfg, wire.HasTools(object), r.Header.Get(refbackend.ScenarioHeader))
		return
	}
	switch r.Header.Get(refbackend.ScenarioHeader) {
	case refbackend.ScenarioRecoverableError:
		_ = jsonprobe.TryWriteForcedHTTPError(w, http.StatusTooManyRequests, "", "", defaultForcedErrorJSON)
		return
	case refbackend.ScenarioTerminalError:
		_ = jsonprobe.TryWriteForcedHTTPError(w, http.StatusBadRequest, "", "", defaultForcedErrorJSON)
		return
	}
	writeJSON(w, cfg, wire.HasTools(object))
}

func defaultForcedErrorJSON(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`
	case http.StatusBadRequest:
		return `{"type":"error","error":{"type":"invalid_request_error","message":"bad request"}}`
	case http.StatusTooManyRequests:
		return `{"type":"error","error":{"type":"rate_limit_error","message":"rate limit exceeded"}}`
	default:
		return `{"type":"error","error":{"type":"api_error","message":"error"}}`
	}
}

func writeJSON(w http.ResponseWriter, cfg Config, hasTools bool) {
	body := cfg.NonStreamJSON
	if body == "" {
		body = nonStreamWithUsageJSON
		if hasTools {
			body = nonStreamWithToolCallJSON
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

func writeStream(w http.ResponseWriter, cfg Config, hasTools bool, scenario string) {
	body := cfg.StreamSSE
	if body == "" {
		body = streamWithUsageSSE
		if hasTools {
			body = streamWithToolCallSSE
		}
		switch scenario {
		case refbackend.ScenarioRecoverableError:
			body = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_error\",\"message\":\"rate limit exceeded\"}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
		case refbackend.ScenarioTerminalError:
			body = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"invalid_request_error\",\"message\":\"bad request\"}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
		case refbackend.ScenarioZeroUsage:
			body = streamWithZeroUsageSSE
		}
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

const defaultNonStreamJSON = `{
  "id": "msg_refbackend_1",
  "type": "message",
  "role": "assistant",
  "model": "claude-3-5-haiku-20241022",
  "content": [{"type":"text","text":"ok"}],
  "stop_reason": "end_turn",
  "stop_sequence": null,
  "usage": {"input_tokens": 1, "output_tokens": 1}
}`

const nonStreamWithUsageJSON = `{
  "id": "msg_refbackend_1",
  "type": "message",
  "role": "assistant",
  "model": "claude-3-5-haiku-20241022",
  "content": [{"type":"text","text":"ok"}],
  "stop_reason": "end_turn",
  "stop_sequence": null,
  "usage": {"input_tokens": 10, "output_tokens": 5}
}`

const nonStreamWithZeroUsageJSON = `{
  "id": "msg_refbackend_1",
  "type": "message",
  "role": "assistant",
  "model": "claude-3-5-haiku-20241022",
  "content": [{"type":"text","text":"ok"}],
  "stop_reason": "end_turn",
  "stop_sequence": null,
  "usage": {"input_tokens": 0, "output_tokens": 0}
}`

const nonStreamWithToolCallJSON = `{
  "id": "msg_refbackend_1",
  "type": "message",
  "role": "assistant",
  "model": "claude-3-5-haiku-20241022",
  "content": [{"type":"tool_use","id":"call_1","name":"weather","input":{}}],
  "stop_reason": "tool_use",
  "stop_sequence": null,
  "usage": {"input_tokens": 10, "output_tokens": 5}
}`

const defaultStreamSSE = "event: message_start\ndata: " +
	`{"type":"message_start","message":{"id":"msg_refbackend_stream","type":"message","role":"assistant","model":"claude-3-5-haiku-20241022","content":[],"stop_reason":"","stop_sequence":"","usage":{"input_tokens":0,"output_tokens":0}}}` +
	"\n\n" +
	"event: message_stop\ndata: " +
	`{"type":"message_stop"}` +
	"\n\n"

const streamWithUsageSSE = "event: message_start\ndata: " +
	`{"type":"message_start","message":{"id":"msg_refbackend_stream","type":"message","role":"assistant","model":"claude-3-5-haiku-20241022","content":[],"stop_reason":"","stop_sequence":"","usage":{"input_tokens":10,"output_tokens":0}}}` +
	"\n\n" +
	"event: message_delta\ndata: " +
	`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":5}}` +
	"\n\n" +
	"event: message_stop\ndata: " +
	`{"type":"message_stop"}` +
	"\n\n"

const streamWithZeroUsageSSE = "event: message_start\ndata: " +
	`{"type":"message_start","message":{"id":"msg_refbackend_stream","type":"message","role":"assistant","model":"claude-3-5-haiku-20241022","content":[],"stop_reason":"","stop_sequence":"","usage":{"input_tokens":0,"output_tokens":0}}}` +
	"\n\n" +
	"event: message_delta\ndata: " +
	`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":0}}` +
	"\n\n" +
	"event: message_stop\ndata: " +
	`{"type":"message_stop"}` +
	"\n\n"

const streamWithToolCallSSE = "event: message_start\ndata: " +
	`{"type":"message_start","message":{"id":"msg_refbackend_stream","type":"message","role":"assistant","model":"claude-3-5-haiku-20241022","content":[],"stop_reason":"","stop_sequence":"","usage":{"input_tokens":10,"output_tokens":0}}}` +
	"\n\n" +
	"event: content_block_start\ndata: " +
	`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call_1","name":"weather","input":{}}}` +
	"\n\n" +
	"event: content_block_stop\ndata: " +
	`{"type":"content_block_stop","index":0}` +
	"\n\n" +
	"event: message_delta\ndata: " +
	`{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":5}}` +
	"\n\n" +
	"event: message_stop\ndata: " +
	`{"type":"message_stop"}` +
	"\n\n"
