package metrics

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestHTTPMetricsMiddleware_abortedRequest_countsCrashWithoutRewritingStatus(t *testing.T) {
	t.Parallel()
	m := RegisterHTTPMetrics(NewRegistry(), false)

	abort := m.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		fl, ok := w.(http.Flusher)
		if !ok {
			panic("test response writer is not a Flusher")
		}
		fl.Flush()
		panic(http.ErrAbortHandler)
	}))
	p := func() (p any) {
		defer func() { p = recover() }()
		abort.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/responses", nil))
		return nil
	}()
	if p != http.ErrAbortHandler {
		t.Fatalf("panic=%v want http.ErrAbortHandler", p)
	}

	normal := m.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	normal.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/responses", nil))

	if got := testutil.ToFloat64(m.abortedTotal.WithLabelValues(http.MethodGet, "/v1")); got != 1 {
		t.Fatalf("aborted requests=%v want 1 (only the panicking request)", got)
	}
	if got := testutil.ToFloat64(m.requestsTotal.WithLabelValues(http.MethodGet, "2xx", "/v1")); got != 2 {
		t.Fatalf("2xx requests=%v want 2 (the committed 200 stays truthful)", got)
	}
	if got := testutil.ToFloat64(m.requestsTotal.WithLabelValues(http.MethodGet, "5xx", "/v1")); got != 0 {
		t.Fatalf("5xx requests=%v want 0 (the abort must not rewrite the committed status)", got)
	}
}
