package stdhttp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/internal/standardplugins"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"gopkg.in/yaml.v3"
)

const geminiBatchCreatePath = "/v1beta/models/gemini-2.5-flash:batchGenerateContent"

type googleErrorEnvelope struct {
	Error struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
	} `json:"error"`
}

// recordingFrontend is a stand-in for the mounted Gemini frontend: it answers
// every request it receives and counts them, so a test can tell whether
// :generateContent reached the frontend or the native handler swallowed it.
type recordingFrontend struct{ calls atomic.Int32 }

func (f *recordingFrontend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.calls.Add(1)
	_, _ = w.Write([]byte("frontend:" + r.URL.Path))
}

type nativeRecordingHandler struct{ calls atomic.Int32 }

func (h *nativeRecordingHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.calls.Add(1)
	_, _ = w.Write([]byte("native:" + r.URL.Path))
}

// geminiFrontendInput builds the frontend inventory the stdhttp mount needs,
// with the real standard claims table so /v1beta/ is owned by the frontend.
func geminiFrontendInput(t *testing.T, frontend http.Handler) HTTPFrontendInput {
	t.Helper()
	fe := HTTPFrontendInput{
		Executor:            runtime.TestExecutor(),
		Registry:            testRegistryWithStdBundle(t),
		Plugins:             []config.PluginConfig{{ID: "gemini", Enabled: true}},
		FrontendRouteClaims: standardplugins.StandardFrontendRouteClaims(),
		RoutePrefixes:       []string{"/v1beta"},
	}
	fe.FrontendRouteClaims = map[string]httpcontract.FrontendRouteClaims{
		"gemini": func(instanceID string, _ yaml.Node) ([]httpcontract.RouteClaim, error) {
			return []httpcontract.RouteClaim{{
				OwnerID: instanceID, Method: http.MethodPost, Path: "/v1beta/",
				Kind: "gemini_generate", ServePattern: "/v1beta/",
			}}, nil
		},
	}
	_ = frontend
	return fe
}

// TestMountBundledFrontends_GeminiSubtreeSplitsActions proves the coexistence
// contract: a contributed native route that declares a strict Gemini subtree
// with a Match predicate serves the batch action while :generateContent still
// reaches the frontend unchanged.
func TestMountBundledFrontends_GeminiSubtreeSplitsActions(t *testing.T) {
	mux := http.NewServeMux()
	frontend := &recordingFrontend{}
	native := &nativeRecordingHandler{}

	fe := geminiFrontendInput(t, frontend)
	fe.Registry = testRegistryWithStdBundle(t)
	fe.NativeRoutes = []httpcontract.NativeRoute{{
		Method: http.MethodPost, Pattern: "/v1beta/models/", OwnerID: "nativebatch-gemini",
		Match:   httpcontract.NativeGeminiBatchAction,
		Handler: native,
	}}

	// The real gemini frontend mount registers /v1beta/ on this mux.
	if err := MountBundledFrontends(MountBundledFrontendsInput{Mux: mux, Frontends: fe}); err != nil {
		t.Fatalf("MountBundledFrontends: %v", err)
	}

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, geminiBatchCreatePath, strings.NewReader(`{}`)))
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.HasPrefix(body, "native:") {
		t.Fatalf("batch action = %d %q, want the native handler", rec.Code, body)
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-flash:generateContent", strings.NewReader(`{"contents":[]}`)))
	// The real Gemini frontend reached this request: an unconfigured backend
	// surfaces as its own wire error rather than the native stub body.
	if strings.HasPrefix(rec.Body.String(), "native:") || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("generateContent = %d %q, want the Gemini frontend to own the path", rec.Code, rec.Body.String())
	}
	if native.calls.Load() != 1 {
		t.Fatalf("native calls = %d, want the batch action only", native.calls.Load())
	}
	_ = frontend
}

// TestMountBundledFrontends_GeminiSubtreeWithoutMatchFails proves a shadowing
// subtree without a Match predicate is rejected: it would swallow inference.
func TestMountBundledFrontends_GeminiSubtreeWithoutMatchFails(t *testing.T) {
	mux := http.NewServeMux()
	fe := geminiFrontendInput(t, &recordingFrontend{})
	fe.Registry = testRegistryWithStdBundle(t)
	fe.NativeRoutes = []httpcontract.NativeRoute{{
		Method: http.MethodPost, Pattern: "/v1beta/models/", OwnerID: "nativebatch-gemini",
		Handler: &nativeRecordingHandler{},
	}}
	err := MountBundledFrontends(MountBundledFrontendsInput{Mux: mux, Frontends: fe})
	if !errors.Is(err, ErrRouteConflict) {
		t.Fatalf("mount error = %v, want ErrRouteConflict", err)
	}
}

// TestMountBundledFrontends_GeminiEqualPatternFails proves an exact frontend
// claim cannot be shadowed: it is a conflict, not delegation.
func TestMountBundledFrontends_GeminiEqualPatternFails(t *testing.T) {
	mux := http.NewServeMux()
	fe := geminiFrontendInput(t, &recordingFrontend{})
	fe.Registry = testRegistryWithStdBundle(t)
	fe.NativeRoutes = []httpcontract.NativeRoute{{
		Method: http.MethodPost, Pattern: "/v1beta/", OwnerID: "nativebatch-gemini",
		Match:   httpcontract.NativeGeminiBatchAction,
		Handler: &nativeRecordingHandler{},
	}}
	err := MountBundledFrontends(MountBundledFrontendsInput{Mux: mux, Frontends: fe})
	if !errors.Is(err, ErrRouteConflict) {
		t.Fatalf("mount error = %v, want ErrRouteConflict", err)
	}
}

// TestMountBundledFrontends_GeminiBroaderPatternFails proves a native pattern
// above a frontend mount cannot be delegated either: it would take requests the
// frontend owns.
func TestMountBundledFrontends_GeminiBroaderPatternFails(t *testing.T) {
	mux := http.NewServeMux()
	fe := geminiFrontendInput(t, &recordingFrontend{})
	fe.Registry = testRegistryWithStdBundle(t)
	// A frontend that owns the narrower subtree; the native route is above it.
	fe.FrontendRouteClaims = map[string]httpcontract.FrontendRouteClaims{
		"gemini": func(instanceID string, _ yaml.Node) ([]httpcontract.RouteClaim, error) {
			return []httpcontract.RouteClaim{{
				OwnerID: instanceID, Method: http.MethodPost, Path: "/v1beta/models/",
				Kind: "gemini_generate", ServePattern: "/v1beta/models/",
			}}, nil
		},
	}
	fe.NativeRoutes = []httpcontract.NativeRoute{{
		Method: http.MethodPost, Pattern: "/v1beta/", OwnerID: "nativebatch-gemini",
		Match:   httpcontract.NativeGeminiBatchAction,
		Handler: &nativeRecordingHandler{},
	}}
	err := MountBundledFrontends(MountBundledFrontendsInput{Mux: mux, Frontends: fe})
	if !errors.Is(err, ErrRouteConflict) {
		t.Fatalf("mount error = %v, want ErrRouteConflict", err)
	}
}

// TestComposeStandardHTTP_GeminiSurfaceStubsWithoutContribution proves the
// OSS posture: every Gemini batch, file, upload, and download path answers with
// the native Google 404 and no upstream inference happens, while
// :generateContent still reaches the Gemini frontend.
func TestComposeStandardHTTP_GeminiSurfaceStubsWithoutContribution(t *testing.T) {
	cfg := controlPlaneMountConfig(false)
	core := runtime.TestExecutor()
	counted := &geminiCountingExecutor{ExecutorView: core}
	frontends := frontendInputForTest(cfg, core, testRegistryWithStdBundle(t))
	frontends.Executor = counted
	frontends.Plugins = []config.PluginConfig{{ID: "gemini", Enabled: true}}
	frontends.FrontendRouteClaims = standardplugins.StandardFrontendRouteClaims()
	in := StandardHTTPInput{Core: HTTPCoreInput{Executor: counted}, Frontends: frontends}
	handler, err := ComposeStandardHTTP(t.Context(), cfg, slog.Default(), in)
	if err != nil {
		t.Fatalf("ComposeStandardHTTP: %v", err)
	}

	cases := []struct{ method, path string }{
		{http.MethodPost, "/v1beta/batches"},
		{http.MethodGet, "/v1beta/batches"},
		{http.MethodGet, "/v1beta/batches/batch_abc"},
		{http.MethodPost, "/v1beta/batches/batch_abc:cancel"},
		{http.MethodDelete, "/v1beta/batches/batch_abc"},
		{http.MethodGet, "/v1beta/files"},
		{http.MethodGet, "/v1beta/files/file_abc"},
		{http.MethodDelete, "/v1beta/files/file_abc"},
		{http.MethodGet, "/v1beta/files/file_abc:download"},
		{http.MethodPost, "/upload/v1beta/files"},
		{http.MethodGet, "/download/v1beta/files/file_abc:download"},
		{http.MethodPost, geminiBatchCreatePath},
	}
	for _, tc := range cases {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{}`)))
			if rec.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404; body = %q", rec.Code, rec.Body.String())
			}
			var env googleErrorEnvelope
			if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
				t.Fatalf("body %q is not a Google error envelope: %v", rec.Body.String(), err)
			}
			if env.Error.Code != http.StatusNotFound || env.Error.Status != "NOT_FOUND" || env.Error.Message == "" {
				t.Fatalf("envelope = %+v, want code 404 / NOT_FOUND with a message", env.Error)
			}
		})
	}
	if got := counted.calls.Load(); got != 0 {
		t.Fatalf("executor calls = %d, want zero upstream calls for the stub paths", got)
	}
}

// geminiCountingExecutor counts inference attempts so a stub path that
// accidentally reached the frontend is observable.
type geminiCountingExecutor struct {
	aipsdk.ExecutorView
	calls atomic.Int32
}

func (e *geminiCountingExecutor) Execute(ctx context.Context, call *aipapi.Call) (aipapi.EventStream, error) {
	e.calls.Add(1)
	return e.ExecutorView.Execute(ctx, call)
}

func TestComposeStandardHTTP_GeminiFallbackYieldsToConfiguredHealth(t *testing.T) {
	cfg := controlPlaneMountConfig(false)
	cfg.Diagnostics.HealthPath = httpcontract.NativeGeminiFilesBasePath
	exec := runtime.TestExecutor()
	frontends := frontendInputForTest(cfg, exec, testRegistryWithStdBundle(t))
	frontends.Plugins = []config.PluginConfig{{ID: "gemini", Enabled: true}}
	frontends.FrontendRouteClaims = standardplugins.StandardFrontendRouteClaims()
	in := StandardHTTPInput{Core: HTTPCoreInput{Executor: exec}, Frontends: frontends}
	handler, err := ComposeStandardHTTP(t.Context(), cfg, slog.Default(), in)
	if err != nil {
		t.Fatalf("ComposeStandardHTTP: %v", err)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, cfg.Diagnostics.HealthPath, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("configured health status = %d, want 200; body = %s", rec.Code, rec.Body)
	}
}

func TestMountBundledFrontends_GeminiDelegationConflictsWithHost(t *testing.T) {
	fe := geminiFrontendInput(t, nil)
	fe.NativeRoutes = []httpcontract.NativeRoute{{
		Method: http.MethodGet, Pattern: httpcontract.NativeGeminiFilesBasePath, OwnerID: "nativebatch-gemini",
		Match:   func(*http.Request) bool { return true },
		Handler: &nativeRecordingHandler{},
	}}
	err := MountBundledFrontends(MountBundledFrontendsInput{
		Mux: http.NewServeMux(), Frontends: fe, hostPatterns: []string{httpcontract.NativeGeminiFilesBasePath},
	})
	if !errors.Is(err, ErrRouteConflict) {
		t.Fatalf("mount error = %v, want ErrRouteConflict with host path", err)
	}
}

func TestMountNativeRoutes_GeminiMatchDispatch(t *testing.T) {
	for _, delegate := range []bool{false, true} {
		name := "standalone"
		if delegate {
			name = "delegated"
		}
		t.Run(name, func(t *testing.T) {
			mux := http.NewServeMux()
			readBody := func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
					return
				}
				_, _ = w.Write(body)
			}
			frontendCalls, nativeCalls := 0, 0
			frontend := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				frontendCalls++
				if route := httpcontract.ResolveNativeRoute(r.Context(), "model", false); route.Selector != "" {
					t.Errorf("frontend received native route binding: %+v", route)
				}
				readBody(w, r)
			})
			native := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				nativeCalls++
				if route := httpcontract.ResolveNativeRoute(r.Context(), "model", false); route.Selector != "test-route" {
					t.Errorf("native route binding = %+v, want test-route", route)
				}
				readBody(w, r)
			})
			routes, err := httpcontract.ValidateNativeRoutes([]httpcontract.NativeRoute{{
				Method: http.MethodPost, Pattern: httpcontract.NativeGeminiModelsPrefix, OwnerID: "nativebatch-gemini",
				Match: httpcontract.NativeGeminiBatchAction, MaxBody: 2, Handler: native,
			}})
			if err != nil {
				t.Fatal(err)
			}
			if delegate {
				mux.Handle("/v1beta/", frontend)
				routes[0].DelegatePattern = "/v1beta/"
			}
			if err := mountNativeRoutes(mux, routes, HTTPFrontendInput{
				MaxRequestBodyBytes: 10, DefaultRouteSelector: "test-route",
			}); err != nil {
				t.Fatal(err)
			}
			const inferencePath = "/v1beta/models/gemini-2.5-flash:generateContent"
			cases := []struct {
				path, body string
				want       int
			}{
				{geminiBatchCreatePath, "{}", http.StatusOK},
				{geminiBatchCreatePath, "1234", http.StatusRequestEntityTooLarge},
				{inferencePath, "1234", http.StatusNotFound},
			}
			if delegate {
				cases[2].want = http.StatusOK
			}
			for _, tc := range cases {
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body)))
				if rec.Code != tc.want {
					t.Errorf("%s body %q: status = %d, want %d; body = %s", tc.path, tc.body, rec.Code, tc.want, rec.Body)
				}
				if tc.want == http.StatusOK && rec.Body.String() != tc.body {
					t.Errorf("received body = %q, want %q", rec.Body, tc.body)
				}
			}
			if nativeCalls != 2 {
				t.Errorf("native calls = %d, want 2", nativeCalls)
			}
			wantFrontend := 0
			if delegate {
				wantFrontend = 1
			}
			if frontendCalls != wantFrontend {
				t.Errorf("frontend calls = %d, want %d", frontendCalls, wantFrontend)
			}
		})
	}
}
