package diag

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPprofHandler_nilWhenEmpty(t *testing.T) {
	t.Parallel()
	if PprofHandler("") != nil || PprofHandler("   ") != nil {
		t.Fatal("expected nil handler for empty prefix")
	}
}

func TestPprofHandler_runtimeCPU(t *testing.T) {
	t.Parallel()
	h := PprofHandler("/debug/pprof")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/pprof/runtime-cpu", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var got map[string]float64
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"gc_seconds", "total_seconds", "idle_seconds"} {
		if value, ok := got[key]; !ok || value < 0 {
			t.Fatalf("missing or negative %s: %v", key, got)
		}
	}
}

func TestPprofHandler_index(t *testing.T) {
	t.Parallel()
	h := PprofHandler("/debug/pprof")
	if h == nil {
		t.Fatal("nil handler")
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/debug/pprof/", nil)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %q", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "goroutine") && !strings.Contains(body, "heap") {
		t.Fatalf("expected pprof index markers in body (len=%d)", len(body))
	}
}
