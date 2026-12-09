package stdhttp

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/infra/metrics"
)

func TestStackHTTPHandler_reportsFinalResponseOutcome(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		write      func(http.ResponseWriter)
		innerPanic any
		outerPanic bool
		status     int
		class      string
		aborted    bool
	}{
		{name: "implicit success", status: 200, class: "2xx"},
		{name: "deliberate abort", innerPanic: http.ErrAbortHandler, class: "other", aborted: true},
		{name: "informational only", write: func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusProcessing)
		}, innerPanic: http.ErrAbortHandler, class: "other", aborted: true},
		{name: "hijack", write: hijackForObservation, class: "other"},
		{name: "hijack panic", write: hijackForObservation, innerPanic: "unexpected", class: "other", aborted: true},
		{name: "outer panic before commit", outerPanic: true, status: 500, class: "5xx"},
		{name: "outer panic after commit", write: func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusOK)
		}, outerPanic: true, status: 200, class: "2xx", aborted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var logs bytes.Buffer
			reg := metrics.NewRegistry()
			stack := stackHTTPHandler(stackHTTPInput{
				Cfg: abortStackConfig(true), Log: slog.New(slog.NewJSONHandler(&logs, nil)),
				TraceGen: diag.NewTraceIDGenerator(), HTTPProm: metrics.RegisterHTTPMetrics(reg, false),
				Inner: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					if tc.write != nil {
						tc.write(w)
					}
					if tc.innerPanic != nil {
						panic(tc.innerPanic)
					}
				}),
				testOuterWrap: func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						next.ServeHTTP(w, r)
						if tc.outerPanic {
							panic("outer middleware failed")
						}
					})
				},
			})
			req := httptest.NewRequest(http.MethodGet, "/v1/test", nil)
			rec := &hijackResponseRecorder{ResponseRecorder: httptest.NewRecorder()}
			p := recoverServeHTTP(stack, rec, req)
			if (tc.aborted && p != http.ErrAbortHandler) || (!tc.aborted && p != nil) {
				t.Fatalf("escaped panic = %v; want transport abort: %v", p, tc.aborted)
			}
			access := 0
			for line := range strings.Lines(logs.String()) {
				var entry struct {
					Message string `json:"msg"`
					Status  int    `json:"status"`
					Aborted bool   `json:"aborted"`
				}
				if err := json.Unmarshal([]byte(line), &entry); err != nil {
					t.Fatal(err)
				}
				if entry.Message == "http.access" {
					access++
					if entry.Status != tc.status || entry.Aborted != tc.aborted {
						t.Errorf("access status=%d aborted=%v; want %d/%v", entry.Status, entry.Aborted, tc.status, tc.aborted)
					}
				}
			}
			if access != 1 {
				t.Errorf("access log entries=%d; want 1", access)
			}
			scrape := httptest.NewRecorder()
			metrics.MetricsHandler(reg, false).ServeHTTP(scrape, req)
			got := scrape.Body.String()
			wantStatus := `aip_http_requests_total{method="GET",route_group="/v1",status_class="` + tc.class + `"} 1`
			if !strings.Contains(got, wantStatus) || strings.Count(got, "aip_http_requests_total{") != 1 {
				t.Errorf("want exactly one HTTP status counter matching %s", wantStatus)
			}
			wantAbort := `aip_http_aborted_requests_total{method="GET",route_group="/v1"} 1`
			if strings.Contains(got, wantAbort) != tc.aborted {
				t.Errorf("abort counter should be present: %v", tc.aborted)
			}
		})
	}
}

func hijackForObservation(w http.ResponseWriter) {
	if h, ok := w.(http.Hijacker); ok {
		if _, _, err := h.Hijack(); err != nil {
			panic(err)
		}
		return
	}
	panic("test writer does not implement http.Hijacker")
}
