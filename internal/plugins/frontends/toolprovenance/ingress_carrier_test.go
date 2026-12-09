package toolprovenance_test

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/anthropic"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/decodeqos"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openailegacy"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestIngressCarrierCertificate(t *testing.T) {
	const schema = `{"type":"object"}`
	for _, protocol := range []string{"chat", "responses", "messages"} {
		decl := carrierDeclaration(protocol, schema)
		for _, tc := range []struct {
			name, members, status string
		}{
			{"single", `,"tools":` + decl, "valid"},
			{"escaped", `,"t\u006fols":` + decl, "valid"},
			{"duplicate", `,"tools":[],"tools":` + decl, "invalid"},
			{"escaped duplicate", `,"tools":[],"tool\u0073":` + decl, "invalid"},
			{"case alias", `,"Tools":` + decl, "invalid"},
			{"unicode alias", `,"tool\u017f":` + decl, "invalid"},
			{"alias then exact", `,"TOOLS":[],"tools":` + decl, "invalid"},
			{"nested unrelated", `,"other":{"tools":[],"Tools":[]},"tools":` + decl, "valid"},
			{"absent", "", ""},
			{"empty", `,"tools":[]`, ""},
			{"schema duplicate", `,"tools":` + carrierDeclaration(protocol, `{"type":"object","x":1,"x":2}`), "invalid"},
		} {
			t.Run(protocol+"/"+tc.name, func(t *testing.T) {
				check := func(t *testing.T, call *aipapi.Call) {
					t.Helper()
					if tc.status == "" {
						if len(call.Tools) != 0 {
							t.Fatalf("got %d tools", len(call.Tools))
						}
						return
					}
					if len(call.Tools) != 1 {
						t.Fatalf("got %d tools", len(call.Tools))
					}
					for _, pin := range []bool{false, true} {
						want := ""
						if tc.status == "valid" {
							canonical := `{"name":"f","parameters":{"type":"object"}}`
							if pin {
								canonical = `{"description":"original","name":"f","parameters":{"type":"object"}}`
							}
							want = fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(canonical)))
						}
						if digest, status := call.Tools[0].OriginalSchemaDigest(pin); digest != want || status != tc.status {
							t.Fatalf("pin=%t certificate %q/%q; want %q/%q", pin, digest, status, want, tc.status)
						}
					}
				}
				body := carrierEnvelope(protocol, `[{"role":"user","content":"x"}]`, tc.members)
				call, err := directCarrierDecode(protocol, []byte(body))
				if err != nil {
					t.Fatal(err)
				}
				check(t, call)
				for _, mode := range []string{"buffered", "header", "compact", "exact"} {
					t.Run(mode, func(t *testing.T) {
						ctx := t.Context()
						wire := body
						if mode == "compact" || mode == "exact" {
							ctx = frontendpipe.WithCanonicalSpillLedger(ctx, spill.NewLedger())
							history := `[{"role":"user","content":"` + strings.Repeat("x", 2*spill.Threshold) + `"}]`
							if mode == "exact" {
								history = `[` + strings.Repeat(`{"role":"user","content":"`+strings.Repeat("x", 8192)+`"},`, 16) + `{"role":"user","content":"x"}]`
							}
							wire = carrierEnvelope(protocol, history, tc.members)
						}
						calls := 0
						h, path := carrierHandler(protocol, carrierExecutor{check: func(call *aipapi.Call) { calls++; check(t, call) }})
						if mode == "compact" {
							// Exact replay cannot fit the body under this retained-byte budget.
							limiter := decodeqos.New(1, spill.Threshold)
							switch h := h.(type) {
							case *openailegacy.Handler:
								h.DecodeAdmission = limiter
							case *openairesponses.Handler:
								h.DecodeAdmission = limiter
							case *anthropic.Handler:
								h.DecodeAdmission = limiter
							}
						}
						req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(wire))
						if mode == "header" {
							req.Header.Set(openailegacy.HeaderRouteSelector, "stub:m")
						}
						rec := httptest.NewRecorder()
						h.ServeHTTP(rec, req)
						if rec.Code != http.StatusOK || calls != 1 {
							t.Fatalf("HTTP %d calls=%d: %s", rec.Code, calls, rec.Body.String())
						}
					})
				}
			})
		}
		for _, bad := range []string{`{"tools":`, `{"tools":[]} {}`} {
			for _, capture := range []bool{false, true} {
				ctx := t.Context()
				if capture {
					ctx = frontendpipe.WithCanonicalSpillLedger(ctx, spill.NewLedger())
				}
				h, path := carrierHandler(protocol, carrierExecutor{check: func(*aipapi.Call) { t.Fatal("invalid body reached executor") }})
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(bad)))
				if rec.Code != http.StatusBadRequest {
					t.Fatalf("%s capture=%v HTTP %d", protocol, capture, rec.Code)
				}
				if _, err := directCarrierDecode(protocol, []byte(bad)); err == nil {
					t.Fatal("direct decode accepted malformed body")
				}
			}
		}
	}
}

func directCarrierDecode(protocol string, body []byte) (*aipapi.Call, error) {
	switch protocol {
	case "chat":
		d, err := openailegacy.DecodeChatRequest(body, openailegacy.DecodeOptions{RouteSelector: "stub:m"})
		if err != nil {
			return nil, err
		}
		return d.Call, nil
	case "responses":
		d, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{RouteSelector: "stub:m"})
		if err != nil {
			return nil, err
		}
		return d.Call, nil
	default:
		d, err := anthropic.DecodeMessageRequest(body, anthropic.DecodeOptions{RouteSelector: "stub:m"})
		if err != nil {
			return nil, err
		}
		return d.Call, nil
	}
}
