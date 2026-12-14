package openresponses_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

const httpProvenanceToolDecl = `{"type":"function","name":"f","description":"original","parameters":{"type":"object"}}`

func checkHTTPProvenanceTool(t *testing.T, call *aipapi.Call) {
	t.Helper()
	if call == nil || len(call.Tools) != 1 {
		t.Fatalf("executor call = %+v, want one tool", call)
	}
	plain := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(`{"name":"f","parameters":{"type":"object"}}`)))
	pinned := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(`{"description":"original","name":"f","parameters":{"type":"object"}}`)))
	if digest, status := call.Tools[0].OriginalSchemaDigest(false); digest != plain || status != "valid" {
		t.Fatalf("plain certificate %q/%q, want %q/valid", digest, status, plain)
	}
	if digest, status := call.Tools[0].OriginalSchemaDigest(true); digest != pinned || status != "valid" {
		t.Fatalf("description-pinned certificate %q/%q, want %q/valid", digest, status, pinned)
	}
}

// TestHTTPToolProvenanceHandler exercises the frontendpipe HTTP path: the
// carrier fact comes from the original-body preflight/capture scan, including
// spill-capture requests whose decode body is a compact rewrite.
func TestHTTPToolProvenanceHandler(t *testing.T) {
	serve := func(t *testing.T, wire string, captured bool) (*orderingOpenResponsesExec, int) {
		t.Helper()
		exec := &orderingOpenResponsesExec{}
		h := openResponsesAuthedHandler(exec, nil)
		ctx := context.Background()
		if captured {
			ctx = frontendpipe.WithCanonicalSpillLedger(ctx, spill.NewLedger())
		}
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/openresponses/v1/responses", strings.NewReader(wire))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return exec, rec.Code
	}
	envelope := func(history, members string) string {
		return `{"model":"m","input":[{"type":"message","role":"user","content":"` + history + `"}]` + members + `}`
	}
	for _, captured := range []bool{false, true} {
		mode := "buffered"
		if captured {
			mode = "capture"
		}
		t.Run(mode+" single", func(t *testing.T) {
			history := "x"
			if captured {
				history = strings.Repeat("x", 2*spill.Threshold)
			}
			exec, code := serve(t, envelope(history, `,"tools":[`+httpProvenanceToolDecl+`]`), captured)
			if code != http.StatusOK {
				t.Fatalf("HTTP %d; executor calls=%d", code, exec.calls)
			}
			checkHTTPProvenanceTool(t, exec.lastCall)
		})
		t.Run(mode+" escaped", func(t *testing.T) {
			exec, code := serve(t, envelope("x", `,"t\u006fols":[`+httpProvenanceToolDecl+`]`), captured)
			if code != http.StatusOK {
				t.Fatalf("HTTP %d; executor calls=%d", code, exec.calls)
			}
			checkHTTPProvenanceTool(t, exec.lastCall)
		})
		t.Run(mode+" duplicate rejected", func(t *testing.T) {
			exec, code := serve(t, envelope("x", `,"tools":[],"tools":[`+httpProvenanceToolDecl+`]`), captured)
			if code == http.StatusOK || exec.calls != 0 {
				t.Fatalf("HTTP %d calls=%d, want rejection before executor", code, exec.calls)
			}
		})
		t.Run(mode+" alias rejected", func(t *testing.T) {
			exec, code := serve(t, envelope("x", `,"Tools":[],"tools":[`+httpProvenanceToolDecl+`]`), captured)
			if code == http.StatusOK || exec.calls != 0 {
				t.Fatalf("HTTP %d calls=%d, want rejection before executor", code, exec.calls)
			}
		})
	}
}
