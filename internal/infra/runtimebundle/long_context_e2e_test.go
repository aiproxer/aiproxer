package runtimebundle_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/stdhttp"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	sdkreload "github.com/aiproxer/aiproxer/pkg/aipsdk/configreload"
)

func TestLongContextDoesNotChangeUpstreamRequest(t *testing.T) {
	var calls atomic.Int32
	var captured atomic.Pointer[string]
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Path {
		case "/v1/models":
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"mock-model"}]}`)
		case "/v1/chat/completions":
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, "read body", 500)
				return
			}
			captured.Store(new(string(body)))
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":null}]}\n\n"+
				"data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"+
				"data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"choices\":[],\"usage\":{\"prompt_tokens\":101,\"completion_tokens\":1,\"total_tokens\":102}}\n\ndata: [DONE]\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	const rule = `    long_context:
      rules:
        - id: api-rule
          backend: mock-api
          model: mock-model
          tokens: 100
          boundary: above
          source:
            url: https://example.com/pricing
            retrieved_on: "2026-11-20"
            effective_model: mock-model
`
	var baseline string
	for _, enable := range []bool{false, true} {
		t.Run(fmt.Sprintf("enabled=%t", enable), func(t *testing.T) {
			cfg := fmt.Sprintf(`server:
  address: "127.0.0.1:0"
routing:
  default_route: "mock-api:mock-model"
continuity:
  in_memory: true
  store: memory
plugins:
  frontends:
    - id: openai-legacy
      enabled: true
      config: {}
  backends:
    - kind: custom-openai-legacy-compatible
      id: mock-api
      enabled: true
      config:
        backend_prefix: mock-api
        base_url: %q
observability:
  metrics:
    enabled: true
    path: /metrics
`, upstream.URL+"/v1")
			if enable {
				cfg += rule
			}
			path := filepath.Join(t.TempDir(), "proxy.yaml")
			if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
				t.Fatal(err)
			}
			host, err := runtimebundle.BuildHost(t.Context(), runtimebundle.BuildHostInput{
				ConfigPath: path, Mandatory: aipsdk.StandardDistributionRequirements(), LogWriter: io.Discard, HandlerComposer: stdhttp.ComposeStandardHTTP,
			})
			if err != nil {
				t.Fatal(err)
			}
			hostServeCleanup(t, host)
			if enable {
				candidate := strings.Replace(cfg, "tokens: 100", "tokens: 200", 1)
				next := path + ".next"
				if err := os.WriteFile(next, []byte(candidate), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(next, path); err != nil {
					t.Fatal(err)
				}
				res := host.Reload(t.Context(), sdkreload.Trigger{Kind: sdkreload.TriggerAPI})
				if res.Category != sdkreload.ResultRestartRequired || !slices.Contains(res.RestartFields, "observability.metrics.long_context") {
					t.Fatalf("expected restart-required rule change, got %+v", res)
				}
			}
			start := calls.Load()
			captured.Store(nil)
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"mock-api:mock-model","stream":true,"messages":[{"role":"user","content":"hello"}]}`))
			req.Header.Set("Content-Type", "application/json")
			host.HTTPHandler().ServeHTTP(rec, req)
			body := captured.Load()
			if rec.Code != http.StatusOK || calls.Load()-start != 1 || body == nil {
				t.Fatalf("status=%d upstream calls=%d response=%s", rec.Code, calls.Load()-start, rec.Body)
			}
			if !enable {
				baseline = *body
			} else if *body != baseline {
				t.Fatalf("upstream body changed: got %q, want %q", *body, baseline)
			}
			scrape := httptest.NewRecorder()
			host.HTTPHandler().ServeHTTP(scrape, httptest.NewRequest(http.MethodGet, "/metrics", nil))
			if scrape.Code != http.StatusOK || calls.Load()-start != 1 {
				t.Fatalf("scrape status=%d, upstream calls=%d", scrape.Code, calls.Load()-start)
			}
			const metric = "aip_long_context_samples_total"
			if enable {
				if !strings.Contains(scrape.Body.String(), metric+`{outcome="above",reason="",rule="api-rule"} 1`+"\n") {
					t.Fatalf("expected one above sample, got %s", scrape.Body)
				}
			} else if strings.Contains(scrape.Body.String(), metric) {
				t.Fatal("disabled observer emitted a metric")
			}
		})
	}
}
