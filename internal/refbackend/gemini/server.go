// Package gemini is a reference backend emulator for the Google Gemini generateContent API.
// It serves POST …:generateContent and …:streamGenerateContent?alt=sse with JSON or SSE
// bodies compatible with google.golang.org/genai (Google AI / ML dev backend).
package gemini

import (
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/aiproxer/aiproxer/internal/refbackend"
	"github.com/aiproxer/aiproxer/internal/refbackend/jsonprobe"
	"github.com/aiproxer/aiproxer/internal/refbackend/wire"
)

const maxBodyBytes = 10 << 20

// Config tunes the emulator handler.
type Config struct {
	// AllowMissingAPIKey, if true, skips the x-goog-api-key header check.
	AllowMissingAPIKey bool
	// OnAuthorizedCredential is invoked after local auth passes with the raw x-goog-api-key value.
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
	// NonStreamJSON overrides the JSON body for non-streaming responses. When empty, a
	// minimal completed candidate is returned.
	NonStreamJSON string
	// StreamSSE overrides the full SSE payload for streaming responses. When empty, a
	// minimal single data chunk is returned (double-newline terminated for the genai client).
	StreamSSE string
}

// Server emulates the provider API and records its received requests.
type Server struct {
	cfg      Config
	recorder refbackend.Recorder
}

// Requests returns the captured request bodies and redacted headers.
func (s *Server) Requests() []refbackend.Request { return s.recorder.Requests() }

// NewHandler returns an http.Handler that emulates generateContent / streamGenerateContent
// for the official genai SDK (API key backend).
func NewHandler(cfg Config) *Server {
	return &Server{cfg: cfg}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	model, operation, ok := strings.Cut(r.URL.Path, ":")
	if r.Method != http.MethodPost || !ok || (operation != "generateContent" && operation != "streamGenerateContent") {
		http.NotFound(w, r)
		return
	}
	cfg := s.cfg
	key := strings.TrimSpace(r.Header.Get("x-goog-api-key"))
	if !cfg.AllowMissingAPIKey && key == "" {
		http.Error(w, "missing api key", http.StatusUnauthorized)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		wire.WriteGeminiError(w, errors.New("read body"))
		return
	}
	s.recorder.Record(r.Header, body)
	if cfg.OnRequestBody != nil {
		cfg.OnRequestBody(append([]byte(nil), body...))
	}
	if cfg.OnAuthorizedCredential != nil {
		cfg.OnAuthorizedCredential(key)
	}
	_, modelID, ok := strings.Cut(model, "/models/")
	if !ok || modelID == "" {
		wire.WriteGeminiError(w, errors.New("model path parameter is required"))
		return
	}
	object, err := wire.ValidateGenerateContent(body)
	if err != nil {
		wire.WriteGeminiError(w, err)
		return
	}
	if jsonprobe.TryWriteForcedHTTPError(w, cfg.ForcedHTTPStatus, cfg.ForcedRetryAfter, cfg.ForcedErrorJSON, defaultForcedErrorJSON) {
		return
	}
	scenario := r.Header.Get(refbackend.ScenarioHeader)
	switch scenario {
	case refbackend.ScenarioRecoverableError:
		_ = jsonprobe.TryWriteForcedHTTPError(w, http.StatusTooManyRequests, "", "", defaultForcedErrorJSON)
		return
	case refbackend.ScenarioTerminalError:
		_ = jsonprobe.TryWriteForcedHTTPError(w, http.StatusBadRequest, "", "", defaultForcedErrorJSON)
		return
	}
	if operation == "streamGenerateContent" {
		writeStream(w, cfg, wire.HasTools(object), scenario)
		return
	}
	writeJSON(w, cfg, wire.HasTools(object))
}

func defaultForcedErrorJSON(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return `{"error":{"code":401,"message":"API key not valid","status":"INVALID_ARGUMENT"}}`
	case http.StatusTooManyRequests:
		return `{"error":{"code":429,"message":"Resource exhausted","status":"RESOURCE_EXHAUSTED"}}`
	default:
		return `{"error":{"code":400,"message":"error","status":"INVALID_ARGUMENT"}}`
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
		if scenario == refbackend.ScenarioZeroUsage {
			body = streamWithZeroUsageSSE
		}
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

const defaultNonStreamJSON = `{
  "candidates": [
    {
      "content": {
        "role": "model",
        "parts": [{"text": "ok"}]
      }
    }
  ]
}`

const nonStreamWithUsageJSON = `{
  "candidates": [
    {
      "content": {
        "role": "model",
        "parts": [{"text": "ok"}]
      }
    }
  ],
  "usageMetadata": {"promptTokenCount": 10, "candidatesTokenCount": 5, "totalTokenCount": 15}
}`

const nonStreamWithZeroUsageJSON = `{
  "candidates": [
    {
      "content": {
        "role": "model",
        "parts": [{"text": "ok"}]
      }
    }
  ],
  "usageMetadata": {"promptTokenCount": 0, "candidatesTokenCount": 0, "totalTokenCount": 0}
}`

const nonStreamWithToolCallJSON = `{
  "candidates": [
    {
      "content": {
        "role": "model",
        "parts": [{"functionCall": {"name": "weather", "args": {}, "id": "call_1"}}]
      },
      "finishReason": "STOP"
    }
  ],
  "usageMetadata": {"promptTokenCount": 10, "candidatesTokenCount": 5, "totalTokenCount": 15}
}`

const defaultStreamSSE = "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"stream-ok\"}]}}]}\n\n"

const streamWithUsageSSE = "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"stream-ok\"}]}}],\"usageMetadata\":{\"promptTokenCount\":10,\"candidatesTokenCount\":5,\"totalTokenCount\":15}}\n\n"

const streamWithZeroUsageSSE = "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"stream-ok\"}]}}],\"usageMetadata\":{\"promptTokenCount\":0,\"candidatesTokenCount\":0,\"totalTokenCount\":0}}\n\n"

const streamWithToolCallSSE = "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"functionCall\":{\"name\":\"weather\",\"args\":{},\"id\":\"call_1\"}}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":10,\"candidatesTokenCount\":5,\"totalTokenCount\":15}}\n\n"
