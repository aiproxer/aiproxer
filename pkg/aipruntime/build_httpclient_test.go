package aipruntime

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// recordingHTTPTransport answers upstream calls from canned payloads and
// records what it was asked to carry, so the test stays hermetic while
// proving the configured client is the one backends actually use.
type recordingHTTPTransport struct {
	mu        sync.Mutex
	chatHits  int
	chatHosts []string
	sawAuth   bool
}

func (r *recordingHTTPTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	body := `{"error":{"message":"unexpected upstream path"}}`
	status := http.StatusNotFound
	switch {
	case strings.HasSuffix(req.URL.Path, "/chat/completions"):
		r.chatHits++
		r.chatHosts = append(r.chatHosts, req.URL.Host)
		if req.Header.Get("Authorization") != "" {
			r.sawAuth = true
		}
		status = http.StatusOK
		body = `{"id":"chatcmpl-httpclient-test","object":"chat.completion","created":1700000000,` +
			`"model":"live-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],` +
			`"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`
	case strings.HasSuffix(req.URL.Path, "/models"):
		status = http.StatusOK
		body = `{"object":"list","data":[{"id":"live-model"}]}`
	}
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}

// TestBuild_HTTPClientReachesBackends proves Options.HTTPClient is threaded
// through host construction to the shared upstream client: a served chat
// turn must pass through the supplied transport (with the provider
// credential attached) instead of the standard client.
func TestBuild_HTTPClientReachesBackends(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "httpclient-test-key")
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	cfg := `server:
  address: "127.0.0.1:0"
routing:
  max_attempts: 1
  default_route: "upstream:live-model"
continuity:
  in_memory: true
  store: memory
logging:
  level: error
  format: text
diagnostics:
  enabled: false
plugins:
  frontends:
    - {id: openai-legacy, enabled: true, config: {}}
  backends:
    - kind: custom-openai-legacy-compatible
      id: upstream
      enabled: true
      config: {backend_prefix: upstream, base_url: "https://api.openai.com/v1"}
`
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	transport := &recordingHTTPTransport{}
	rt, err := Build(context.Background(), Options{
		ConfigPath: cfgPath,
		LogWriter:  io.Discard,
		HTTPClient: &http.Client{Transport: transport, Timeout: 30 * time.Second},
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close(context.Background()) })

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"live-model","max_tokens":16,"messages":[{"role":"user","content":"ping"}]}`))
	req.RemoteAddr = "127.0.0.1:4310"
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	rt.serveHost.HTTPHandler().ServeHTTP(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("chat turn status = %d, want 200: %s", resp.Code, resp.Body.String())
	}
	if !strings.Contains(resp.Body.String(), `"ok"`) {
		t.Fatalf("chat turn body = %s, want canned assistant content", resp.Body.String())
	}

	transport.mu.Lock()
	defer transport.mu.Unlock()
	if transport.chatHits == 0 {
		t.Fatal("supplied HTTPClient transport never saw the backend chat request")
	}
	for _, host := range transport.chatHosts {
		if host != "api.openai.com" {
			t.Fatalf("backend request host = %q, want the configured official origin", host)
		}
	}
	if !transport.sawAuth {
		t.Fatal("backend request carried no Authorization header through the supplied transport")
	}
}
