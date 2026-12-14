package frontendpipe

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/jsonguard"
)

// TestPreflightBodyModelSpanParity pins the buffered-path scanned model
// span to the historical map-decode semantics: exact decoded key (escaped
// spellings count, folded spellings do not), last duplicate wins, and a
// span is recorded for non-string values too so callers can reproduce the
// whole-body read's error behavior.
func TestPreflightBodyModelSpanParity(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		body    string
		wantOK  bool
		wantRaw string
	}{
		{name: "exact string", body: `{"model":"m","x":1}`, wantOK: true, wantRaw: `"m"`},
		{name: "numeric", body: `{"model":123}`, wantOK: true, wantRaw: `123`},
		{name: "boolean", body: `{"model":true}`, wantOK: true, wantRaw: `true`},
		{name: "null", body: `{"model":null}`, wantOK: true, wantRaw: `null`},
		{name: "object", body: `{"model":{"x":1}}`, wantOK: true, wantRaw: `{"x":1}`},
		{name: "array", body: `{"model":["x"]}`, wantOK: true, wantRaw: `["x"]`},
		{name: "duplicate string to numeric", body: `{"model":"first","model":123}`, wantOK: true, wantRaw: `123`},
		{name: "duplicate numeric to string", body: `{"model":123,"model":"last"}`, wantOK: true, wantRaw: `"last"`},
		{name: "folded only", body: `{"Model":"m"}`},
		{name: "escaped key", body: `{"mod\u0065l":"m"}`, wantOK: true, wantRaw: `"m"`},
		{name: "absent", body: `{"x":1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := []byte(tc.body)
			span, ok, _, err := preflightBody(t.Context(), body, jsonguard.DefaultLimits(), true)
			if err != nil {
				t.Fatalf("preflightBody: %v", err)
			}
			if ok != tc.wantOK {
				t.Fatalf("span present = %t, want %t", ok, tc.wantOK)
			}
			if !tc.wantOK {
				return
			}
			if got := string(body[span.Offset : span.Offset+span.Length]); got != tc.wantRaw {
				t.Fatalf("span raw = %s, want %s", got, tc.wantRaw)
			}
		})
	}
}
