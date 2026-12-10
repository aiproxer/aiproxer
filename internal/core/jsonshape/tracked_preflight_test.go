package jsonshape

import (
	"testing"
)

// TestScanPreflightTrackedReportsTopLevelSpan proves the shared ingress can
// reuse the buffered preflight scan to read the request's model member instead
// of decoding the whole body again.
func TestScanPreflightTrackedReportsTopLevelSpan(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		body     string
		want     string
		wantSpan bool
	}{
		{name: "plain", body: `{"model":"wire-backend:a","input":"x"}`, want: `"wire-backend:a"`, wantSpan: true},
		{name: "escaped member", body: `{"m\u006fdel":"wire-backend:a"}`, want: `"wire-backend:a"`, wantSpan: true},
		{name: "nested ignored", body: `{"outer":{"model":"b"},"model":"a"}`, want: `"a"`, wantSpan: true},
		{name: "duplicate last wins", body: `{"model":"a","model":"b"}`, want: `"b"`, wantSpan: true},
		{name: "absent", body: `{"input":"x"}`, wantSpan: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := []byte(tc.body)
			wantResult, wantErr := PreflightWithContext(t.Context(), body, Limits{MaxBytes: int64(len(body))})
			result, span, ok, err := ScanPreflightTracked(t.Context(), body, Limits{MaxBytes: int64(len(body))}, "model")
			if wantErr != nil || err != nil {
				t.Fatalf("preflight errors = %v / %v", wantErr, err)
			}
			if result != wantResult {
				t.Fatalf("result = %+v, want %+v", result, wantResult)
			}
			if ok != tc.wantSpan {
				t.Fatalf("span present = %t, want %t", ok, tc.wantSpan)
			}
			if ok {
				if got := string(body[span.Offset : span.Offset+span.Length]); got != tc.want {
					t.Fatalf("span = %q, want %q", got, tc.want)
				}
			}
		})
	}
}

// TestScanPreflightTrackedKeepsValidation proves tracking spans adds no new
// acceptance: every malformed body the plain preflight rejects is rejected, and
// no span is reported for it.
func TestScanPreflightTrackedKeepsValidation(t *testing.T) {
	t.Parallel()
	for _, body := range []string{``, `{`, `{"model":}`, `{"model":"a"} {}`, "\"bad\xff\"", `[1,2]`} {
		limits := Limits{MaxBytes: 1 << 20}
		_, wantErr := PreflightWithContext(t.Context(), []byte(body), limits)
		_, _, ok, err := ScanPreflightTracked(t.Context(), []byte(body), limits, "model")
		if (wantErr == nil) != (err == nil) {
			t.Fatalf("%q: tracked error = %v, plain error = %v", body, err, wantErr)
		}
		if err != nil && ok {
			t.Fatalf("%q: span reported for a rejected body", body)
		}
	}
}
