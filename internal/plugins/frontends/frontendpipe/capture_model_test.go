package frontendpipe

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/decodeqos"
)

// TestCanonicalCaptureExposesScannedModel proves the capture path reads the
// top-level model from the scan it already runs: inline tails take the span
// from the retained bytes, spilled bodies read only the recorded extent, and a
// model after a spilled block is still exact.
func TestCanonicalCaptureExposesScannedModel(t *testing.T) {
	t.Parallel()
	big := strings.Repeat("x", 3*spill.Threshold)
	for _, tc := range []struct {
		name    string
		body    string
		want    string
		chunked bool
		spill   bool
	}{
		{name: "inline", body: `{"model":"wire-backend:inline","input":"short"}`, want: "wire-backend:inline"},
		{name: "spilled head", body: `{"model":"wire-backend:head","input":"` + big + `"}`, want: "wire-backend:head", spill: true},
		{name: "spilled tail", body: `{"input":"` + big + `","model":"wire-backend:tail"}`, want: "wire-backend:tail", spill: true},
		{name: "spilled tail chunked", body: `{"input":"` + big + `","model":"wire-backend:tail"}`, want: "wire-backend:tail", spill: true, chunked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ledger := spill.NewLedger()
			session := spill.NewSession(ledger, nil)
			t.Cleanup(session.Close)
			retained := &retainedBody{limiter: decodeqos.New(1, 4*spill.Threshold)}
			t.Cleanup(retained.close)

			body := []byte(tc.body)
			req := httptest.NewRequest(http.MethodPost, "/v1/create", bytes.NewReader(body))
			req.ContentLength = int64(len(body))
			if tc.chunked {
				req.ContentLength = -1
			}
			captured, err := captureCanonical(t.Context(), httptest.NewRecorder(), req, int64(len(body))+1, session, nil, retained)
			if err != nil {
				t.Fatalf("capture: %v", err)
			}
			if got, want := len(captured.blocks) != 0, tc.spill; got != want {
				t.Fatalf("spilled = %t, want %t (%d blocks)", got, want, len(captured.blocks))
			}
			model := captured.requestModel(t.Context())
			if !model.ok || model.value != tc.want {
				t.Fatalf("model = %+v, want %q", model, tc.want)
			}
		})
	}
}

// TestCanonicalCaptureModelAbsentOrNotAString pins the route fallback side of
// the capture scan: absence and non-string members are known-but-empty, so the
// route resolution keeps its default-route behavior rather than a body decode.
func TestCanonicalCaptureLargeModelUsesExactDecodeFallback(t *testing.T) {
	t.Parallel()
	ledger := spill.NewLedger()
	session := spill.NewSession(ledger, nil)
	t.Cleanup(session.Close)
	retained := &retainedBody{}
	t.Cleanup(retained.close)
	body := []byte(`{"model":"stub:` + strings.Repeat("x", 3*spill.Threshold) + `"}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/create", bytes.NewReader(body))
	captured, err := captureCanonical(t.Context(), httptest.NewRecorder(), req, int64(len(body))+1, session, nil, retained)
	if err != nil || len(captured.blocks) == 0 {
		t.Fatalf("expected spilled model: %v", err)
	}
	if got := captured.requestModel(t.Context()); got.ok {
		t.Fatal("oversized spilled value must use exact decode fallback")
	}
}

func TestCanonicalCaptureModelAbsentOrNotAString(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		body string
		want bodyModel
	}{
		{body: `{"input":"x"}`, want: bodyModel{ok: true}},
		{body: `{"model":null}`, want: bodyModel{ok: true}},
		{body: `{"model":42}`, want: bodyModel{ok: true}},
		{body: `{"model":"stub:first","model":{"nested":"x"}}`, want: bodyModel{ok: true}},
		{body: `{"model":"stub:first","model":["x"]}`, want: bodyModel{ok: true}},
		{body: `{"model":null,"model":"stub:last"}`, want: bodyModel{value: "stub:last", ok: true}},
		{body: `{"model":"  wire-backend:trimmed  "}`, want: bodyModel{value: "wire-backend:trimmed", ok: true}},
	} {
		t.Run(tc.body, func(t *testing.T) {
			t.Parallel()
			ledger := spill.NewLedger()
			session := spill.NewSession(ledger, nil)
			t.Cleanup(session.Close)
			retained := &retainedBody{}
			body := []byte(tc.body)
			req := httptest.NewRequest(http.MethodPost, "/v1/create", bytes.NewReader(body))
			req.ContentLength = int64(len(body))
			captured, err := captureCanonical(t.Context(), httptest.NewRecorder(), req, int64(len(body))+1, session, nil, retained)
			if err != nil {
				t.Fatalf("capture: %v", err)
			}
			if got := captured.requestModel(t.Context()); got != tc.want {
				t.Fatalf("model = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestCanonicalCaptureScannedModelRawParity pins the raw evidence behind
// requestModel to the historical map-decode semantics: exact decoded key,
// last duplicate wins, non-string values recorded verbatim, absent member
// known-empty.
func TestCanonicalCaptureScannedModelRawParity(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		body string
		want string // empty means absent (known, nil raw).
	}{
		{body: `{"model":"m","input":"x"}`, want: `"m"`},
		{body: `{"model":42,"input":"x"}`, want: `42`},
		{body: `{"model":null,"input":"x"}`, want: `null`},
		{body: `{"model":"stub:first","model":{"nested":"x"},"input":"x"}`, want: `{"nested":"x"}`},
		{body: `{"model":null,"model":"stub:last","input":"x"}`, want: `"stub:last"`},
		{body: `{"mod\u0065l":"m","input":"x"}`, want: `"m"`},
		{body: `{"Model":"m","input":"x"}`, want: ""},
		{body: `{"input":"x"}`, want: ""},
	} {
		t.Run(tc.body, func(t *testing.T) {
			t.Parallel()
			ledger := spill.NewLedger()
			session := spill.NewSession(ledger, nil)
			t.Cleanup(session.Close)
			retained := &retainedBody{}
			t.Cleanup(retained.close)
			body := []byte(tc.body)
			req := httptest.NewRequest(http.MethodPost, "/v1/create", bytes.NewReader(body))
			req.ContentLength = int64(len(body))
			captured, err := captureCanonical(t.Context(), httptest.NewRecorder(), req, int64(len(body))+1, session, nil, retained)
			if err != nil {
				t.Fatalf("capture: %v", err)
			}
			raw, known := captured.scannedModelRaw(t.Context())
			if !known {
				t.Fatalf("scannedModelRaw: evidence must be known for %s", tc.body)
			}
			if got := string(raw); got != tc.want {
				t.Fatalf("scannedModelRaw = %q, want %q", got, tc.want)
			}
		})
	}
}
