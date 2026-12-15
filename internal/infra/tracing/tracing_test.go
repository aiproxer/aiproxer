package tracing

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	corehttp "github.com/aiproxer/aiproxer/internal/core/http"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestInit_tracingDisabled(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{}
	res, err := Init(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if res.Active {
		t.Fatal("expected tracing inactive")
	}
	if err := res.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestCoarsePathGroup_spanPath(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		path string
		want string
	}{
		{"empty", "", "/"},
		{"root", "/", "/"},
		{"v1_nested", "/v1/foo/bar", "/v1"},
		{"v1_exact", "/v1", "/v1"},
		{"unknown_single_segment_buckets_to_other", "/longsegment-only", "/other"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := corehttp.CoarsePathGroup(tc.path); got != tc.want {
				t.Fatalf("CoarsePathGroup(%q)=%q want %q", tc.path, got, tc.want)
			}
		})
	}
}

func Test_spanName_coarse(t *testing.T) {
	t.Parallel()
	r, err := http.NewRequest(http.MethodPost, "/v1/responses", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := spanName(r); got != "POST /v1" {
		t.Fatalf("spanName = %q", got)
	}
}

func Test_spanName_unknownMethodBucketsToOther(t *testing.T) {
	t.Parallel()
	r, err := http.NewRequest("BREW", "/v1/responses", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := spanName(r); got != "other /v1" {
		t.Fatalf("spanName = %q want %q", got, "other /v1")
	}
}

// TestInit_tracingEnabled_installsProvidersAndPropagator locks the enabled-tracing path of
// [Init]: it must install an sdk trace provider and the tracecontext+baggage propagator on the
// global OpenTelemetry handles. Migrated from stdhttp.TestRun_initializesTracingAndOutboundPropagation
// when the orphaned stdhttp.Run convenience wrapper was removed (arch review Phase 1 Task 1.1);
// BuildHost calls this same Init for the canonical serve path.
func TestInit_tracingEnabled_installsProvidersAndPropagator(t *testing.T) { //nolint:paralleltest // mutates global OpenTelemetry providers
	originalProvider := otel.GetTracerProvider()
	originalPropagator := otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(originalProvider)
		otel.SetTextMapPropagator(originalPropagator)
	})
	cfg := &config.Config{
		Observability: config.ObservabilityConfig{
			Tracing: config.TracingConfig{Enabled: true},
		},
	}
	res, err := Init(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Active {
		t.Fatal("expected tracing active")
	}
	if _, ok := otel.GetTracerProvider().(*sdktrace.TracerProvider); !ok {
		t.Fatalf("expected sdk tracer provider, got %T", otel.GetTracerProvider())
	}
	got := slices.Clone(otel.GetTextMapPropagator().Fields())
	want := []string{"traceparent", "tracestate", "baggage"}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("expected tracecontext+baggage propagator fields, got %v", got)
	}
	if err := res.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// installSpanRecorder swaps the global tracer provider for an in-memory
// recorder and restores it on cleanup. Mutates global OpenTelemetry state,
// so callers must not run in parallel.
func installSpanRecorder(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	original := otel.GetTracerProvider()
	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		otel.SetTracerProvider(original)
		_ = tp.Shutdown(context.Background())
	})
	return recorder
}

func assertSpanHasNoSecret(t *testing.T, span sdktrace.ReadOnlySpan, secret string) {
	t.Helper()
	for _, kv := range span.Attributes() {
		if strings.Contains(kv.Value.AsString(), secret) {
			t.Fatalf("span %q attribute %s leaks query secret: %q", span.Name(), kv.Key, kv.Value.AsString())
		}
	}
}

// otelhttp 0.73 records url.query on server spans by default, redacting only
// a fixed key set: a Gemini-style ?key= value would reach the collector.
// HTTPMiddleware must strip the query before the span is created and restore
// it for downstream handlers.
func TestHTTPMiddleware_queryNeverReachesSpanAttributes(t *testing.T) { //nolint:paralleltest // mutates global OpenTelemetry providers
	recorder := installSpanRecorder(t)
	var downstreamRawQuery string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downstreamRawQuery = r.URL.RawQuery
		w.WriteHeader(http.StatusOK)
	})
	handler := HTTPMiddleware(true, "aipstd", next)
	req := httptest.NewRequest(http.MethodPost, "https://example.test/v1beta/models?key=SECRET&x=1", nil)
	handler.ServeHTTP(httptest.NewRecorder(), req)

	if downstreamRawQuery != "key=SECRET&x=1" {
		t.Fatalf("downstream raw query = %q, want original query preserved", downstreamRawQuery)
	}
	if req.URL.RawQuery != "key=SECRET&x=1" {
		t.Fatalf("caller request raw query mutated: %q", req.URL.RawQuery)
	}
	spans := recorder.Ended()
	if len(spans) != 1 {
		t.Fatalf("ended spans = %d, want 1", len(spans))
	}
	if got := spans[0].Name(); got != "POST /v1beta" {
		t.Fatalf("server span name = %q, want custom formatter name %q", got, "POST /v1beta")
	}
	for _, kv := range spans[0].Attributes() {
		if kv.Key == "url.query" {
			t.Fatalf("server span carries url.query attribute: %q", kv.Value.AsString())
		}
	}
	assertSpanHasNoSecret(t, spans[0], "SECRET")
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// otelhttp 0.73 records url.full (including the query) on client spans,
// redacting only a fixed key set. WrapTransport must strip the query before
// the span is created and restore it before the real RoundTripper runs.
// Client span names follow the 0.73 semconv default (bare method).
func TestWrapTransport_queryNeverReachesSpanAttributes(t *testing.T) { //nolint:paralleltest // mutates global OpenTelemetry providers
	recorder := installSpanRecorder(t)
	var upstreamRawQuery string
	base := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		upstreamRawQuery = r.URL.RawQuery
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("")),
			Request:    r,
		}, nil
	})
	rt := WrapTransport(true, base)
	req := httptest.NewRequest(http.MethodGet, "https://upstream.example/v1/models?key=SECRET", nil)
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	if upstreamRawQuery != "key=SECRET" {
		t.Fatalf("upstream raw query = %q, want original query preserved", upstreamRawQuery)
	}
	if req.URL.RawQuery != "key=SECRET" {
		t.Fatalf("caller request raw query mutated: %q", req.URL.RawQuery)
	}
	spans := recorder.Ended()
	if len(spans) != 1 {
		t.Fatalf("ended spans = %d, want 1", len(spans))
	}
	if got := spans[0].Name(); got != "GET" {
		t.Fatalf("client span name = %q, want 0.73 semconv name %q", got, "GET")
	}
	assertSpanHasNoSecret(t, spans[0], "SECRET")
	foundFull := false
	for _, kv := range spans[0].Attributes() {
		if kv.Key == "url.full" {
			foundFull = true
			if got := kv.Value.AsString(); got != "https://upstream.example/v1/models" {
				t.Fatalf("url.full = %q, want query-free URL", got)
			}
		}
	}
	if !foundFull {
		t.Fatal("client span has no url.full attribute")
	}
}
