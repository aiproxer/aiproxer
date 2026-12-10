package jsonshape

import (
	"context"
	"strings"
	"testing"
)

const trackerModelField = "model"

func scanTrackedModel(t *testing.T, body []byte) (Span, bool, Result, error) {
	t.Helper()
	scan := NewPreflightScanner(context.Background(), Limits{MaxBytes: int64(len(body))}, WithTrackedTopLevelSpans(trackerModelField))
	result, err := scan.ScanBuffered(body, 32<<10, true)
	span, ok := scan.TopLevelSpan(trackerModelField)
	return span, ok, result, err
}

func spanText(body []byte, span Span) string {
	return string(body[span.Offset : span.Offset+span.Length])
}

// TestTopLevelSpanTrackerReportsExactModelSpans pins the span semantics the
// ingress route decision reuses instead of a second full-body decode: only the
// immediate root member counts, the last duplicate member wins, and the raw
// value span is unescaped by the caller.
func TestTopLevelSpanTrackerReportsExactModelSpans(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		body     string
		want     string
		wantSpan bool
	}{
		{name: "plain", body: `{"model":"wire-backend:a","x":1}`, want: `"wire-backend:a"`, wantSpan: true},
		{name: "escaped value", body: `{"model":"wire\u002db\u0061ckend:a","x":1}`, want: `"wire\u002db\u0061ckend:a"`, wantSpan: true},
		{name: "escaped member name", body: `{"m\u006fdel":"wire-backend:a"}`, want: `"wire-backend:a"`, wantSpan: true},
		{name: "nested model ignored", body: `{"nested":{"model":"b"},"model":"a"}`, want: `"a"`, wantSpan: true},
		{name: "duplicate last wins", body: `{"model":"a","model":"b"}`, want: `"b"`, wantSpan: true},
		{name: "null", body: `{"model":null}`, want: `null`, wantSpan: true},
		{name: "number", body: `{"model":42}`, want: `42`, wantSpan: true},
		{name: "object", body: `{"model":{"a":1}}`, want: `{"a":1}`, wantSpan: true},
		{name: "absent", body: `{"x":1}`, wantSpan: false},
		{name: "root array", body: `[{"model":"a"}]`, wantSpan: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			body := []byte(tt.body)
			span, ok, _, err := scanTrackedModel(t, body)
			if err != nil {
				t.Fatalf("scan: %v", err)
			}
			if ok != tt.wantSpan {
				t.Fatalf("span present = %t, want %t", ok, tt.wantSpan)
			}
			if !ok {
				return
			}
			if got := spanText(body, span); got != tt.want {
				t.Fatalf("span = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestTopLevelSpanTrackerKeepsPreflightCounts proves enabling model spans does
// not change the shape facts or errors the preflight already reports.
func TestTopLevelSpanTrackerKeepsPreflightCounts(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"wire-backend:a","messages":[{"role":"user","content":"hi"},{"role":"user","content":"there"}]}`)
	plain := NewPreflightScanner(context.Background(), Limits{MaxBytes: int64(len(body))})
	want, wantErr := plain.ScanBuffered(body, 32<<10, true)
	_, _, got, gotErr := scanTrackedModel(t, body)
	if (wantErr == nil) != (gotErr == nil) || want != got {
		t.Fatalf("tracked preflight = %+v, %v want %+v, %v", got, gotErr, want, wantErr)
	}
}

// TestTopLevelSpanTrackerDoesNotBuildPaths pins the cost property this path
// depends on: a tracker that only needs immediate root members must not decode
// member names or clone bracket paths for every nested value. A structured body
// with many nested members exposes the difference: path building allocates per
// token, span tracking allocates a fixed handful of scanner/tracker objects.
//
//nolint:paralleltest // testing.AllocsPerRun is sensitive to concurrent allocation noise
func TestTopLevelSpanTrackerDoesNotBuildPaths(t *testing.T) {
	var sb strings.Builder
	sb.WriteString(`{"model":"wire-backend:a","messages":[`)
	for i := range 64 {
		if i > 0 {
			sb.WriteString(",")
		}
		sb.WriteString(`{"role":"user","content":"hello"}`)
	}
	sb.WriteString(`]}`)
	body := []byte(sb.String())
	allocs := testing.AllocsPerRun(20, func() {
		if _, _, _, err := scanTrackedModel(t, body); err != nil {
			t.Fatalf("scan: %v", err)
		}
	})
	if allocs > 64 {
		t.Fatalf("tracked preflight allocated %.0f objects for a root-only tracker: nested values must not build paths", allocs)
	}
}
