package http

import (
	"fmt"
	"testing"
)

func TestCoarseMethod_JunkMethodBucketsToOther(t *testing.T) {
	t.Parallel()
	for _, method := range []string{"", "BREW", "get", "G ET", "FETCH"} {
		if got := CoarseMethod(method); got != "other" {
			t.Fatalf("CoarseMethod(%q)=%q want %q", method, got, "other")
		}
	}
	for _, method := range []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "CONNECT", "OPTIONS", "TRACE"} {
		if got := CoarseMethod(method); got != method {
			t.Fatalf("CoarseMethod(%q)=%q want %q", method, got, method)
		}
	}
}

func ExampleCoarsePathGroup() {
	fmt.Println(CoarsePathGroup("/v1/models/list"))
	// Output: /v1
}

func TestCoarsePathGroup_UnknownSegmentBucketsToOther(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"/anything/else", "/any/high-cardinality/path", "/longsegment-only", "/random-seed-12345/v1/models"} {
		if got := CoarsePathGroup(path); got != "/other" {
			t.Fatalf("CoarsePathGroup(%q)=%q want %q", path, got, "/other")
		}
	}
}

func TestCoarsePathGroup_KnownSegmentsStayDistinct(t *testing.T) {
	t.Parallel()
	cases := []struct{ in, want string }{
		{"/v1/responses", "/v1"},
		{"/v1beta/models/gemini:generateContent", "/v1beta"},
		{"/v1beta1/models/gemini:generateContent", "/v1beta1"},
		{"/admin/billing/account", "/admin"},
		{"/metrics", "/metrics"},
		{"/debug/pprof/heap", "/debug"},
		{"/healthz", "/healthz"},
		{"/readyz", "/readyz"},
		{"/aip/v1/a-legs/leg-1/cancel", "/aip"},
		{"/upload/v1beta/files", "/upload"},
		{"/download/v1beta/files/file-1", "/download"},
		{"/openresponses/v1/responses", "/openresponses"},
		{"/model-invocation-job", "/model-invocation-job"},
		{"/model-invocation-jobs", "/model-invocation-jobs"},
	}
	for _, tc := range cases {
		if got := CoarsePathGroup(tc.in); got != tc.want {
			t.Fatalf("CoarsePathGroup(%q)=%q want %q", tc.in, got, tc.want)
		}
	}
}

func TestCoarsePathGroup(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, in, want string
	}{
		{"empty", "", "/"},
		{"root", "/", "/"},
		{"v1_nested", "/v1/foo", "/v1"},
		{"v1_trailing_slash", "/v1/foo/", "/v1"},
		{"double_slash_root", "//", "/"},
		{"double_slash_prefix", "//v1/foo", "/"},
		{"no_leading_slash", "v1/foo", "/v1"},
		{"whitespace_trimmed_on_known_segment", "  /v1/chat/completions  ", "/v1"},
		{"whitespace_unknown_segment_buckets_to_other", "  /chat/completions  ", "/other"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := CoarsePathGroup(tc.in); got != tc.want {
				t.Fatalf("CoarsePathGroup(%q)=%q want %q", tc.in, got, tc.want)
			}
		})
	}
}
