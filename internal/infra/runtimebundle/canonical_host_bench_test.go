package runtimebundle_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/stdhttp"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
)

const matchedHostEventStream = `event: response.created
data: {"type":"response.created","response":{"id":"resp_bench","object":"response","model":"gpt-4o","status":"in_progress"}}

event: response.output_text.delta
data: {"type":"response.output_text.delta","item_id":"msg_bench","output_index":0,"content_index":0,"delta":"bench-ok"}

event: response.completed
data: {"type":"response.completed","response":{"id":"resp_bench","object":"response","created_at":1715620000,"model":"gpt-4o","status":"completed","output":[{"type":"message","id":"msg_bench","role":"assistant","status":"completed","content":[{"type":"output_text","text":"bench-ok"}]}]}}

data: [DONE]

`

// BenchmarkMatchedCanonicalHost measures the standard host's HTTP request plane
// through a real loopback Responses backend, including upload and SSE completion.
func BenchmarkMatchedCanonicalHost(b *testing.B) {
	for _, kib := range []int{32, 1024, 5120, 20480} {
		b.Run(fmt.Sprintf("%dKiB", kib), func(b *testing.B) {
			host, upstreamCalls := matchedCanonicalHost(b, kib)
			payload := matchedHostPayload(b, kib<<10)
			b.SetBytes(int64(len(payload)))
			b.ReportAllocs()
			for b.Loop() {
				req := httptest.NewRequestWithContext(b.Context(), http.MethodPost, "/openresponses/v1/responses", strings.NewReader(payload))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				host.HTTPHandler().ServeHTTP(rec, req)
				if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "bench-ok") {
					b.Fatalf("unexpected result %d %s", rec.Code, rec.Body.String())
				}
			}
			if upstreamCalls.Load() != int64(b.N) {
				b.Fatalf("upstream calls=%d want %d", upstreamCalls.Load(), b.N)
			}
		})
	}
}

// matchedCanonicalHost builds the standard host against a loopback Responses
// backend that requires at least kib KiB of input. Shared by the benchmark
// above and the #2554 allocation-budget test.
func matchedCanonicalHost(tb testing.TB, kib int) (*runtimebundle.Host, *atomic.Int64) {
	tb.Helper()
	var upstreamCalls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"gpt-4o"}]}`)
		case "/v1/responses":
			n, err := io.Copy(io.Discard, r.Body)
			if err != nil || n < int64(kib<<10)-64 {
				http.Error(w, "invalid input", http.StatusBadRequest)
				return
			}
			upstreamCalls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, matchedHostEventStream)
		default:
			http.NotFound(w, r)
		}
	}))
	tb.Cleanup(upstream.Close)
	cfgPath := filepath.Join(tb.TempDir(), "bench.yaml")
	cfg := fmt.Sprintf(`server:
  address: "127.0.0.1:0"
  max_request_body_bytes: 33554432
routing:
  max_attempts: 1
  default_route: "wire-a:gpt-4o"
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
    - id: openresponses
      enabled: true
      config: {}
  backends:
    - kind: custom-openai-responses-compatible
      id: wire-a
      enabled: true
      config:
        backend_prefix: wire-a
        base_url: %q
  features:
    - id: tool-call-repair
      enabled: false
`, upstream.URL+"/v1")
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		tb.Fatal(err)
	}
	in := runtimebundle.BuildHostInput{ConfigPath: cfgPath, Mandatory: aipsdk.StandardDistributionRequirements(), LogWriter: io.Discard, HandlerComposer: stdhttp.ComposeStandardHTTP}
	host, err := runtimebundle.BuildHost(tb.Context(), in)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		if err := host.Close(context.Background()); err != nil {
			tb.Error(err)
		}
	})
	return host, &upstreamCalls
}

func matchedHostPayload(tb testing.TB, target int) string {
	tb.Helper()
	prefix, suffix := `{"model":"gpt-4o","stream":true,"store":false,"input":`, `}`
	partPrefix, partSuffix := `"`, `"`
	parts := 1
	if target == 20<<20 {
		parts = 4
		prefix += `[`
		suffix = `]}`
		partPrefix = `{"role":"user","content":"`
		partSuffix = `"}`
	}
	pad := target - len(prefix) - len(suffix) - parts*(len(partPrefix)+len(partSuffix)) - (parts - 1)
	var body strings.Builder
	body.Grow(target)
	body.WriteString(prefix)
	for i := 0; i < parts; i++ {
		if i != 0 {
			body.WriteByte(',')
		}
		body.WriteString(partPrefix)
		n := pad / parts
		if i == 0 {
			n += pad % parts
		}
		body.WriteString(strings.Repeat("a", n))
		body.WriteString(partSuffix)
	}
	body.WriteString(suffix)
	if body.Len() != target {
		tb.Fatal("bad fixture size")
	}
	return body.String()
}
