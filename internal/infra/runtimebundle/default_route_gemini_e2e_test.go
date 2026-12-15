package runtimebundle_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/stdhttp"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
)

// TestGeminiNamedModel_RegisteredAliasAndRejectPrecedeTheDefaultRoute proves
// the Gemini frontend resolves its URL-path model through the same
// named-model order as body-model frontends: a registry-exact native model or
// an alias on the URL model wins over the configured default route, and under
// routing.unknown_model=reject an unknown model is refused with no upstream
// call — never silently served by the default route with no degradation
// record.
func TestGeminiNamedModel_RegisteredAliasAndRejectPrecedeTheDefaultRoute(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "gemini-test-key")

	serve := func(t *testing.T, publishedModel, modelVersion string) (*httptest.Server, *atomic.Int32, *atomic.Pointer[string]) {
		t.Helper()
		var calls atomic.Int32
		var lastPath atomic.Pointer[string]
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "GenerateContent") {
				calls.Add(1)
				path := r.URL.Path
				lastPath.Store(&path)
				w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
				w.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprintf(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"ok\"}]},\"role\":\"model\"}],\"modelVersion\":%q,\"usageMetadata\":{\"promptTokenCount\":1,\"candidatesTokenCount\":1,\"totalTokenCount\":2}}\n\n", modelVersion)
				return
			}
			if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/v1beta/models") {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"models":[{"name":"models/%s","displayName":"Flash"}]}`, publishedModel)
				return
			}
			http.NotFound(w, r)
		}))
		t.Cleanup(upstream.Close)
		return upstream, &calls, &lastPath
	}

	// Backend A is the configured default route's backend. It speaks the
	// OpenAI-compatible wire protocol; the Gemini frontend reaches it through
	// the canonical core like any other backend.
	var callsA atomic.Int32
	upstreamA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"object":"list","data":[{"id":"good-a"}]}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/chat/completions") {
			callsA.Add(1)
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(w, "data: {\"id\":\"chatcmpl-a\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":null}]}\n\ndata: [DONE]\n\n")
			return
		}
		http.NotFound(w, r)
	}))
	defer upstreamA.Close()

	upstreamB, callsB, lastPathB := serve(t, "gemini-2.5-pro", "gemini-2.5-pro")

	logs := &syncLogBuffer{}
	cfg := fmt.Sprintf(`server:
  address: "127.0.0.1:0"
routing:
  max_attempts: 1
  default_route: "wire-a:good-a"
  unknown_model: reject
model_aliases:
  - pattern: "^friendly-gemini$"
    replacement: "gemini-b:gemini-2.5-pro"
continuity:
  in_memory: true
  store: memory
logging:
  level: warn
  format: json
diagnostics:
  enabled: false
plugins:
  frontends:
    - id: gemini
      enabled: true
      config: {}
  backends:
    - kind: custom-openai-legacy-compatible
      id: wire-a
      enabled: true
      config:
        backend_prefix: wire-a
        base_url: %q
    - kind: gemini
      id: gemini-b
      enabled: true
      config:
        base_url: %q
`, upstreamA.URL+"/v1", upstreamB.URL)

	cfgPath := filepath.Join(t.TempDir(), "gemini-named-model-e2e.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	host, err := runtimebundle.BuildHost(t.Context(), runtimebundle.BuildHostInput{
		ConfigPath:      cfgPath,
		Mandatory:       aipsdk.StandardDistributionRequirements(),
		LogWriter:       logs,
		HandlerComposer: stdhttp.ComposeStandardHTTP,
	})
	if err != nil {
		t.Fatalf("BuildHost: %v", err)
	}
	hostServeCleanup(t, host)

	generate := func(model string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1beta/models/"+model+":generateContent", strings.NewReader(
			`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		host.HTTPHandler().ServeHTTP(rec, req)
		return rec
	}

	// An alias on the URL-path model wins over the configured default route
	// (wire-a) and reaches backend B with the alias's model.
	rec := generate("friendly-gemini")
	if rec.Code != http.StatusOK {
		t.Fatalf("alias model: status = %d body = %s", rec.Code, rec.Body.String())
	}
	if callsB.Load() != 1 || callsA.Load() != 0 {
		t.Fatalf("alias model: calls A=%d B=%d, want A=0 B=1", callsA.Load(), callsB.Load())
	}
	if path := lastPathB.Load(); path == nil || !strings.Contains(*path, "/v1beta/models/gemini-2.5-pro:") {
		t.Fatalf("alias model: upstream B path = %v, want the gemini-2.5-pro model", path)
	}

	// A registry-exact native model resolves through the same lookup: the
	// published Gemini inventory binds the bare model to backend B without
	// falling through to the configured default route (wire-a).
	rec = generate("gemini-2.5-pro")
	if rec.Code != http.StatusOK {
		t.Fatalf("registered model: status = %d body = %s", rec.Code, rec.Body.String())
	}
	if callsB.Load() != 2 || callsA.Load() != 0 {
		t.Fatalf("registered model: calls A=%d B=%d, want A=0 B=2", callsA.Load(), callsB.Load())
	}
	if path := lastPathB.Load(); path == nil || !strings.Contains(*path, "/v1beta/models/gemini-2.5-pro:") {
		t.Fatalf("registered model: upstream B path = %v, want the gemini-2.5-pro model", path)
	}

	// Under reject, an unknown model never reaches an upstream: the default
	// route is a degradation the operator must opt into, not a silent sink.
	rec = generate("unknown-gemini")
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "NOT_FOUND") {
		t.Fatalf("unknown model: status = %d body = %s, want 404 NOT_FOUND", rec.Code, rec.Body.String())
	}
	if callsB.Load() != 2 || callsA.Load() != 0 {
		t.Fatalf("unknown model: calls A=%d B=%d, want no new upstream call", callsA.Load(), callsB.Load())
	}
	if strings.Contains(logs.String(), `"requested_model":"unknown-gemini"`) {
		t.Error("a rejected model was reported as a served default-route fallback")
	}
}

// TestDefaultRoute_GeminiRequestUsesTheDefaultRoute proves the Gemini frontend
// routes a client that named no route to the default route, and that the
// backend receives the model id it published.
//
// The frontend resolves its route from the URL-path model, so the route's
// origin is established where the route is chosen. The request then runs the
// default route, and the model the backend receives is the id it serves, not
// the registry's canonical id.
func TestDefaultRoute_GeminiRequestUsesTheDefaultRoute(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "gemini-test-key")

	var (
		generateCalls atomic.Int32
		lastModelPath atomic.Pointer[string]
		published     atomic.Pointer[string]
	)
	published.Store(new("gemini-2.0-flash"))

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/v1beta/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"models":[{"name":"models/%s","displayName":"Flash"}]}`, *published.Load())
			return
		}
		if strings.Contains(r.URL.Path, ":streamGenerateContent") {
			generateCalls.Add(1)
			path := r.URL.Path
			lastModelPath.Store(&path)
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"ok\"}],\"role\":\"model\"}}],\"modelVersion\":\"gemini-2.0-flash\",\"usageMetadata\":{\"promptTokenCount\":1,\"candidatesTokenCount\":1,\"totalTokenCount\":2}}\n\n")
			return
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()

	cfg := fmt.Sprintf(`server:
  address: "127.0.0.1:0"
routing:
  max_attempts: 1
continuity:
  in_memory: true
  store: memory
logging:
  level: error
  format: text
diagnostics:
  enabled: false
plugins:
  frontends:
    - id: gemini
      enabled: true
      config: {}
  backends:
    - kind: gemini
      id: gemini-backend
      enabled: true
      config:
        base_url: %q
`, upstream.URL)

	cfgPath := filepath.Join(t.TempDir(), "gemini-default-route-e2e.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	host, err := runtimebundle.BuildHost(t.Context(), runtimebundle.BuildHostInput{
		ConfigPath:      cfgPath,
		Mandatory:       aipsdk.StandardDistributionRequirements(),
		LogWriter:       io.Discard,
		HandlerComposer: stdhttp.ComposeStandardHTTP,
	})
	if err != nil {
		t.Fatalf("BuildHost: %v", err)
	}
	hostServeCleanup(t, host)

	// The operator read model: the route the operator is told about.
	snap, err := runtimebundle.InspectRoutes(t.Context(), runtimebundle.InspectInput{
		ConfigPath: cfgPath,
		Mandatory:  aipsdk.StandardDistributionRequirements(),
	})
	if err != nil {
		t.Fatalf("InspectRoutes: %v", err)
	}
	const wantRoute = "gemini-backend:gemini-2.0-flash"
	if snap.EffectiveDefaultRoute != wantRoute {
		t.Fatalf("advertised default route = %q want %q", snap.EffectiveDefaultRoute, wantRoute)
	}
	// The Gemini backend kind has a canonical default model, so its default
	// route is that model, not a discovered one.
	if snap.EffectiveDefaultRouteSource != "canonical_default_model" {
		t.Fatalf("advertised default route source = %q", snap.EffectiveDefaultRouteSource)
	}

	// The upstream withdraws the model the generation's default route names.
	published.Store(new("gemini-2.5-pro"))
	registry := runtimebundle.HostModelRegistryRuntime(host)
	if registry == nil {
		t.Fatal("expected the active generation to own a model registry runtime")
	}
	registry.RunRefresh(t.Context())

	// A URL-path model with no route prefix falls back to the default route.
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/plain-model:generateContent", strings.NewReader(
		`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	host.HTTPHandler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	if generateCalls.Load() == 0 {
		t.Fatal("the derived default route served no request")
	}
	path := lastModelPath.Load()
	if path == nil {
		t.Fatal("the backend received no request")
	}
	if !strings.Contains(*path, "/v1beta/models/gemini-2.0-flash:") {
		t.Fatalf("upstream path = %q want the model id the backend published", *path)
	}
	if strings.Contains(*path, "google/") {
		t.Fatalf("upstream path = %q: the canonical id must not be sent as the wire model", *path)
	}
}

// TestGeminiNamedModel_BareNativeModelReachesGeminiBackendInMultiBackendHost
// proves registry step 1 for a Gemini backend alongside another backend: the
// Gemini kind's discovered inventory publishes in a multi-backend host, and a
// bare native model id named in the URL path reaches that Gemini backend —
// not the configured default route's backend.
func TestGeminiNamedModel_BareNativeModelReachesGeminiBackendInMultiBackendHost(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "gemini-test-key")

	var wireCalls, geminiCalls atomic.Int32
	var wireListCalls, geminiListCalls atomic.Int32
	var lastPath atomic.Pointer[string]
	wireUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/models" {
			wireListCalls.Add(1)
			_, _ = fmt.Fprint(w, `{"object":"list","data":[{"id":"good-a"}]}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/chat/completions") {
			wireCalls.Add(1)
		}
		_, _ = fmt.Fprint(w, `{}`)
	}))
	// t.Cleanup (registered before hostServeCleanup) runs after host.Close.
	t.Cleanup(wireUpstream.Close)

	geminiUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/v1beta/models" {
			geminiListCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"models":[{"name":"models/gemini-2.5-pro","displayName":"Pro"}]}`)
			return
		}
		if strings.Contains(r.URL.Path, "streamGenerateContent") {
			geminiCalls.Add(1)
			path := r.URL.Path
			lastPath.Store(&path)
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			_, _ = fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"ok\"}],\"role\":\"model\"}}],\"modelVersion\":\"gemini-2.5-pro\",\"usageMetadata\":{\"promptTokenCount\":1,\"candidatesTokenCount\":1,\"totalTokenCount\":2}}\n\n")
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(geminiUpstream.Close)

	cfg := fmt.Sprintf(`server:
  address: "127.0.0.1:0"
routing:
  max_attempts: 1
  default_route: "wire-a:good-a"
continuity:
  in_memory: true
  store: memory
logging:
  level: error
  format: text
diagnostics:
  enabled: false
plugins:
  frontends:
    - id: gemini
      enabled: true
      config: {}
  backends:
    - kind: custom-openai-legacy-compatible
      id: wire-a
      enabled: true
      config:
        backend_prefix: wire-a
        base_url: %q
    - kind: gemini
      id: gemini-b
      enabled: true
      config:
        base_url: %q
`, wireUpstream.URL+"/v1", geminiUpstream.URL)

	cfgPath := filepath.Join(t.TempDir(), "gemini-bare-native-multi-e2e.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	host, err := runtimebundle.BuildHost(t.Context(), runtimebundle.BuildHostInput{
		ConfigPath:      cfgPath,
		Mandatory:       aipsdk.StandardDistributionRequirements(),
		LogWriter:       io.Discard,
		HandlerComposer: stdhttp.ComposeStandardHTTP,
	})
	if err != nil {
		t.Fatalf("BuildHost: %v", err)
	}
	hostServeCleanup(t, host)

	registry := runtimebundle.HostModelRegistryRuntime(host)
	if registry == nil {
		t.Fatal("expected the active generation to own a model registry runtime")
	}
	// Both backends must publish inventory in the multi-backend host: the
	// claim is multi-backend publication, not only the Gemini backend's.
	assertDiscoveriesOK := func(phase string) {
		foundWire, foundGemini := false, false
		for _, disc := range registry.Diagnostics().BackendDiscoveries {
			switch disc.BackendID {
			case "wire-a":
				foundWire = true
				if string(disc.Status) != "ok" || disc.ModelCount < 1 {
					t.Fatalf("%s: wire-a discovery = %+v, want ok with the published model", phase, disc)
				}
			case "gemini-b":
				foundGemini = true
				if string(disc.Status) != "ok" || disc.ModelCount < 1 {
					t.Fatalf("%s: gemini-b discovery = %+v, want ok with the published model", phase, disc)
				}
			}
		}
		if !foundWire {
			t.Fatalf("%s: wire-a discovery missing from registry diagnostics", phase)
		}
		if !foundGemini {
			t.Fatalf("%s: gemini-b discovery missing from registry diagnostics", phase)
		}
	}
	assertDiscoveriesOK("after build")

	// The publication must also survive a refresh cycle in the multi-backend
	// host, not only the initial build. A failed refresh retains last-good
	// rows (Diagnostics then reports the failed attempt), and a skipped
	// refresh never re-queries the upstreams; pin both observations, not
	// just the retained routing below.
	wireListsBefore, geminiListsBefore := wireListCalls.Load(), geminiListCalls.Load()
	registry.RunRefresh(t.Context())
	if got := wireListCalls.Load(); got <= wireListsBefore {
		t.Fatalf("RunRefresh did not re-query wire-a discovery: list calls before=%d after=%d", wireListsBefore, got)
	}
	if got := geminiListCalls.Load(); got <= geminiListsBefore {
		t.Fatalf("RunRefresh did not re-query gemini-b discovery: list calls before=%d after=%d", geminiListsBefore, got)
	}
	assertDiscoveriesOK("after RunRefresh")

	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:generateContent", strings.NewReader(
		`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	host.HTTPHandler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	if geminiCalls.Load() != 1 || wireCalls.Load() != 0 {
		t.Fatalf("calls gemini=%d wire=%d, want gemini=1 wire=0 (bare native model must reach its registry backend, not the default route)", geminiCalls.Load(), wireCalls.Load())
	}
	path := lastPath.Load()
	if path == nil || !strings.Contains(*path, "/v1beta/models/gemini-2.5-pro:") {
		t.Fatalf("upstream path = %v, want the bare native model on the Gemini backend", path)
	}
}
