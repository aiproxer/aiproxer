package aipruntime

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/bedrock"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	bpkit "github.com/aiproxer/aiproxer/internal/testkit/backendplugin"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type nativeRouteTestHandler struct{}

func (*nativeRouteTestHandler) ServeHTTP(http.ResponseWriter, *http.Request) {}

func nativeDogfoodConfigPath(t *testing.T, extra string) string {
	t.Helper()
	raw, err := os.ReadFile(bpkit.WriteDogfoodLocalStubConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "cfg.yaml")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(raw, []byte(extra)...), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRuntime_NativeOperationsRequireNativeHost(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		runtime *Runtime
	}{
		{"nil runtime", nil},
		{"no host", &Runtime{}},
		{"non-native host", &Runtime{serveHost: &serveScheduleHost{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := tc.runtime.PlanNative(t.Context(), NativePlanRequest{}); !errors.Is(err, ErrNativeBindingGone) {
				t.Fatalf("planning error = %v, want ErrNativeBindingGone", err)
			}
			if err := tc.runtime.WithNativeAdmission(t.Context(), "backend", "binding", func() error {
				t.Fatal("admission callback invoked without native host")
				return nil
			}); !errors.Is(err, ErrNativeBindingGone) {
				t.Fatalf("admission error = %v, want ErrNativeBindingGone", err)
			}
			if requester, err := tc.runtime.NativeTransport(t.Context(), "backend", "binding"); requester != nil || !errors.Is(err, ErrNativeBindingGone) {
				t.Fatalf("transport = %v, %v; want nil, ErrNativeBindingGone", requester, err)
			}
		})
	}
}

// TestBuild_NativeAPIsCapabilityThreading proves the public capability reaches
// the strict config gate: the same raw subtree is refused in OSS and admitted
// only by an Enterprise composition.
func TestBuild_NativeAPIsCapabilityThreading(t *testing.T) {
	ctx := context.Background()
	path := nativeDogfoodConfigPath(t, "\nnative_apis:\n  openai_batch:\n    enabled: false\n")
	if _, err := Build(ctx, Options{ConfigPath: path}); err == nil ||
		!strings.Contains(err.Error(), "native_apis requires AIProxer Enterprise") {
		t.Fatalf("OSS Build error = %v, want the native_apis Enterprise diagnostic", err)
	}
	rt, err := Build(ctx, Options{
		ConfigPath:             path,
		EnterpriseCapabilities: []EnterpriseCapability{CapabilityNativeBatch},
	})
	if err != nil {
		t.Fatalf("Build with CapabilityNativeBatch: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close(ctx) })
}

func TestBuild_NativeEnrollmentRequiresCapability(t *testing.T) {
	_, err := Build(t.Context(), Options{
		ConfigPath: nativeDogfoodConfigPath(t, ""),
		NativeEnrollment: func(yaml.Node, string, string, []string, time.Time) (NativeEnrollment, error) {
			t.Fatal("OSS Build called the credential verifier")
			return NativeEnrollment{}, nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "Options.NativeEnrollment requires AIProxer Enterprise") {
		t.Fatalf("Build error = %v, want native enrollment capability refusal", err)
	}
}

// TestBuild_NativeRouteValidation is the public boundary negative set. Every
// rejection happens before a host is built or a mux is mutated.
func TestBuild_NativeRouteValidation(t *testing.T) {
	ctx := context.Background()
	path := nativeDogfoodConfigPath(t, "")
	valid := NativeRoute{
		Method: http.MethodGet, Pattern: "/v1/batches/{id}", OwnerID: "native-batch-test",
		Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
	}
	var typedNil *nativeRouteTestHandler
	withCap := []EnterpriseCapability{CapabilityNativeBatch}
	cases := []struct {
		name      string
		routes    []NativeRoute
		caps      []EnterpriseCapability
		wantError string
	}{
		{
			name: "routes require capability", routes: []NativeRoute{valid},
			wantError: "requires AIProxer Enterprise",
		},
		{
			name: "nil handler", caps: withCap,
			routes:    []NativeRoute{{Method: http.MethodGet, Pattern: "/v1/files", OwnerID: "native"}},
			wantError: "nil handler",
		},
		{
			name: "typed nil handler", caps: withCap,
			routes:    []NativeRoute{{Method: http.MethodGet, Pattern: "/v1/files", OwnerID: "native", Handler: typedNil}},
			wantError: "nil handler",
		},
		{
			name: "relative pattern", caps: withCap,
			routes:    []NativeRoute{{Method: http.MethodGet, Pattern: "v1/files", OwnerID: "native", Handler: valid.Handler}},
			wantError: "must be absolute",
		},
		{
			name: "admin plane", caps: withCap,
			routes:    []NativeRoute{{Method: http.MethodGet, Pattern: "/admin/native", OwnerID: "native", Handler: valid.Handler}},
			wantError: "admin plane",
		},
		{
			name: "invalid pattern", caps: withCap,
			routes:    []NativeRoute{{Method: http.MethodGet, Pattern: "/v1/files/{id", OwnerID: "native", Handler: valid.Handler}},
			wantError: "invalid ServeMux pattern",
		},
		{
			name: "conflicting owners", caps: withCap,
			routes: []NativeRoute{
				{Method: http.MethodGet, Pattern: "/v1/files", OwnerID: "native-a", Handler: valid.Handler},
				{Method: http.MethodGet, Pattern: "/v1/files", OwnerID: "native-b", Handler: valid.Handler},
			},
			wantError: "conflict",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Build(ctx, Options{
				ConfigPath: path, EnterpriseCapabilities: tc.caps, NativeRoutes: tc.routes,
			})
			if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("Build error = %v, want %q", err, tc.wantError)
			}
		})
	}
}

func TestBuild_NativePlanThroughRealRuntime(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "synthetic-native-test")
	path := nativeDogfoodConfigPath(t, "\nnative_apis:\n  openai_batch:\n    enabled: false\n")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const disabled = "    - id: openai-legacy\n      enabled: false\n      config: {}"
	const enabled = `    - id: openai-legacy
      enabled: true
      config:
        models:
          items:
            - canonical_id: openai/test-native
              native_id: test-native`
	if !strings.Contains(string(raw), disabled) {
		t.Fatal("test config no longer has the expected backend row")
	}
	body := strings.Replace(string(raw), disabled, enabled, 1)
	body = strings.Replace(body, "id: reasoning-output-preservation\n      enabled: true", "id: reasoning-output-preservation\n      enabled: false", 1)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	directive, err := aipapi.NewAutomaticCacheControl(aipapi.AutomaticCacheTTL5m)
	if err != nil {
		t.Fatal(err)
	}
	var rt *Runtime
	rt, err = Build(t.Context(), Options{
		ConfigPath: path, EnterpriseCapabilities: []EnterpriseCapability{CapabilityNativeBatch},
		NativeEnrollment: func(_ yaml.Node, id, protocol string, candidates []string, now time.Time) (NativeEnrollment, error) {
			if id != "openai-legacy" || protocol != "openai" || len(candidates) == 0 || candidates[0] != "synthetic-native-test" {
				return NativeEnrollment{}, fmt.Errorf("unexpected credential snapshot")
			}
			return NativeEnrollment{Reference: "opaque-test", Origin: "https://api.openai.com/v1", Expires: now.Add(time.Hour), Allows: func(string, string) bool { return false }}, nil
		},
		NativeRoutes: []NativeRoute{{
			Method: http.MethodPost, Pattern: "/v1/batches", OwnerID: "native-test",
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				plan, err := rt.PlanNative(r.Context(), NativePlanRequest{
					Selector: "openai-legacy:openai/test-native", Protocol: "openai", Endpoint: "/v1/chat/completions",
					Call: aipapi.Call{SemanticExtensions: []aipapi.SemanticExtension{directive}},
				})
				if err != nil || plan.CredentialRef != "opaque-test" || plan.UpstreamModel != "test-native" {
					t.Errorf("native plan: %+v, %v", plan, err)
					return
				}
				if len(plan.Unapplied) != 1 || plan.Unapplied[0] != string(aipapi.CapabilityAutomaticCacheControl) {
					t.Errorf("unapplied = %v; want automatic cache control", plan.Unapplied)
					return
				}
				if _, err := rt.PlanNative(r.Context(), NativePlanRequest{
					Selector: "openai-legacy:openai/test-native", Protocol: "anthropic", Endpoint: "/v1/messages",
				}); !errors.Is(err, ErrNativeProtocolMismatch) {
					t.Errorf("foreign protocol: %v, want ErrNativeProtocolMismatch", err)
					return
				}
				requester, err := rt.NativeTransport(r.Context(), plan.BackendID, plan.CredentialRef)
				if err != nil {
					t.Errorf("native transport availability: %v", err)
					return
				}
				if resp, err := requester.Do(r.Context(), NativeHTTPRequest{Method: http.MethodGet, Path: "https://example.invalid/files"}); resp != nil || err == nil {
					t.Error("requester accepted an absolute destination")
					return
				}
				if got, err := rt.NativeTransport(r.Context(), plan.BackendID, "different-binding"); got != nil || !errors.Is(err, ErrNativeBindingGone) {
					t.Errorf("different binding: %v, want ErrNativeBindingGone", err)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			}),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close(context.Background()) })
	rec := httptest.NewRecorder()
	rt.serveHost.HTTPHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/batches", nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, body = %q", rec.Code, rec.Body.String())
	}
}

func TestBuild_NativeBedrockPlanAndTransport(t *testing.T) {
	const region = "eu-central-1"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/model-invocation-job" ||
			!strings.Contains(r.Header.Get("Authorization"), "/"+region+"/bedrock/aws4_request") {
			t.Error("upstream did not receive the planned signed create")
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	path := nativeDogfoodConfigPath(t, "")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const disabled = "    - id: bedrock\n      enabled: false\n      config: {}"
	enabled := fmt.Sprintf(`    - id: bedrock
      enabled: true
      config:
        region: %s
        access_key_id: AKIDEXAMPLE
        secret_access_key: synthetic-native-test
        base_endpoint: %s
        disable_https: true
        models:
          source: inline
          items:
            - canonical_id: bedrock/test-native
              native_id: test-native`, region, server.URL)
	if !strings.Contains(string(raw), disabled) {
		t.Fatal("missing bedrock config row")
	}
	body := strings.Replace(string(raw), disabled, enabled, 1)
	body = strings.Replace(body, "id: reasoning-output-preservation\n      enabled: true", "id: reasoning-output-preservation\n      enabled: false", 1)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	var rt *Runtime
	rt, err = Build(t.Context(), Options{
		ConfigPath: path, EnterpriseCapabilities: []EnterpriseCapability{CapabilityNativeBatch},
		NativeRoutes: []NativeRoute{{
			Method: http.MethodPost, Pattern: "/model-invocation-job", OwnerID: "native-test",
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				plan, err := rt.PlanNative(r.Context(), NativePlanRequest{
					Selector: "bedrock:bedrock/test-native", Protocol: bedrock.NativeBatchProtocol, Endpoint: bedrock.NativeBatchEndpoint,
				})
				if err != nil || plan.CredentialRef == "" || plan.CloudRegion != region || plan.ControlPlaneOrigin != server.URL {
					t.Errorf("native bedrock plan: %+v, %v", plan, err)
					return
				}
				requester, err := rt.NativeTransport(r.Context(), plan.BackendID, plan.CredentialRef)
				if err != nil {
					t.Errorf("native transport: %v", err)
					return
				}
				resp, err := requester.Do(r.Context(), NativeHTTPRequest{
					Method: http.MethodPost, Path: bedrock.ControlPlaneJobsPath, Body: strings.NewReader("{}"),
				})
				if err != nil {
					t.Errorf("native create: %v", err)
					return
				}
				_ = resp.Body.Close()
				w.WriteHeader(http.StatusNoContent)
			}),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close(context.Background()) })
	rec := httptest.NewRecorder()
	rt.serveHost.HTTPHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/model-invocation-job", nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, body = %q", rec.Code, rec.Body.String())
	}
}

func TestBuild_NativeAnthropicPlansMixedModels(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "synthetic-native-test")
	path := nativeDogfoodConfigPath(t, "")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const disabled = "    - id: anthropic\n      enabled: false\n      config: {}"
	const enabled = `    - id: anthropic
      enabled: true
      config:
        models:
          source: inline
          items:
            - canonical_id: anthropic/claude-sonnet-test
              native_id: claude-sonnet-test
            - canonical_id: anthropic/claude-haiku-test
              native_id: claude-haiku-test`
	if !strings.Contains(string(raw), disabled) {
		t.Fatal("test config no longer has the expected backend row")
	}
	body := strings.Replace(string(raw), disabled, enabled, 1)
	body = strings.Replace(body, "dogfood-local:stub-default", "anthropic:claude-sonnet-test", 1)
	body = strings.Replace(body, "id: reasoning-output-preservation\n      enabled: true", "id: reasoning-output-preservation\n      enabled: false", 1)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	var rt *Runtime
	rt, err = Build(t.Context(), Options{
		ConfigPath: path, EnterpriseCapabilities: []EnterpriseCapability{CapabilityNativeBatch},
		NativeEnrollment: func(_ yaml.Node, id, protocol string, candidates []string, now time.Time) (NativeEnrollment, error) {
			if id != "anthropic" || protocol != "anthropic" || len(candidates) == 0 || candidates[0] != "synthetic-native-test" {
				return NativeEnrollment{}, fmt.Errorf("unexpected credential snapshot")
			}
			return NativeEnrollment{Reference: "opaque-test", Origin: "https://api.anthropic.com", Expires: now.Add(time.Hour), Allows: func(string, string) bool { return false }}, nil
		},
		NativeRoutes: []NativeRoute{{
			Method: http.MethodPost, Pattern: "/v1/messages/batches", OwnerID: "native-test",
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for _, model := range []string{"claude-sonnet-test", "claude-haiku-test"} {
					route := httpcontract.ResolveNativeRoute(r.Context(), model, true)
					plan, err := rt.PlanNative(routing.WithRouteOrigin(r.Context(), route.Origin), NativePlanRequest{
						Selector: route.Selector, Protocol: "anthropic", Endpoint: "/v1/messages",
					})
					if err != nil || plan.BackendID != "anthropic" || plan.CredentialRef != "opaque-test" ||
						plan.Model != model || plan.UpstreamModel != model {
						t.Errorf("model %q planned as %+v, %v", model, plan, err)
						return
					}
				}
				w.WriteHeader(http.StatusNoContent)
			}),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close(context.Background()) })
	rec := httptest.NewRecorder()
	rt.serveHost.HTTPHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages/batches", nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, body = %q", rec.Code, rec.Body.String())
	}
}

// TestBuild_NativeRouteMountedThroughRealRuntime proves the accepted seam
// reaches the real composed mux while the remaining native paths stay inert.
func TestBuild_NativeRouteMountedThroughRealRuntime(t *testing.T) {
	ctx := context.Background()
	path := nativeDogfoodConfigPath(t, "")
	rt, err := Build(ctx, Options{
		ConfigPath:             path,
		EnterpriseCapabilities: []EnterpriseCapability{CapabilityNativeBatch},
		NativeRoutes: []NativeRoute{{
			Method: http.MethodGet, Pattern: "/v1/batches/{id}", OwnerID: "native-batch-test",
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = fmt.Fprint(w, "native-contribution:"+r.PathValue("id"))
			}),
		}},
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close(ctx) })
	handler := rt.serveHost.HTTPHandler()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/batches/batch-7", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "native-contribution:batch-7" {
		t.Fatalf("contributed route status=%d body=%q", rec.Code, rec.Body.String())
	}

	// The single fake contribution deliberately covers only batches; an
	// unclaimed native path stays unmounted rather than falling through to an
	// upstream or broadening the mount scope.
	unclaimedRec := httptest.NewRecorder()
	handler.ServeHTTP(unclaimedRec, httptest.NewRequest(http.MethodGet, "/v1/files/file-7", nil))
	if unclaimedRec.Code != http.StatusNotFound {
		t.Fatalf("unclaimed file path status=%d body=%q", unclaimedRec.Code, unclaimedRec.Body.String())
	}
}
