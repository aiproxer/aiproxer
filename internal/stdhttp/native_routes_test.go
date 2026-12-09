package stdhttp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/internal/pluginreg"
	"github.com/aiproxer/aiproxer/internal/standardplugins"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/execview"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/transport/httpauth"
	"gopkg.in/yaml.v3"
)

type nativeStubExecutor struct {
	aipsdk.ExecutorView
	calls atomic.Int32
}

func (e *nativeStubExecutor) Execute(ctx context.Context, call *aipapi.Call) (aipapi.EventStream, error) {
	e.calls.Add(1)
	return e.ExecutorView.Execute(ctx, call)
}

type nativeErrorEnvelope struct {
	Error struct {
		Message string  `json:"message"`
		Type    string  `json:"type"`
		Param   *string `json:"param"`
		Code    string  `json:"code"`
	} `json:"error"`
}

// TestComposeStandardHTTP_NativeStubsRED proves that, with no Enterprise
// contribution, the native operations answer with the OpenAI 404 envelope and
// never reach the inference executor (the upstream boundary). The final case
// exercises a large request body.
func TestComposeStandardHTTP_NativeStubsRED(t *testing.T) {
	cfg := controlPlaneMountConfig(false)
	exec := &nativeStubExecutor{ExecutorView: runtime.TestExecutor()}
	frontends := frontendInputForTest(cfg, runtime.TestExecutor(), pluginreg.NewRegistry())
	frontends.Executor = exec
	in := StandardHTTPInput{Core: HTTPCoreInput{Executor: exec}, Frontends: frontends}
	handler, err := ComposeStandardHTTP(context.Background(), cfg, slog.Default(), in)
	if err != nil {
		t.Fatalf("ComposeStandardHTTP: %v", err)
	}

	cases := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/v1/files", ""},
		{http.MethodPost, "/v1/files", `{"purpose":"batch"}`},
		{http.MethodGet, "/v1/files/file-123", ""},
		{http.MethodDelete, "/v1/files/file-123", ""},
		{http.MethodGet, "/v1/files/file-123/content", ""},
		{http.MethodGet, "/v1/batches", ""},
		{http.MethodPost, "/v1/batches", `{"input_file_id":"file-123"}`},
		{http.MethodGet, "/v1/batches/batch-123", ""},
		{http.MethodPost, "/v1/batches/batch-123/cancel", ""},
		{http.MethodPost, "/v1/files", strings.Repeat("x", 1<<20)},
	}
	for _, tc := range cases {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)))
			if rec.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404; body = %q", rec.Code, rec.Body.String())
			}
			var env nativeErrorEnvelope
			if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
				t.Fatalf("body %q is not an OpenAI error envelope: %v", rec.Body.String(), err)
			}
			if env.Error.Type != "invalid_request_error" || env.Error.Code != "unsupported_endpoint" || env.Error.Message == "" {
				t.Fatalf("envelope = %+v, want invalid_request_error/unsupported_endpoint with a message", env.Error)
			}
			if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
				t.Fatalf("Content-Type = %q, want application/json", got)
			}
		})
	}
	if got := exec.calls.Load(); got != 0 {
		t.Fatalf("executor calls = %d, want zero upstream calls", got)
	}
}

type nativePrincipalAuthProvider struct{}

func (nativePrincipalAuthProvider) Authenticate(context.Context, http.ResponseWriter, *http.Request) (httpauth.AuthenticationResult, error) {
	return httpauth.AuthenticationResult{
		Type:      httpauth.TypePrincipal,
		Principal: execview.PrincipalView{ID: "native-user-1"},
	}, nil
}

type nativePrincipalHandler struct{}

func (nativePrincipalHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	principal, ok := httpauth.PrincipalFromContext(r.Context())
	if !ok {
		http.Error(w, "missing principal", http.StatusInternalServerError)
		return
	}
	_, _ = fmt.Fprint(w, principal.ID)
}

// TestComposeStandardHTTP_NativeRoutesReachContributedHandler proves the seam
// is data-plane: a contributed handler receives the real authenticated
// principal, while an admin-plane path remains outside the contribution.
func TestComposeStandardHTTP_NativeRoutesReachContributedHandler(t *testing.T) {
	cfg := controlPlaneMountConfig(false)
	ex := runtime.TestExecutor()
	frontends := frontendInputForTest(cfg, ex, pluginreg.NewRegistry())
	frontends.NativeRoutes = []httpcontract.NativeRoute{{
		Method: http.MethodGet, Pattern: "/v1/batches/{id}", OwnerID: "native-test",
		Handler: nativePrincipalHandler{},
	}}
	in := StandardHTTPInput{
		Core:      HTTPCoreInput{Executor: ex},
		Frontends: frontends,
		Security: HTTPSecurityInput{
			HTTPAuthProviders: []httpauth.Provider{nativePrincipalAuthProvider{}},
		},
	}
	handler, err := ComposeStandardHTTP(context.Background(), cfg, slog.Default(), in)
	if err != nil {
		t.Fatalf("ComposeStandardHTTP: %v", err)
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/batches/batch-1", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "native-user-1" {
		t.Fatalf("native route status=%d body=%q, want the authenticated principal", rec.Code, rec.Body.String())
	}

	adminRec := httptest.NewRecorder()
	handler.ServeHTTP(adminRec, httptest.NewRequest(http.MethodGet, "/admin/native-probe", nil))
	if strings.Contains(adminRec.Body.String(), "native-user-1") {
		t.Fatalf("admin path reached the data-plane contribution: %q", adminRec.Body.String())
	}
}

func TestComposeStandardHTTP_NativeControlRouteRetainsClassification(t *testing.T) {
	cfg := controlPlaneMountConfig(false)
	ex := runtime.TestExecutor()
	frontends := frontendInputForTest(cfg, ex, pluginreg.NewRegistry())
	frontends.NativeRoutes = []httpcontract.NativeRoute{
		{Method: http.MethodPost, Pattern: "/v1/batches/{id}/cancel", OwnerID: "native-test", Handler: httpcontract.ControlRoute(nativePrincipalHandler{})},
		{Method: http.MethodGet, Pattern: "/v1/batches/{id}", OwnerID: "native-test", Handler: nativePrincipalHandler{}},
	}
	handler, err := ComposeStandardHTTP(t.Context(), cfg, slog.Default(), StandardHTTPInput{
		Core: HTTPCoreInput{Executor: ex}, Frontends: frontends,
		Security: HTTPSecurityInput{HTTPAuthProviders: []httpauth.Provider{nativePrincipalAuthProvider{}}},
		HostAdmission: func(http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, path, body string
		status             int
	}{
		{http.MethodPost, "/v1/batches/batch-1/cancel", "native-user-1", http.StatusOK},
		{http.MethodGet, "/v1/batches/batch-1", "", http.StatusServiceUnavailable},
	} {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
			if rec.Code != tc.status || rec.Body.String() != tc.body {
				t.Fatalf("status=%d body=%q, want %d %q", rec.Code, rec.Body.String(), tc.status, tc.body)
			}
		})
	}
}

type nativeBodyProbe struct{}

func (nativeBodyProbe) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	data, readErr := io.ReadAll(r.Body)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"error": readErr != nil, "bytes": len(data)})
}

func nativeBodyLimitHandler(t *testing.T, defaultMax, routeMax int64) http.Handler {
	t.Helper()
	cfg := controlPlaneMountConfig(false)
	ex := runtime.TestExecutor()
	frontends := frontendInputForTest(cfg, ex, pluginreg.NewRegistry())
	frontends.MaxRequestBodyBytes = defaultMax
	frontends.NativeRoutes = []httpcontract.NativeRoute{{
		Method: http.MethodPost, Pattern: "/v1/files", OwnerID: "native-body",
		MaxBody: routeMax, Handler: nativeBodyProbe{},
	}}
	in := StandardHTTPInput{Core: HTTPCoreInput{Executor: ex}, Frontends: frontends}
	handler, err := ComposeStandardHTTP(context.Background(), cfg, slog.Default(), in)
	if err != nil {
		t.Fatalf("ComposeStandardHTTP: %v", err)
	}
	return handler
}

func assertNativeBodyRejected(t *testing.T, handler http.Handler, body string) {
	t.Helper()
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/files", strings.NewReader(body)))
	var got struct {
		Error bool `json:"error"`
		Bytes int  `json:"bytes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("probe body %q: %v", rec.Body.String(), err)
	}
	if !got.Error || got.Bytes >= len(body) {
		t.Fatalf("body limit probe = %+v, want a read error before %d bytes", got, len(body))
	}
}

// TestComposeStandardHTTP_NativeRoutesHonorBodyLimits proves MaxBody=0 uses
// the data-plane default and a positive route limit overrides it.
func TestComposeStandardHTTP_NativeRoutesHonorBodyLimits(t *testing.T) {
	assertNativeBodyRejected(t, nativeBodyLimitHandler(t, 8, 0), strings.Repeat("a", 16))
	assertNativeBodyRejected(t, nativeBodyLimitHandler(t, 16, 4), strings.Repeat("b", 8))
}

func nativeFrontendClaim(ownerID string) httpcontract.FrontendRouteClaims {
	return func(_ string, _ yaml.Node) ([]httpcontract.RouteClaim, error) {
		return []httpcontract.RouteClaim{{
			OwnerID: ownerID, Method: http.MethodGet, Path: "/v1/files", Kind: "frontend",
		}}, nil
	}
}

// TestMountBundledFrontends_NativeClaimConflictBeforeMount proves overlapping
// claims fail before the first ServeMux mutation, with both owners named.
func TestMountBundledFrontends_NativeClaimConflictBeforeMount(t *testing.T) {
	mux := http.NewServeMux()
	fe := HTTPFrontendInput{
		Executor: runtime.TestExecutor(),
		Registry: pluginreg.NewRegistry(),
		Plugins:  []config.PluginConfig{{ID: "fake-frontend", Enabled: true}},
		FrontendRouteClaims: map[string]httpcontract.FrontendRouteClaims{
			"fake-frontend": nativeFrontendClaim("frontend-owner"),
		},
		NativeRoutes: []httpcontract.NativeRoute{{
			Method: http.MethodGet, Pattern: "/v1/files", OwnerID: "native-owner",
			Handler: nativePrincipalHandler{},
		}},
	}
	err := MountBundledFrontends(MountBundledFrontendsInput{Mux: mux, Frontends: fe})
	if !errors.Is(err, ErrRouteConflict) {
		t.Fatalf("conflict error = %v, want ErrRouteConflict", err)
	}
	for _, want := range []string{"frontend-owner", "native-owner"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("conflict error %q does not name %q", err, want)
		}
	}
	_, pattern := mux.Handler(httptest.NewRequest(http.MethodGet, "/v1/files", nil))
	if pattern != "" {
		t.Fatalf("conflicting route was mounted with pattern %q", pattern)
	}
}

// TestMountBundledFrontends_NativeServeMuxConflictsBeforeMount proves that
// duplicate or ambiguous native registrations fail preflight with the supplied
// mux untouched. Source: task 1.1 claim-conflict boundary; judge J/F1.
// Mutant: preflight each pattern against a fresh scratch mux.
func TestMountBundledFrontends_NativeServeMuxConflictsBeforeMount(t *testing.T) {
	cases := []struct {
		name     string
		patterns []string
		probe    string
	}{
		{"wildcard names", []string{"/v1/files/{id}", "/v1/files/{file_id}"}, "/v1/files/x"},
		{"crossed wildcards", []string{"/v1/{resource}/x", "/v1/files/{id}"}, "/v1/files/x"},
		{"duplicate concrete route", []string{"/v1/files", "/v1/files"}, "/v1/files"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			routes := make([]httpcontract.NativeRoute, 0, len(tc.patterns))
			for _, pattern := range tc.patterns {
				routes = append(routes, httpcontract.NativeRoute{
					Method: http.MethodGet, Pattern: pattern, OwnerID: "adapter",
					Handler: nativePrincipalHandler{},
				})
			}
			fe := HTTPFrontendInput{
				Executor: runtime.TestExecutor(), Registry: pluginreg.NewRegistry(),
				NativeRoutes: routes,
			}
			if err := MountBundledFrontends(MountBundledFrontendsInput{Mux: mux, Frontends: fe}); err == nil {
				t.Fatal("conflicting native routes were accepted")
			}
			_, pattern := mux.Handler(httptest.NewRequest(http.MethodGet, tc.probe, nil))
			if pattern != "" {
				t.Fatalf("conflict left serving mux mutated: %q", pattern)
			}
		})
	}
}

// TestMountBundledFrontends_NativeConflictsWithEnabledFrontendMountBeforeMount
// proves that exact frontend ServeMux registrations join native preflight: the
// enabled legacy responses frontend mounts a methodless /v1/responses, which a
// native POST /v1/{resource} cannot share. Disabling that frontend keeps the
// native pattern legal, so the approved route contract is not narrowed.
func TestMountBundledFrontends_NativeConflictsWithEnabledFrontendMountBeforeMount(t *testing.T) {
	native := httpcontract.NativeRoute{
		Method: http.MethodPost, Pattern: "/v1/{resource}", OwnerID: "native",
		Handler: nativePrincipalHandler{},
	}

	mux := http.NewServeMux()
	fe := HTTPFrontendInput{
		Executor: runtime.TestExecutor(), Registry: testRegistryWithStdBundle(t),
		Plugins:             []config.PluginConfig{{ID: "openai-responses", Enabled: true}},
		FrontendRouteClaims: standardplugins.StandardFrontendRouteClaims(),
		NativeRoutes:        []httpcontract.NativeRoute{native},
	}
	if err := MountBundledFrontends(MountBundledFrontendsInput{Mux: mux, Frontends: fe}); err == nil {
		t.Fatal("native route conflicting with the enabled frontend mount was accepted")
	}
	if _, pattern := mux.Handler(httptest.NewRequest(http.MethodPost, "/v1/responses", nil)); pattern != "" {
		t.Fatalf("conflict left serving pattern %q registered", pattern)
	}

	disabledMux := http.NewServeMux()
	fe.Plugins = nil
	if err := MountBundledFrontends(MountBundledFrontendsInput{Mux: disabledMux, Frontends: fe}); err != nil {
		t.Fatalf("native route rejected without the conflicting frontend: %v", err)
	}
	if _, pattern := disabledMux.Handler(httptest.NewRequest(http.MethodPost, "/v1/responses", nil)); pattern != "POST /v1/{resource}" {
		t.Fatalf("native pattern = %q, want POST /v1/{resource}", pattern)
	}
}

func TestComposeStandardHTTP_NativeCannotTakeHostRoutes(t *testing.T) {
	for _, tc := range []struct{ method, path, owner string }{
		{http.MethodGet, "/v1/models", "native"},
		{http.MethodGet, "/v1/{resource}", "native"},
		{http.MethodPost, "/aip/v1/a-legs/{id}/cancel", "native"},
		{http.MethodPost, "/ops/{resource}/child", "native"},
		{http.MethodPut, "/v1/aip/session/features/my-feature", "native"},
		{http.MethodGet, "/ops/alive", httpcontract.NativeRouteOwnerOSS},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			cfg := controlPlaneMountConfig(false)
			cfg.Diagnostics.HealthPath = "/ops/alive"
			ex := runtime.TestExecutor()
			fe := frontendInputForTest(cfg, ex, pluginreg.NewRegistry())
			fe.NativeRoutes = []httpcontract.NativeRoute{{
				Method: tc.method, Pattern: tc.path, OwnerID: tc.owner, Handler: nativePrincipalHandler{},
			}}
			_, err := ComposeStandardHTTP(t.Context(), cfg, slog.Default(), StandardHTTPInput{
				Core: HTTPCoreInput{Executor: ex}, Frontends: fe,
			})
			if !errors.Is(err, ErrRouteConflict) {
				t.Fatalf("compose error = %v, want ErrRouteConflict", err)
			}
		})
	}
}

func TestComposeStandardHTTP_NativeStubsPreserveConfiguredHealth(t *testing.T) {
	for _, path := range []string{"/v1/files", "/v1/files/health"} {
		t.Run(path, func(t *testing.T) {
			cfg := controlPlaneMountConfig(false)
			cfg.Diagnostics.HealthPath = path
			ex := runtime.TestExecutor()
			h, err := ComposeStandardHTTP(t.Context(), cfg, slog.Default(), StandardHTTPInput{
				Core: HTTPCoreInput{Executor: ex}, Frontends: frontendInputForTest(cfg, ex, pluginreg.NewRegistry()),
			})
			if err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("configured health status = %d, want 200; body = %s", rec.Code, rec.Body)
			}
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/batches", nil))
			if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "unsupported_endpoint") {
				t.Fatalf("uncontested stub = %d %s", rec.Code, rec.Body)
			}
		})
	}
}

func TestMountBundledFrontends_NativeCannotTakeFrontendSubtree(t *testing.T) {
	fe := HTTPFrontendInput{
		Executor: runtime.TestExecutor(), Registry: testRegistryWithStdBundle(t),
		Plugins:             []config.PluginConfig{{ID: "gemini", Enabled: true}},
		FrontendRouteClaims: standardplugins.StandardFrontendRouteClaims(),
		NativeRoutes: []httpcontract.NativeRoute{{
			Method: http.MethodPost, Pattern: "/v1beta/models/{model}", OwnerID: "native",
			Handler: nativePrincipalHandler{},
		}},
	}
	mux := http.NewServeMux()
	err := MountBundledFrontends(MountBundledFrontendsInput{Mux: mux, Frontends: fe})
	if !errors.Is(err, ErrRouteConflict) {
		t.Fatalf("mount error = %v, want ErrRouteConflict", err)
	}
	if _, pattern := mux.Handler(httptest.NewRequest(http.MethodPost, "/v1beta/models/test", nil)); pattern != "" {
		t.Fatalf("conflict left %q mounted", pattern)
	}
}

func TestMountBundledFrontends_NativeDoesNotAssumeUnclaimedFrontendIsFree(t *testing.T) {
	fe := HTTPFrontendInput{
		Executor: runtime.TestExecutor(), Registry: testRegistryWithStdBundle(t),
		Plugins: []config.PluginConfig{{ID: "gemini", Enabled: true}},
		NativeRoutes: []httpcontract.NativeRoute{{
			Method: http.MethodPost, Pattern: "/v1beta/models/{model}", OwnerID: "native",
			Handler: nativePrincipalHandler{},
		}},
	}
	mux := http.NewServeMux()
	if err := MountBundledFrontends(MountBundledFrontendsInput{Mux: mux, Frontends: fe}); err == nil {
		t.Fatal("native contribution was accepted without a route inventory")
	}
	fe.NativeRoutes = nil
	if err := MountBundledFrontends(MountBundledFrontendsInput{Mux: mux, Frontends: fe}); err != nil {
		t.Fatalf("existing frontend without native routes no longer mounts: %v", err)
	}
	if _, pattern := mux.Handler(httptest.NewRequest(http.MethodPost, "/v1beta/models/test", nil)); pattern != "/v1beta/" {
		t.Fatalf("frontend pattern = %q, want /v1beta/", pattern)
	}
}

type typedNilNativeHandler struct{}

func (*typedNilNativeHandler) ServeHTTP(http.ResponseWriter, *http.Request) {}

func TestMountBundledFrontends_NativeInvalidContributionsRejectedBeforeMount(t *testing.T) {
	var typedNil *typedNilNativeHandler
	cases := []struct {
		name  string
		route httpcontract.NativeRoute
	}{
		{"nil handler", httpcontract.NativeRoute{Method: http.MethodGet, Pattern: "/v1/files", OwnerID: "native"}},
		{"typed nil handler", httpcontract.NativeRoute{Method: http.MethodGet, Pattern: "/v1/files", OwnerID: "native", Handler: typedNil}},
		{"relative pattern", httpcontract.NativeRoute{Method: http.MethodGet, Pattern: "v1/files", OwnerID: "native", Handler: nativePrincipalHandler{}}},
		{"admin plane", httpcontract.NativeRoute{Method: http.MethodGet, Pattern: "/admin/native", OwnerID: "native", Handler: nativePrincipalHandler{}}},
		{"invalid pattern", httpcontract.NativeRoute{Method: http.MethodGet, Pattern: "/v1/files/{id", OwnerID: "native", Handler: nativePrincipalHandler{}}},
		{"negative body limit", httpcontract.NativeRoute{Method: http.MethodGet, Pattern: "/v1/files", OwnerID: "native", MaxBody: -1, Handler: nativePrincipalHandler{}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			fe := HTTPFrontendInput{
				Executor:     runtime.TestExecutor(),
				Registry:     pluginreg.NewRegistry(),
				NativeRoutes: []httpcontract.NativeRoute{tc.route},
			}
			if err := MountBundledFrontends(MountBundledFrontendsInput{Mux: mux, Frontends: fe}); err == nil {
				t.Fatal("invalid native contribution was mounted")
			}
			_, pattern := mux.Handler(httptest.NewRequest(http.MethodGet, "/v1/files", nil))
			if pattern != "" {
				t.Fatalf("invalid contribution left pattern %q on the mux", pattern)
			}
		})
	}
}

// TestComposeStandardHTTP_NativeStubsPreserveResponsesAndLegacy exercises the
// frontends touched by the shared mount path with native stubs present.
func TestComposeStandardHTTP_NativeStubsPreserveResponsesAndLegacy(t *testing.T) {
	cfg := controlPlaneMountConfig(false)
	cfg.Routing.DefaultRoute = unifiedPolicyRoute
	var captured sync.Map
	ex := testkit.NewStubExecutor(t, aipapi.NewBackendCaps(aipapi.CapabilityStreaming), "ok", &captured)
	frontends := frontendInputForTest(cfg, ex, testRegistryWithStdBundle(t))
	frontends.DefaultRouteSelector = unifiedPolicyRoute
	frontends.Plugins = []config.PluginConfig{
		{ID: "openai-responses", Enabled: true},
		{ID: "openai-legacy", Enabled: true},
	}
	in := StandardHTTPInput{Core: HTTPCoreInput{Executor: ex}, Frontends: frontends}
	handler, err := ComposeStandardHTTP(context.Background(), cfg, slog.Default(), in)
	if err != nil {
		t.Fatalf("ComposeStandardHTTP: %v", err)
	}
	for _, tc := range []struct{ path, body string }{
		{"/v1/responses", `{"model":"gpt-4o-mini","stream":false,"input":[{"role":"user","content":"ping"}]}`},
		{"/v1/chat/completions", `{"model":"gpt-4o-mini","stream":false,"messages":[{"role":"user","content":"ping"}]}`},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "ok") {
			t.Fatalf("POST %s status=%d body=%q, want the frontend response", tc.path, rec.Code, rec.Body.String())
		}
	}
}

// anthropicErrorEnvelope is the native Anthropic shape: no top-level code or
// param, and the type sits inside the nested error object.
type anthropicErrorEnvelope struct {
	Type  string `json:"type"`
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

func TestComposeStandardHTTP_AnthropicBatchFallbacks(t *testing.T) {
	const (
		batchPath = "/v1/messages/batches"
		itemPath  = batchPath + "/msgbatch_abc"
	)
	configs := []struct {
		name      string
		owner     string
		pattern   string
		ownedPath string
	}{
		{name: "no contributions"},
		{name: "OpenAI Batch", owner: "native-batch-openai", pattern: "/v1/batches", ownedPath: "/v1/batches"},
		{name: "OpenAI Background", owner: "native-batch-openai-background", pattern: "/v1/responses/{id}", ownedPath: "/v1/responses/resp_abc"},
		{name: "partial Anthropic ownership", owner: "nativebatch-anthropic", pattern: batchPath + "/{id}", ownedPath: itemPath},
	}
	cases := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, batchPath, `{"requests":[]}`},
		{http.MethodPost, batchPath, strings.Repeat("x", 1<<20)},
		{http.MethodGet, batchPath, ""},
		{http.MethodGet, itemPath, ""},
		{http.MethodPost, itemPath + "/cancel", ""},
		{http.MethodDelete, itemPath, ""},
		{http.MethodGet, itemPath + "/results", ""},
	}
	for _, cfgCase := range configs {
		t.Run(cfgCase.name, func(t *testing.T) {
			cfg := controlPlaneMountConfig(false)
			core := runtime.TestExecutor()
			exec := &nativeStubExecutor{ExecutorView: core}
			frontends := frontendInputForTest(cfg, core, pluginreg.NewRegistry())
			frontends.Executor = exec
			if cfgCase.pattern != "" {
				frontends.NativeRoutes = []httpcontract.NativeRoute{{
					Method: http.MethodGet, Pattern: cfgCase.pattern, OwnerID: cfgCase.owner,
					Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						w.WriteHeader(http.StatusNoContent)
					}),
				}}
			}
			in := StandardHTTPInput{Core: HTTPCoreInput{Executor: exec}, Frontends: frontends}
			handler, err := ComposeStandardHTTP(t.Context(), cfg, slog.Default(), in)
			if err != nil {
				t.Fatalf("ComposeStandardHTTP: %v", err)
			}
			if cfgCase.ownedPath != "" {
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, cfgCase.ownedPath, nil))
				if rec.Code != http.StatusNoContent {
					t.Errorf("GET %s status = %d, want the native owner's 204", cfgCase.ownedPath, rec.Code)
				}
				rec = httptest.NewRecorder()
				handler.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/files", nil))
				if rec.Code != http.StatusNotFound || rec.Body.String() != "404 page not found\n" {
					t.Errorf("GET /v1/files = %d %q, want the generic 404", rec.Code, rec.Body.String())
				}
			}
			for _, tc := range cases {
				if tc.method == http.MethodGet && tc.path == cfgCase.ownedPath {
					continue
				}
				rec := httptest.NewRecorder()
				req := httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, strings.NewReader(tc.body))
				req.Header.Set("anthropic-version", "2026-10-21")
				handler.ServeHTTP(rec, req)
				var env anthropicErrorEnvelope
				if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
					t.Errorf("%s %s returned %d %q, want the Anthropic 404: %v", tc.method, tc.path, rec.Code, rec.Body.String(), err)
					continue
				}
				if rec.Code != http.StatusNotFound || env.Type != "error" || env.Error.Type != "not_found_error" || env.Error.Message == "" {
					t.Errorf("%s %s returned %d %+v, want the Anthropic 404 with a message", tc.method, tc.path, rec.Code, env)
				}
			}
			if got := exec.calls.Load(); got != 0 {
				t.Fatalf("executor calls = %d, want zero upstream calls", got)
			}
		})
	}
}

func TestComposeStandardHTTP_AnthropicBatchFallbackYieldsToConfiguredHealth(t *testing.T) {
	cfg := controlPlaneMountConfig(false)
	cfg.Diagnostics.HealthPath = "/v1/messages/batches"
	exec := runtime.TestExecutor()
	frontends := frontendInputForTest(cfg, exec, pluginreg.NewRegistry())
	frontends.NativeRoutes = []httpcontract.NativeRoute{{
		Method: http.MethodGet, Pattern: "/v1/batches", OwnerID: "native-batch-openai", Handler: http.NotFoundHandler(),
	}}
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

// nativeBatchClaim is the Enterprise Anthropic batch owner: all six patterns,
// spelled with the one placeholder the stub table uses.
func nativeBatchClaim() []httpcontract.NativeRoute {
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	route := func(method, pattern string) httpcontract.NativeRoute {
		return httpcontract.NativeRoute{Method: method, Pattern: pattern, OwnerID: "nativebatch-anthropic", Handler: handler}
	}
	return []httpcontract.NativeRoute{
		route(http.MethodPost, "/v1/messages/batches"),
		route(http.MethodGet, "/v1/messages/batches"),
		route(http.MethodGet, httpcontract.NativeAnthropicBatchPath),
		route(http.MethodPost, httpcontract.NativeAnthropicBatchPath+"/cancel"),
		route(http.MethodDelete, httpcontract.NativeAnthropicBatchPath),
		route(http.MethodGet, httpcontract.NativeAnthropicBatchPath+"/results"),
	}
}

// TestMountBundledFrontends_AnthropicBatchClaimsCoexistWithMessages proves the
// Enterprise owner may claim every batch pattern while the anthropic frontend
// keeps POST /v1/messages, and that both surfaces serve afterwards.
func TestMountBundledFrontends_AnthropicBatchClaimsCoexistWithMessages(t *testing.T) {
	mux := http.NewServeMux()
	fe := HTTPFrontendInput{
		Executor:      runtime.TestExecutor(),
		Registry:      testRegistryWithStdBundle(t),
		Plugins:       []config.PluginConfig{{ID: "anthropic", Enabled: true}},
		RoutePrefixes: []string{"/v1"},
		NativeRoutes:  nativeBatchClaim(),
	}
	fe.FrontendRouteClaims = map[string]httpcontract.FrontendRouteClaims{
		"anthropic": func(_ string, _ yaml.Node) ([]httpcontract.RouteClaim, error) {
			return []httpcontract.RouteClaim{{OwnerID: "anthropic", Method: http.MethodPost, Path: "/v1/messages", Kind: "anthropic_messages"}}, nil
		},
	}
	if err := MountBundledFrontends(MountBundledFrontendsInput{Mux: mux, Frontends: fe}); err != nil {
		t.Fatalf("MountBundledFrontends with both owners: %v", err)
	}
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/v1/messages/batches"},
		{http.MethodGet, "/v1/messages/batches"},
		{http.MethodGet, "/v1/messages/batches/msgbatch_abc"},
		{http.MethodPost, "/v1/messages/batches/msgbatch_abc/cancel"},
		{http.MethodDelete, "/v1/messages/batches/msgbatch_abc"},
		{http.MethodGet, "/v1/messages/batches/msgbatch_abc/results"},
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("%s %s status = %d, want the native owner's 204", tc.method, tc.path, rec.Code)
		}
	}
	if _, pattern := mux.Handler(httptest.NewRequest(http.MethodPost, "/v1/messages", nil)); pattern == "" {
		t.Fatal("POST /v1/messages lost its owner")
	}
}

// TestMountBundledFrontends_AnthropicBatchClaimCollisionFailsBuild proves a
// batch pattern that collides with an existing owner still fails before mux
// mutation.
func TestMountBundledFrontends_AnthropicBatchClaimCollisionFailsBuild(t *testing.T) {
	mux := http.NewServeMux()
	fe := HTTPFrontendInput{
		Executor:      runtime.TestExecutor(),
		Registry:      testRegistryWithStdBundle(t),
		Plugins:       []config.PluginConfig{{ID: "anthropic", Enabled: true}},
		RoutePrefixes: []string{"/v1"},
		NativeRoutes:  nativeBatchClaim(),
	}
	fe.FrontendRouteClaims = map[string]httpcontract.FrontendRouteClaims{
		"anthropic": func(_ string, _ yaml.Node) ([]httpcontract.RouteClaim, error) {
			return []httpcontract.RouteClaim{{OwnerID: "anthropic", Method: http.MethodGet, Path: "/v1/messages/batches", Kind: "collision"}}, nil
		},
	}
	err := MountBundledFrontends(MountBundledFrontendsInput{Mux: mux, Frontends: fe})
	if !errors.Is(err, ErrRouteConflict) {
		t.Fatalf("collision error = %v, want ErrRouteConflict", err)
	}
	if _, pattern := mux.Handler(httptest.NewRequest(http.MethodGet, "/v1/messages/batches", nil)); pattern != "" {
		t.Fatalf("colliding route was mounted with pattern %q", pattern)
	}
}
