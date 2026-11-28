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
	"testing"

	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/stdhttp"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
)

func TestLongContextNativeCacheUsage(t *testing.T) {
	for _, tc := range []struct {
		backend, model, baseSuffix, invoke, stream string
	}{
		{"anthropic", "claude-3-5-haiku-20241022", "", "/v1/messages", `event: message_start
 data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-3-5-haiku-20241022","content":[],"usage":{"input_tokens":50,"cache_read_input_tokens":30,"cache_creation_input_tokens":20,"output_tokens":0}}}

 event: content_block_start
 data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

 event: content_block_delta
 data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}

 event: content_block_stop
 data: {"type":"content_block_stop","index":0}

 event: message_delta
 data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}

 event: message_stop
 data: {"type":"message_stop"}

 `},
		{"openai-responses", "gpt-4o-mini", "/v1", "/v1/responses", `event: response.output_text.delta
 data: {"type":"response.output_text.delta","sequence_number":1,"item_id":"msg_1","output_index":0,"content_index":0,"delta":"ok"}

 event: response.completed
 data: {"type":"response.completed","sequence_number":2,"response":{"id":"resp_1","object":"response","status":"completed","model":"gpt-4o-mini","output":[{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok","annotations":[]}]}],"usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":30},"output_tokens":1,"total_tokens":101}}}

 data: [DONE]

 `},
	} {
		t.Run(tc.backend, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/models":
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprintf(w, `{"object":"list","has_more":false,"data":[{"id":%q,"display_name":%q,"object":"model","type":"model"}]}`, tc.model, tc.model)
				case tc.invoke:
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, strings.ReplaceAll(tc.stream, "\n ", "\n"))
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			t.Setenv("ANTHROPIC_API_KEY", "mock-provider-key")
			t.Setenv("OPENAI_API_KEY", "mock-provider-key")
			cfg := fmt.Sprintf(`server:
  address: "127.0.0.1:0"
routing:
  default_route: %q
continuity:
  in_memory: true
  store: memory
plugins:
  frontends:
    - id: openai-legacy
      enabled: true
      config: {}
  backends:
    - id: %s
      enabled: true
      config:
        base_url: %q
observability:
  metrics:
    enabled: true
    path: /metrics
    long_context:
      rules:
        - id: native-cache
          backend: %s
          model: %s
          tokens: 100
          boundary: above
          source:
            url: https://example.com/pricing
            retrieved_on: "2026-11-20"
            effective_model: %s
`, tc.backend+":"+tc.model, tc.backend, server.URL+tc.baseSuffix, tc.backend, tc.model, tc.model)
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
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(fmt.Sprintf(`{"model":%q,"stream":true,"max_tokens":64,"messages":[{"role":"user","content":"hello"}]}`, tc.backend+":"+tc.model)))
			req.Header.Set("Content-Type", "application/json")
			host.HTTPHandler().ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"content":"ok"`) {
				t.Fatalf("status=%d: %s", rec.Code, rec.Body)
			}
			scrape := httptest.NewRecorder()
			host.HTTPHandler().ServeHTTP(scrape, httptest.NewRequest(http.MethodGet, "/metrics", nil))
			var series []string
			for line := range strings.SplitSeq(scrape.Body.String(), "\n") {
				if strings.HasPrefix(line, "aip_long_context_samples_total{") {
					series = append(series, line)
				}
			}
			want := []string{`aip_long_context_samples_total{outcome="near",reason="",rule="native-cache"} 1`}
			if tc.backend == "anthropic" {
				want = append(want, `aip_long_context_samples_total{outcome="skipped",reason="incomplete_usage",rule="native-cache"} 1`)
			}
			if scrape.Code != http.StatusOK || !slices.Equal(series, want) {
				t.Fatalf("status=%d: unexpected long-context samples: %v", scrape.Code, series)
			}
		})
	}
}
