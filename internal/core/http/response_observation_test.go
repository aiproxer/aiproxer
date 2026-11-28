package http_test

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	corehttp "github.com/aiproxer/aiproxer/internal/core/http"
)

func TestResponseObservation_PanickingObserverDoesNotSuppressNext(t *testing.T) {
	t.Parallel()
	var scope corehttp.ResponseObservation
	r := scope.Attach(httptest.NewRequest(http.MethodGet, "/", nil))
	rr := &corehttp.ResponseStatusRecorder{ResponseWriter: httptest.NewRecorder(), Status: http.StatusOK}
	noop := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	corehttp.ObserveResponse(rr, r, noop, func(int, bool) { panic("first observer failed") })

	calls := 0
	corehttp.ObserveResponse(rr, r, noop, func(status int, aborted bool) {
		calls++
		if status != http.StatusOK || !aborted {
			t.Errorf("status=%d aborted=%v; want a committed 200 and abort", status, aborted)
		}
	})
	var logs bytes.Buffer
	scope.Finish(r.Context(), rr, true, slog.New(slog.NewTextHandler(&logs, nil)))
	if got := logs.String(); !strings.Contains(got, "http_response_observation") || strings.Contains(got, "first observer failed") {
		t.Errorf("want a safe observer-panic diagnostic, got %q", got)
	}
	if calls != 1 {
		t.Fatalf("healthy observer called %d times, want exactly one", calls)
	}
}
