package stdhttp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
)

// TestNativeRoutesForMount_GeminiUploadStubYieldsToContribution proves the
// upload route and its OSS stub claim one identity, so an Enterprise
// contribution replaces the fallback instead of conflicting with it.
func TestNativeRoutesForMount_GeminiUploadStubYieldsToContribution(t *testing.T) {
	stub := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	contributed := []httpcontract.NativeRoute{{
		Method: http.MethodPost, Pattern: httpcontract.NativeGeminiUploadPath,
		OwnerID: "native-batch-gemini",
		Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
	}}
	mounted, err := httpcontract.NativeRoutesForMount(contributed, stub)
	if err != nil {
		t.Fatalf("NativeRoutesForMount: %v", err)
	}
	seen := 0
	for _, route := range mounted {
		if route.Pattern != httpcontract.NativeGeminiUploadPath {
			continue
		}
		seen++
		if route.Stub {
			t.Fatal("the contributed upload route was replaced by its stub")
		}
	}
	if seen != 1 {
		t.Fatalf("mounted upload routes = %d, want exactly the contribution", seen)
	}

	// With no contribution the same surface is the stub, so OSS answers 404.
	mounted, err = httpcontract.NativeRoutesForMount(nil, stub)
	if err != nil {
		t.Fatalf("NativeRoutesForMount without a contribution: %v", err)
	}
	stubSeen := false
	for _, route := range mounted {
		if route.Pattern == httpcontract.NativeGeminiUploadPath {
			stubSeen = stubSeen || route.Stub
		}
	}
	if !stubSeen {
		t.Fatal("the OSS mount exposed no upload stub, so the disabled surface would fall through")
	}
}

// TestIsNativeGeminiSurfacePath_SplitsFromInference asserts the pure predicate
// keeps every native Gemini path inside the surface and every inference action
// outside it.
func TestIsNativeGeminiSurfacePath_SplitsFromInference(t *testing.T) {
	cases := []struct {
		path   string
		native bool
	}{
		{path: "/v1beta/batches", native: true},
		{path: "/v1beta/batches/b1", native: true},
		{path: "/v1beta/batches/b1:cancel", native: true},
		{path: "/v1beta/files", native: true},
		{path: "/v1beta/files/f1", native: true},
		{path: "/v1beta/files/f1:download", native: true},
		{path: "/upload/v1beta/files", native: true},
		{path: "/download/v1beta/files/f1:download", native: true},
		{path: "/v1beta/models/gemini:batchGenerateContent", native: true},
		{path: "/v1beta/models/gemini:generateContent", native: false},
		{path: "/v1beta/models/gemini:streamGenerateContent", native: false},
		{path: "/v1beta/models", native: false},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			if got := httpcontract.IsNativeGeminiSurfacePath(tc.path); got != tc.native {
				t.Fatalf("IsNativeGeminiSurfacePath(%q) = %t, want %t", tc.path, got, tc.native)
			}
		})
	}
	if httpcontract.NativeGeminiBatchAction(httptest.NewRequest(http.MethodPost, "/upload/v1beta/files", nil)) {
		t.Fatal("the upload path matched the batch action predicate")
	}
}

// TestMountBundledFrontends_GeminiUploadAndInferenceCoexist proves the real mux
// sends an upload to the native handler while inference stays on the frontend.
func TestMountBundledFrontends_GeminiUploadAndInferenceCoexist(t *testing.T) {
	mux := http.NewServeMux()
	native := &nativeRecordingHandler{}
	fe := geminiFrontendInput(t, &recordingFrontend{})
	fe.Registry = testRegistryWithStdBundle(t)
	fe.NativeRoutes = []httpcontract.NativeRoute{{
		Method: http.MethodPost, Pattern: httpcontract.NativeGeminiUploadPath,
		OwnerID: "native-batch-gemini", Handler: native,
	}}
	if err := MountBundledFrontends(MountBundledFrontendsInput{Mux: mux, Frontends: fe}); err != nil {
		t.Fatalf("MountBundledFrontends: %v", err)
	}

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/upload/v1beta/files?upload_id=t", nil))
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Body.String(), "native:") {
		t.Fatalf("upload = %d %q, want the native handler", rec.Code, rec.Body.String())
	}
	for _, path := range []string{
		"/v1beta/models/gemini-2.5-flash:generateContent",
		"/v1beta/models/gemini-2.5-flash:streamGenerateContent",
	} {
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"contents":[]}`)))
		if strings.HasPrefix(rec.Body.String(), "native:") || rec.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("%s = %d %q, want the Gemini frontend to own the path", path, rec.Code, rec.Body.String())
		}
	}
	if native.calls.Load() != 1 {
		t.Fatalf("native calls = %d, want the upload only", native.calls.Load())
	}
}
