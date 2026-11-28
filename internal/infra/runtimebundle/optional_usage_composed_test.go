package runtimebundle_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/largebody"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/infra/controlplane/ledgerstore"
	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/pluginreg"
	"github.com/aiproxer/aiproxer/internal/stdhttp"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	cp "github.com/aiproxer/aiproxer/pkg/aipsdk/controlplane"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/usage"
	"gopkg.in/yaml.v3"
)

type optionalUsageGateStore struct {
	*ledgerstore.MemoryStore
	entered chan cp.Event
	release chan struct{}
	once    sync.Once
	calls   atomic.Int32
	secure  atomic.Int32
	delay   time.Duration
	fault   bool
}

func (s *optionalUsageGateStore) Append(ctx context.Context, ev cp.Event) (cp.RecordResult, error) {
	if ev.Category != cp.CategoryUsage || !strings.HasPrefix(ev.SourceEventKey, "usage:") {
		if strings.HasPrefix(ev.SourceEventKey, "secure-usage:") {
			s.secure.Add(1)
		}
		return s.MemoryStore.Append(ctx, ev)
	}
	if s.calls.Add(1) == 1 {
		s.entered <- ev
		select {
		case <-s.release:
		case <-ctx.Done():
			return cp.RecordResult{}, ctx.Err()
		}
	}
	if s.delay > 0 {
		timer := time.NewTimer(s.delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return cp.RecordResult{}, ctx.Err()
		}
	}
	if s.fault {
		return cp.RecordResult{}, errors.New("fixture usage append failure")
	}
	return s.MemoryStore.Append(ctx, ev)
}

func (s *optionalUsageGateStore) unblock() { s.once.Do(func() { close(s.release) }) }

type optionalUsageWarningLog struct {
	totals chan map[string]uint64
}

func (l optionalUsageWarningLog) Write(p []byte) (int, error) {
	var record struct {
		Message  string `json:"msg"`
		Full     uint64 `json:"queue_full"`
		Oversize uint64 `json:"event_too_large"`
	}
	if err := json.Unmarshal(p, &record); err == nil && record.Message == "optional_usage_unattempted_loss" {
		select {
		case l.totals <- map[string]uint64{"queue_full": record.Full, "event_too_large": record.Oversize}:
		default:
		}
	}
	return len(p), nil
}

type optionalUsageHostTest struct {
	host          *runtimebundle.Host
	store         *optionalUsageGateStore
	warnings      chan map[string]uint64
	openCanonical atomic.Int32
	openWire      atomic.Int32
}

func newOptionalUsageHostTest(t testing.TB, async bool) *optionalUsageHostTest {
	t.Helper()
	mem, err := ledgerstore.NewMemoryStore(ledgerstore.MemoryConfig{StoreID: "optional-usage-fixture"})
	if err != nil {
		t.Fatal(err)
	}
	f := &optionalUsageHostTest{
		store:    &optionalUsageGateStore{MemoryStore: mem, entered: make(chan cp.Event, 1), release: make(chan struct{})},
		warnings: make(chan map[string]uint64, 8),
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"gpt-4o"}]}`)
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintln(w, `data: {"id":"chatcmpl-optional","object":"chat.completion.chunk","created":1000,"model":"gpt-4o","choices":[{"index":0,"delta":{"content":"optional-ok"},"finish_reason":"stop"}]}`)
			_, _ = fmt.Fprintln(w)
			_, _ = fmt.Fprintln(w, `data: {"id":"chatcmpl-optional","object":"chat.completion.chunk","created":1000,"model":"gpt-4o","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`)
			_, _ = fmt.Fprint(w, "\ndata: [DONE]\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	path := filepath.Join(t.TempDir(), "optional-usage.yaml")
	body := fmt.Sprintf(`server:
  address: "127.0.0.1:0"
  large_payload_fast_path:
    enabled: true
    threshold_bytes: 1024
    memory_spool_bytes: 32768
    max_inflight_spool_bytes: 1048576
    max_semantic_fact_bytes: 16384
    spool_dir: %q
routing:
  max_attempts: 3
  default_route: "wire-backend:gpt-4o"
continuity:
  in_memory: true
  store: memory
logging:
  level: warn
  format: json
control_plane:
  enabled: true
  async_optional_usage: %t
  store: sqlite
  sqlite_path: unused.sqlite
  recording_policy: best_effort
observability:
  metrics:
    enabled: false
plugins:
  frontends:
    - id: openai-legacy
      enabled: true
      config: {}
  backends:
    - kind: custom-openai-legacy-compatible
      id: wire-backend
      enabled: true
      config:
        backend_prefix: wire-backend
        base_url: %q
  features:
    - id: tool-call-repair
      enabled: false
`, t.TempDir(), async, upstream.URL+"/v1")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	f.host, err = runtimebundle.BuildOptionalUsageHostForTest(t.Context(), runtimebundle.BuildHostInput{
		ConfigPath: path, Mandatory: aipsdk.StandardDistributionRequirements(), LogWriter: optionalUsageWarningLog{totals: f.warnings},
		HandlerComposer: stdhttp.ComposeStandardHTTP,
		RegistrySetup: func(reg *pluginreg.Registry) error {
			return reg.WrapLifecycleBackend("custom-openai-legacy-compatible", func(orig pluginreg.ContextLifecycleBackendFactory) pluginreg.ContextLifecycleBackendFactory {
				return func(ctx context.Context, id string, n yaml.Node, client *http.Client, deps pluginreg.BackendFactoryDeps) (pluginreg.BackendBuildResult, error) {
					res, err := orig(ctx, id, n, client, deps)
					if err != nil {
						return res, err
					}
					if open := res.Backend.Open; open != nil {
						res.Backend.Open = func(ctx context.Context, call aipapi.Call, candidate routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
							f.openCanonical.Add(1)
							return open(ctx, call, candidate)
						}
					}
					if open := res.Backend.OpenWire; open != nil {
						res.Backend.OpenWire = func(ctx context.Context, request largebody.WireOpenRequest) (aipapi.ManagedEventStream, error) {
							f.openWire.Add(1)
							return open(ctx, request)
						}
					}
					return res, nil
				}
			})
		},
	}, f.store)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		f.store.unblock()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := f.host.Close(ctx); err != nil {
			t.Errorf("close optional host fixture: %v", err)
		}
	})
	return f
}

func (f *optionalUsageHostTest) respond(ctx context.Context, wire bool) *httptest.ResponseRecorder {
	payload := "short"
	if wire {
		payload = strings.Repeat("x", 1600)
	}
	body := fmt.Sprintf(`{"model":"gpt-4o","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":%q}]}`, payload)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	f.host.HTTPHandler().ServeHTTP(recorder, req)
	return recorder
}

func (f *optionalUsageHostTest) request(ctx context.Context, wire bool) <-chan *httptest.ResponseRecorder {
	result := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		result <- f.respond(ctx, wire)
	}()
	return result
}

func waitOptionalUsageResponse(t testing.TB, result <-chan *httptest.ResponseRecorder) {
	t.Helper()
	select {
	case response := <-result:
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "optional-ok") {
			t.Fatalf("unexpected response HTTP %d: %s", response.Code, response.Body.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("request did not finish while the optional append was held")
	}
}

func TestOptionalUsageStockComposedCompletion(t *testing.T) {
	for _, wire := range []bool{false, true} {
		for _, async := range []bool{false, true} {
			t.Run(fmt.Sprintf("wire=%t/async=%t", wire, async), func(t *testing.T) {
				f := newOptionalUsageHostTest(t, async)
				result := f.request(t.Context(), wire)
				var sample cp.Event
				select {
				case sample = <-f.store.entered:
				case <-time.After(2 * time.Second):
					t.Fatal("stock optional usage did not reach the ledger")
				}
				var wantWire int32
				if wire {
					wantWire = 1
				}
				if f.openWire.Load() != wantWire || f.openCanonical.Load() != 1-wantWire {
					t.Fatalf("unexpected route counts wire=%d canonical=%d", f.openWire.Load(), f.openCanonical.Load())
				}
				if !async {
					select {
					case <-result:
						t.Fatal("default completion returned before its synchronous append")
					case <-time.After(40 * time.Millisecond):
					}
					f.store.unblock()
				}
				waitOptionalUsageResponse(t, result)
				if f.store.secure.Load() == 0 {
					t.Fatal("completion did not include synchronous secure-session usage")
				}
				if !async {
					return
				}
				waitOptionalUsageResponse(t, f.request(t.Context(), !wire))
				if f.store.calls.Load() != 1 {
					t.Fatal("latch did not hold the single owned append worker")
				}
				if !wire {
					return
				}
				observer := runtimebundle.OptionalUsageObserverForTest(f.host)
				err := observer.OnUsage(t.Context(), usage.Event{
					TraceID: "synthetic-overlimit", ALegID: sample.Correlation.ALegID, BLegID: "synthetic-b", SessionID: "synthetic-session",
					BackendID: "wire-backend", FrontendID: strings.Repeat("z", 65<<10), Model: "gpt-4o", AttemptSeq: 1, RecordedAt: time.Unix(1000, 0).UTC(),
					Scope: sample.Scope.Principal, InputTokens: 3, OutputTokens: 2, TotalTokens: 5,
				})
				if err != nil {
					t.Fatal(err)
				}
				for range 15 {
					waitOptionalUsageResponse(t, f.request(t.Context(), false))
				}
				timingOut := time.After(2 * time.Second)
				for {
					select {
					case totals := <-f.warnings:
						if totals["queue_full"] == 1 && totals["event_too_large"] == 1 {
							f.store.unblock()
							join, cancel := context.WithTimeout(context.Background(), 5*time.Second)
							defer cancel()
							if err := f.host.Close(join); err != nil {
								t.Fatalf("drain accepted usage: %v", err)
							}
							if got := f.store.calls.Load(); got != 16 {
								t.Fatalf("usage appends after bounded drain = %d, want 16", got)
							}
							return
						}
					case <-timingOut:
						t.Fatal("metrics-off reporter did not expose both drop reasons during blocked append")
					}
				}
			})
		}
	}
}

func BenchmarkOptionalUsageStockComposedCompletion(b *testing.B) {
	for _, profile := range []struct {
		name  string
		delay time.Duration
		fault bool
	}{
		{name: "healthy"},
		{name: "blocked", delay: 3 * time.Millisecond},
		{name: "faulted", delay: 3 * time.Millisecond, fault: true},
	} {
		for _, async := range []bool{false, true} {
			b.Run(fmt.Sprintf("%s/async=%t", profile.name, async), func(b *testing.B) {
				f := newOptionalUsageHostTest(b, async)
				f.store.delay, f.store.fault = profile.delay, profile.fault
				f.store.unblock()
				b.ReportAllocs()
				for b.Loop() {
					response := f.respond(b.Context(), false)
					if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "optional-ok") {
						b.Fatalf("unexpected response HTTP %d: %s", response.Code, response.Body.String())
					}
				}
				join, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := f.host.Close(join); err != nil {
					b.Fatal(err)
				}
				attempts := int(f.store.calls.Load())
				if attempts > b.N || (!async && attempts != b.N) {
					b.Fatalf("attempted %d appends for %d completions", attempts, b.N)
				}
				b.ReportMetric(float64(attempts)/float64(b.N), "append_attempts/op")
				b.ReportMetric(float64(b.N-attempts)/float64(b.N), "unattempted/op")
			})
		}
	}
}
