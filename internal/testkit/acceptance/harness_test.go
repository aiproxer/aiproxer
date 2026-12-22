package acceptance_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/stdhttp"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	sdkreload "github.com/aiproxer/aiproxer/pkg/aipsdk/configreload"
)

// recordedRequest is one request an upstream fake received.
type recordedRequest struct {
	Method string
	Path   string
	Body   string
}

// upstream is a loopback httptest server speaking one scripted wire role. The
// handler is fixed at construction; requests are recorded for assertions.
type upstream struct {
	srv *httptest.Server

	mu       sync.Mutex
	requests []recordedRequest
}

func newUpstream(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, body []byte)) *upstream {
	t.Helper()
	u := &upstream{}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read body", http.StatusInternalServerError)
			return
		}
		u.mu.Lock()
		u.requests = append(u.requests, recordedRequest{Method: r.Method, Path: r.URL.Path, Body: string(body)})
		u.mu.Unlock()
		handler(w, r, body)
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func (u *upstream) URL() string { return u.srv.URL }

func (u *upstream) Requests() []recordedRequest {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]recordedRequest(nil), u.requests...)
}

func (u *upstream) RequestCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.requests)
}

func (u *upstream) singleRequest(t *testing.T) recordedRequest {
	t.Helper()
	got := u.Requests()
	if len(got) != 1 {
		t.Fatalf("upstream received %d requests, want exactly 1: %+v", len(got), got)
	}
	return got[0]
}

// openAIChatScript serves the OpenAI chat-completions wire: SSE chunks when
// the request streams, one collected completion otherwise.
func openAIChatScript(model, text string, promptTokens, completionTokens int) func(w http.ResponseWriter, r *http.Request, body []byte) {
	return func(w http.ResponseWriter, r *http.Request, body []byte) {
		var req struct {
			Stream bool `json:"stream"`
		}
		_ = json.Unmarshal(body, &req)
		usage := map[string]any{
			"prompt_tokens":     promptTokens,
			"completion_tokens": completionTokens,
			"total_tokens":      promptTokens + completionTokens,
		}
		if req.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			chunk := func(delta map[string]any, finish any) string {
				payload := map[string]any{
					"id":      "chatcmpl-acceptance",
					"object":  "chat.completion.chunk",
					"created": 1700000000,
					"model":   model,
					"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": finish}},
				}
				raw, _ := json.Marshal(payload)
				return string(raw)
			}
			finish := "stop"
			_, _ = fmt.Fprintf(w, "data: %s\n\n", chunk(map[string]any{"role": "assistant"}, nil))
			_, _ = fmt.Fprintf(w, "data: %s\n\n", chunk(map[string]any{"content": text}, nil))
			payload := map[string]any{
				"id": "chatcmpl-acceptance", "object": "chat.completion.chunk", "created": 1700000000, "model": model,
				"choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": finish}},
				"usage":   usage,
			}
			raw, _ := json.Marshal(payload)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		payload := map[string]any{
			"id": "chatcmpl-acceptance", "object": "chat.completion", "created": 1700000000, "model": model,
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": text},
				"finish_reason": "stop",
			}},
			"usage": usage,
		}
		raw, _ := json.Marshal(payload)
		_, _ = w.Write(raw)
	}
}

// upstreamErrorScript fails before any body content, like a provider 500.
func upstreamErrorScript(status int, body string) func(w http.ResponseWriter, r *http.Request, body []byte) {
	return func(w http.ResponseWriter, r *http.Request, _ []byte) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = fmt.Fprint(w, body)
	}
}

// replayScript returns fixture bytes verbatim with the fixture status.
func replayScript(status int, contentType, body string) func(w http.ResponseWriter, r *http.Request, _ []byte) {
	return func(w http.ResponseWriter, r *http.Request, _ []byte) {
		if contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		if status != 0 {
			w.WriteHeader(status)
		}
		_, _ = fmt.Fprint(w, body)
	}
}

// backendSpec is one backend row in a rendered acceptance config. When
// ConfigLines is set it replaces the generated compatible-backend config
// block verbatim (for kinds whose config shape differs).
type backendSpec struct {
	ID          string
	Kind        string
	BaseURL     string
	Canonical   string
	Native      string
	ConfigLines []string
}

type hostSpec struct {
	Frontends    []string
	Backends     []backendSpec
	DefaultRoute string
	MaxAttempts  int
	Env          map[string]string
	// ProtocolCompatibility renders routing.protocol_compatibility when set
	// ("degrade" or "reject"); empty keeps the shipped default.
	ProtocolCompatibility string
	// LogLevel renders logging.level when set; empty keeps "error".
	LogLevel string
}

func (s hostSpec) render() string {
	var b strings.Builder
	b.WriteString("server:\n  address: \"127.0.0.1:0\"\n")
	b.WriteString("access:\n  mode: single_user\n")
	maxAttempts := s.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 1
	}
	fmt.Fprintf(&b, "routing:\n  max_attempts: %d\n", maxAttempts)
	if s.DefaultRoute != "" {
		fmt.Fprintf(&b, "  default_route: %q\n", s.DefaultRoute)
	}
	if s.ProtocolCompatibility != "" {
		fmt.Fprintf(&b, "  protocol_compatibility: %s\n", s.ProtocolCompatibility)
	}
	b.WriteString("continuity:\n  in_memory: true\n  store: memory\n")
	logLevel := s.LogLevel
	if logLevel == "" {
		logLevel = "error"
	}
	fmt.Fprintf(&b, "logging:\n  level: %s\n  format: text\n", logLevel)
	b.WriteString("diagnostics:\n  enabled: false\n")
	b.WriteString("plugins:\n  frontends:\n")
	for _, id := range s.Frontends {
		fmt.Fprintf(&b, "    - id: %s\n      enabled: true\n      config: {}\n", id)
	}
	b.WriteString("  backends:\n")
	for _, backend := range s.Backends {
		fmt.Fprintf(&b, "    - id: %s\n      kind: %s\n      enabled: true\n      config:\n", backend.ID, backend.Kind)
		if backend.ConfigLines != nil {
			for _, line := range backend.ConfigLines {
				b.WriteString(line + "\n")
			}
			continue
		}
		b.WriteString("        backend_prefix: " + backend.ID + "\n")
		fmt.Fprintf(&b, "        base_url: %q\n", backend.BaseURL)
		fmt.Fprintf(&b, "        api_key_env_var_root: %s\n", credentialRoot(backend.ID))
		b.WriteString("        models:\n          source: inline\n          items:\n")
		fmt.Fprintf(&b, "            - canonical_id: %q\n              native_id: %q\n", backend.Canonical, backend.Native)
	}
	return b.String()
}

func credentialRoot(backendID string) string {
	return "AIP_ACCEPTANCE_API_KEY_" + strings.ToUpper(strings.ReplaceAll(backendID, "-", "_"))
}

// lockedBuffer is a goroutine-safe log sink: the host logs from request
// goroutines while the test reads the capture afterwards.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// acceptanceHost is a built stock host plus the mutable spec that rendered
// its config file, so reload journeys rewrite the same file the host reads.
type acceptanceHost struct {
	host       *runtimebundle.Host
	configPath string
	spec       hostSpec
	logs       *lockedBuffer
}

// Logs returns everything the host logged through its LogWriter so far.
func (ah *acceptanceHost) Logs() string {
	return ah.logs.String()
}

func startAcceptanceHost(t *testing.T, spec hostSpec) *acceptanceHost {
	t.Helper()
	for _, backend := range spec.Backends {
		if backend.ConfigLines == nil {
			t.Setenv(credentialRoot(backend.ID), "acceptance-test-key-"+backend.ID)
		}
	}
	for key, value := range spec.Env {
		t.Setenv(key, value)
	}
	configPath := filepath.Join(t.TempDir(), "acceptance.yaml")
	ah := &acceptanceHost{configPath: configPath, spec: spec, logs: &lockedBuffer{}}
	ah.writeConfig(t, spec.render())
	host, err := runtimebundle.BuildHost(t.Context(), runtimebundle.BuildHostInput{
		ConfigPath:      configPath,
		Mandatory:       aipsdk.StandardDistributionRequirements(),
		LogWriter:       ah.logs,
		HandlerComposer: stdhttp.ComposeStandardHTTP,
	})
	if err != nil {
		t.Fatalf("BuildHost: %v", err)
	}
	ah.host = host
	t.Cleanup(func() { _ = host.Close(context.Background()) })
	return ah
}

// writeConfig atomically replaces the config file: the host's source
// integrity posture treats an in-place truncate as tampering, while a
// rename-replace is the operator edit reload is built for.
func (ah *acceptanceHost) writeConfig(t *testing.T, text string) {
	t.Helper()
	tmp := ah.configPath + ".next"
	if err := os.WriteFile(tmp, []byte(text), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if err := os.Rename(tmp, ah.configPath); err != nil {
		t.Fatalf("replace config: %v", err)
	}
}

// rewriteBackendBaseURL points one backend row at another upstream and
// reloads, mirroring an operator editing the config file in place.
func (ah *acceptanceHost) rewriteBackendBaseURL(t *testing.T, backendID, baseURL string) sdkreload.Result {
	t.Helper()
	for i := range ah.spec.Backends {
		if ah.spec.Backends[i].ID == backendID {
			ah.spec.Backends[i].BaseURL = baseURL
		}
	}
	ah.writeConfig(t, ah.spec.render())
	return ah.reload(t)
}

func (ah *acceptanceHost) reload(t *testing.T) sdkreload.Result {
	t.Helper()
	return ah.host.Reload(t.Context(), sdkreload.Trigger{Kind: sdkreload.TriggerAPI})
}

// doClient drives one client request through the real HTTP handler stack.
func (ah *acceptanceHost) doClient(t *testing.T, path, body string, headers map[string]string) (int, http.Header, string) {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	rec := httptest.NewRecorder()
	ah.host.HTTPHandler().ServeHTTP(rec, req)
	return rec.Code, rec.Header(), rec.Body.String()
}

// sseFrame is one dispatched server-sent event.
type sseFrame struct {
	Event string
	Data  string
}

// parseSSEPayloads splits a transcript into dispatched frames. An event
// counts only when a blank line dispatched it, matching the wire contract.
func parseSSEPayloads(t *testing.T, raw string) []sseFrame {
	t.Helper()
	var frames []sseFrame
	var event string
	var data []string
	flush := func() {
		if len(data) == 0 {
			event = ""
			return
		}
		frames = append(frames, sseFrame{Event: event, Data: strings.Join(data, "\n")})
		event = ""
		data = nil
	}
	scanner := bufio.NewScanner(bytes.NewReader([]byte(raw)))
	scanner.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case line == "":
			flush()
		case strings.HasPrefix(line, ":"):
		default:
			field, value, ok := strings.Cut(line, ":")
			if !ok {
				continue
			}
			value = strings.TrimPrefix(value, " ")
			switch field {
			case "event":
				event = value
			case "data":
				data = append(data, value)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan client SSE: %v", err)
	}
	if len(data) > 0 || event != "" {
		t.Fatalf("client body ended with an undispatched SSE frame: %q", raw)
	}
	return frames
}

// chatChunkPayload is the client-visible OpenAI-legacy stream chunk shape the
// journeys assert on.
type chatChunkPayload struct {
	Choices []struct {
		Delta struct {
			Content   string `json:"content"`
			Refusal   string `json:"refusal"`
			ToolCalls []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
	} `json:"usage"`
}

func decodeChatChunks(t *testing.T, frames []sseFrame) []chatChunkPayload {
	t.Helper()
	var chunks []chatChunkPayload
	for _, frame := range frames {
		if frame.Data == "[DONE]" || frame.Data == "" {
			continue
		}
		var chunk chatChunkPayload
		if err := json.Unmarshal([]byte(frame.Data), &chunk); err != nil {
			t.Fatalf("client SSE payload is not a chat chunk: %v: %s", err, frame.Data)
		}
		chunks = append(chunks, chunk)
	}
	return chunks
}

func requireContains(t *testing.T, body, want string) {
	t.Helper()
	if !strings.Contains(body, want) {
		t.Fatalf("client body does not contain %q:\n%s", want, body)
	}
}
