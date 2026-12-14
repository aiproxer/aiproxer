package runtimebundle_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	ssessionapp "github.com/aiproxer/aiproxer/internal/core/securesession/app"
	securedomain "github.com/aiproxer/aiproxer/internal/core/securesession/domain"
	"github.com/aiproxer/aiproxer/internal/infra/conversationview"
	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/pluginreg"
	"github.com/aiproxer/aiproxer/internal/stdhttp"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	sdkreload "github.com/aiproxer/aiproxer/pkg/aipsdk/configreload"
	aipfeature "github.com/aiproxer/aiproxer/pkg/aipsdk/feature"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/localturn"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// TestStockHost_ParallelToolCalls_StripsUnsupportedControl verifies that o1 and o3 requests
// requesting parallel_tool_calls: true execute canonically, where
// ApplyNegotiatedDowngrades soft-strips parallel_tool_calls
// (call.Options.ParallelToolCalls == nil).
func TestStockHost_ParallelToolCalls_StripsUnsupportedControl(t *testing.T) {
	t.Parallel()

	var (
		openCanonicalCalls    atomic.Int32
		capturedCanonicalCall atomic.Pointer[aipapi.Call]
	)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"object":"list","data":[{"id":"gpt-4o"},{"id":"o1"},{"id":"o3-mini"}]}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/chat/completions") {
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(w, "data: {\"id\":\"chatcmpl-o\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"o-ok\"},\"finish_reason\":null}]}\n\ndata: [DONE]\n\n")
			return
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()

	customYAML := fmt.Sprintf(`server:
  address: "127.0.0.1:0"

routing:
  max_attempts: 3
  default_route: "wire-backend:o1"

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
    - id: openai-legacy
      enabled: true
      config: {}
  backends:
    - kind: custom-openai-legacy-compatible
      id: wire-backend
      enabled: true
      config:
        backend_prefix: wire-backend
        base_url: %q
  features:
    - id: tool-call-repair
      enabled: false
`, upstream.URL+"/v1")

	cfgPath := filepath.Join(t.TempDir(), "stock-wire-o1.yaml")
	if err := os.WriteFile(cfgPath, []byte(customYAML), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	host, err := runtimebundle.BuildHost(t.Context(), runtimebundle.BuildHostInput{
		ConfigPath:      cfgPath,
		Mandatory:       aipsdk.StandardDistributionRequirements(),
		LogWriter:       io.Discard,
		HandlerComposer: stdhttp.ComposeStandardHTTP,
		RegistrySetup: func(reg *pluginreg.Registry) error {
			return reg.WrapLifecycleBackend("custom-openai-legacy-compatible", func(orig pluginreg.ContextLifecycleBackendFactory) pluginreg.ContextLifecycleBackendFactory {
				return func(ctx context.Context, instanceID string, n yaml.Node, upstreamHTTP *http.Client, deps pluginreg.BackendFactoryDeps) (pluginreg.BackendBuildResult, error) {
					res, err := orig(ctx, instanceID, n, upstreamHTTP, deps)
					if err != nil {
						return pluginreg.BackendBuildResult{}, err
					}
					origOpen := res.Backend.Open
					if origOpen != nil {
						res.Backend.Open = func(ctx context.Context, call aipapi.Call, cand routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
							openCanonicalCalls.Add(1)
							callCopy := call
							capturedCanonicalCall.Store(&callCopy)
							return origOpen(ctx, call, cand)
						}
					}
					return res, nil
				}
			})
		},
	})
	if err != nil {
		t.Fatalf("BuildHost: %v", err)
	}
	hostServeCleanup(t, host)

	padding := strings.Repeat("x", 1500)
	modelsToTest := []string{"o1", "o3-mini"}

	for _, modelID := range modelsToTest {
		canonBefore := openCanonicalCalls.Load()

		bodyJSON := fmt.Sprintf(`{"model":%q,"stream":true,"parallel_tool_calls":true,"messages":[{"role":"user","content":"hello %s"}]}`, modelID, padding)

		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(bodyJSON))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-AIP-Route", "wire-backend:"+modelID)
		rec := httptest.NewRecorder()

		host.HTTPHandler().ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("%s request failed with HTTP %d: %s", modelID, rec.Code, rec.Body.String())
		}
		require.Equal(t, canonBefore+1, openCanonicalCalls.Load(), "canonical Open must be called for %s", modelID)

		captured := capturedCanonicalCall.Load()
		require.NotNil(t, captured, "canonical call must be captured for %s", modelID)
		require.Nil(t, captured.Options.ParallelToolCalls, "parallel_tool_calls must be stripped by ApplyNegotiatedDowngrades for %s", modelID)
	}
}

// TestStockHost_MissingToolsCap_RejectsBeforeOpen verifies that when a backend
// lacks CapabilityTools, canonical execution of a streaming request with tools
// rejects with a capability hard error.
func TestStockHost_MissingToolsCap_RejectsBeforeOpen(t *testing.T) {
	t.Parallel()

	var openCanonicalCalls atomic.Int32

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"object":"list","data":[{"id":"gpt-4o"}]}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/chat/completions") {
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(w, "data: {\"id\":\"chatcmpl-tool\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":null}]}\n\ndata: [DONE]\n\n")
			return
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()

	customYAML := fmt.Sprintf(`server:
  address: "127.0.0.1:0"

routing:
  max_attempts: 3
  default_route: "wire-backend:gpt-4o"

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
    - id: openai-legacy
      enabled: true
      config: {}
  backends:
    - kind: custom-openai-legacy-compatible
      id: wire-backend
      enabled: true
      config:
        backend_prefix: wire-backend
        base_url: %q
  features:
    - id: tool-call-repair
      enabled: false
`, upstream.URL+"/v1")

	cfgPath := filepath.Join(t.TempDir(), "stock-wire-notools.yaml")
	if err := os.WriteFile(cfgPath, []byte(customYAML), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	host, err := runtimebundle.BuildHost(t.Context(), runtimebundle.BuildHostInput{
		ConfigPath:      cfgPath,
		Mandatory:       aipsdk.StandardDistributionRequirements(),
		LogWriter:       io.Discard,
		HandlerComposer: stdhttp.ComposeStandardHTTP,
		RegistrySetup: func(reg *pluginreg.Registry) error {
			return reg.WrapLifecycleBackend("custom-openai-legacy-compatible", func(orig pluginreg.ContextLifecycleBackendFactory) pluginreg.ContextLifecycleBackendFactory {
				return func(ctx context.Context, instanceID string, n yaml.Node, upstreamHTTP *http.Client, deps pluginreg.BackendFactoryDeps) (pluginreg.BackendBuildResult, error) {
					res, err := orig(ctx, instanceID, n, upstreamHTTP, deps)
					if err != nil {
						return pluginreg.BackendBuildResult{}, err
					}
					// Narrow backend caps: supports streaming only, lacks tools
					streamingOnly := aipapi.NewBackendCaps(aipapi.CapabilityStreaming)
					res.Backend.Caps = streamingOnly
					res.Backend.ResolveCaps = func(ctx context.Context, call aipapi.Call, cand routing.AttemptCandidate) aipapi.BackendCaps {
						return streamingOnly
					}
					origOpen := res.Backend.Open
					if origOpen != nil {
						res.Backend.Open = func(ctx context.Context, call aipapi.Call, cand routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
							openCanonicalCalls.Add(1)
							return origOpen(ctx, call, cand)
						}
					}
					return res, nil
				}
			})
		},
	})
	if err != nil {
		t.Fatalf("BuildHost: %v", err)
	}
	hostServeCleanup(t, host)

	padding := strings.Repeat("x", 1500)
	bodyJSON := fmt.Sprintf(`{"model":"gpt-4o","stream":true,"tools":[{"type":"function","function":{"name":"test_fn","description":"test","parameters":{"type":"object"}}}],"messages":[{"role":"user","content":"hello %s"}]}`, padding)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(bodyJSON))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	host.HTTPHandler().ServeHTTP(rec, req)

	require.Equal(t, int32(0), openCanonicalCalls.Load(), "canonical Open must not proceed due to hard-cap reject")
	require.NotEqual(t, http.StatusOK, rec.Code, "request must fail with capability rejection")
}

// TestStockHost_DynamicUnprobedModel_OpensCanonically verifies that a model not
// present in the initial inventory snapshot at host build time executes
// canonically, delivering the actual provider response body.
func TestStockHost_DynamicUnprobedModel_OpensCanonically(t *testing.T) {
	t.Parallel()

	var openCanonicalCalls atomic.Int32

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"object":"list","data":[{"id":"gpt-4o"}]}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/chat/completions") {
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(w, "data: {\"id\":\"chatcmpl-dyn\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"reachability-dyn-ok\"},\"finish_reason\":null}]}\n\ndata: [DONE]\n\n")
			return
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()

	customYAML := fmt.Sprintf(`server:
  address: "127.0.0.1:0"

routing:
  max_attempts: 3
  default_route: "wire-backend:gpt-4o"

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
    - id: openai-legacy
      enabled: true
      config: {}
  backends:
    - kind: custom-openai-legacy-compatible
      id: wire-backend
      enabled: true
      config:
        backend_prefix: wire-backend
        base_url: %q
        models:
          source: inline
          items:
            - canonical_id: gpt-4o
              native_id: gpt-4o
  features:
    - id: tool-call-repair
      enabled: false
`, upstream.URL+"/v1")

	cfgPath := filepath.Join(t.TempDir(), "stock-wire-dyn.yaml")
	if err := os.WriteFile(cfgPath, []byte(customYAML), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	host, err := runtimebundle.BuildHost(t.Context(), runtimebundle.BuildHostInput{
		ConfigPath:      cfgPath,
		Mandatory:       aipsdk.StandardDistributionRequirements(),
		LogWriter:       io.Discard,
		HandlerComposer: stdhttp.ComposeStandardHTTP,
		RegistrySetup: func(reg *pluginreg.Registry) error {
			return reg.WrapLifecycleBackend("custom-openai-legacy-compatible", func(orig pluginreg.ContextLifecycleBackendFactory) pluginreg.ContextLifecycleBackendFactory {
				return func(ctx context.Context, instanceID string, n yaml.Node, upstreamHTTP *http.Client, deps pluginreg.BackendFactoryDeps) (pluginreg.BackendBuildResult, error) {
					res, err := orig(ctx, instanceID, n, upstreamHTTP, deps)
					if err != nil {
						return pluginreg.BackendBuildResult{}, err
					}
					origOpen := res.Backend.Open
					if origOpen != nil {
						res.Backend.Open = func(ctx context.Context, call aipapi.Call, cand routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
							openCanonicalCalls.Add(1)
							return origOpen(ctx, call, cand)
						}
					}
					return res, nil
				}
			})
		},
	})
	if err != nil {
		t.Fatalf("BuildHost: %v", err)
	}
	hostServeCleanup(t, host)

	padding := strings.Repeat("x", 1500)

	// Step 1: Request with probed inventory model ("gpt-4o") -> accepted and opened canonically
	{
		bodyJSON := fmt.Sprintf(`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hello %s"}]}`, padding)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(bodyJSON))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()

		host.HTTPHandler().ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, int32(1), openCanonicalCalls.Load())
	}

	// Step 2: Request with unprobed model NOT in initial inventory ("gpt-4o-new") -> opens canonically
	{
		bodyJSON := fmt.Sprintf(`{"model":"gpt-4o-new","stream":true,"messages":[{"role":"user","content":"hello %s"}]}`, padding)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(bodyJSON))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-AIP-Route", "wire-backend:gpt-4o-new")
		rec := httptest.NewRecorder()

		host.HTTPHandler().ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		require.Contains(t, rec.Body.String(), "reachability-dyn-ok")
		require.Equal(t, int32(2), openCanonicalCalls.Load(), "unprobed model must also route canonically")
	}
}

// TestStockHost_RuntimeCapabilityChanges_NoStaleToolsCapability verifies:
//  1. gpt4ostockwire: a standard gpt-4o streaming request opens canonically.
//  2. toolsstreamingonly: a backend configured with streaming and tools capabilities only opens canonically for requests with tools.
//  3. Runtime capability change after host build (no stale bit): dynamic change in capability resolution
//     between host build and request dynamically declines or accepts without stale build-time bits.
func TestStockHost_RuntimeCapabilityChanges_NoStaleToolsCapability(t *testing.T) {
	t.Parallel()

	var (
		openCanonicalCalls atomic.Int32
		currentCaps        atomic.Pointer[aipapi.BackendCaps]
	)

	// Initial runtime capabilities: streaming and tools only
	initialCaps := aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityTools)
	currentCaps.Store(&initialCaps)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"object":"list","data":[{"id":"gpt-4o"}]}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/chat/completions") {
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(w, "data: {\"id\":\"chatcmpl-dyn-cap\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"dyn-cap-ok\"},\"finish_reason\":null}]}\n\ndata: [DONE]\n\n")
			return
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()

	customYAML := fmt.Sprintf(`server:
  address: "127.0.0.1:0"

routing:
  max_attempts: 3
  default_route: "wire-backend:gpt-4o"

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
    - id: openai-legacy
      enabled: true
      config: {}
  backends:
    - kind: custom-openai-legacy-compatible
      id: wire-backend
      enabled: true
      config:
        backend_prefix: wire-backend
        base_url: %q
  features:
    - id: tool-call-repair
      enabled: false
`, upstream.URL+"/v1")

	cfgPath := filepath.Join(t.TempDir(), "stock-wire-runcaps.yaml")
	if err := os.WriteFile(cfgPath, []byte(customYAML), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	host, err := runtimebundle.BuildHost(t.Context(), runtimebundle.BuildHostInput{
		ConfigPath:      cfgPath,
		Mandatory:       aipsdk.StandardDistributionRequirements(),
		LogWriter:       io.Discard,
		HandlerComposer: stdhttp.ComposeStandardHTTP,
		RegistrySetup: func(reg *pluginreg.Registry) error {
			return reg.WrapLifecycleBackend("custom-openai-legacy-compatible", func(orig pluginreg.ContextLifecycleBackendFactory) pluginreg.ContextLifecycleBackendFactory {
				return func(ctx context.Context, instanceID string, n yaml.Node, upstreamHTTP *http.Client, deps pluginreg.BackendFactoryDeps) (pluginreg.BackendBuildResult, error) {
					res, err := orig(ctx, instanceID, n, upstreamHTTP, deps)
					if err != nil {
						return pluginreg.BackendBuildResult{}, err
					}
					// Dynamic caps resolver reflecting currentCaps
					res.Backend.Caps = initialCaps
					res.Backend.ResolveCaps = func(ctx context.Context, call aipapi.Call, cand routing.AttemptCandidate) aipapi.BackendCaps {
						if p := currentCaps.Load(); p != nil {
							return *p
						}
						return aipapi.NewBackendCaps(aipapi.CapabilityStreaming)
					}
					origOpen := res.Backend.Open
					if origOpen != nil {
						res.Backend.Open = func(ctx context.Context, call aipapi.Call, cand routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
							openCanonicalCalls.Add(1)
							return origOpen(ctx, call, cand)
						}
					}
					return res, nil
				}
			})
		},
	})
	if err != nil {
		t.Fatalf("BuildHost: %v", err)
	}
	hostServeCleanup(t, host)

	padding := strings.Repeat("x", 1500)

	// Step 1 (gpt4ostockwire): plain streaming request for gpt-4o opens canonically
	{
		bodyJSON := fmt.Sprintf(`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hello %s"}]}`, padding)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(bodyJSON))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()

		host.HTTPHandler().ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, int32(1), openCanonicalCalls.Load())
	}

	// Step 2 (toolsstreamingonly): backend has streaming and tools only; streaming request with tools opens canonically
	{
		bodyJSON := fmt.Sprintf(`{"model":"gpt-4o","stream":true,"tools":[{"type":"function","function":{"name":"test_fn","description":"test","parameters":{"type":"object"}}}],"messages":[{"role":"user","content":"hello %s"}]}`, padding)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(bodyJSON))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()

		host.HTTPHandler().ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, int32(2), openCanonicalCalls.Load())
	}

	// Step 3 (runtime capability change after host build, no stale bit):
	// Backend dynamically drops CapabilityTools at runtime. The same request with tools must now be rejected by the canonical capability check.
	{
		streamingOnly := aipapi.NewBackendCaps(aipapi.CapabilityStreaming)
		currentCaps.Store(&streamingOnly)

		bodyJSON := fmt.Sprintf(`{"model":"gpt-4o","stream":true,"tools":[{"type":"function","function":{"name":"test_fn","description":"test","parameters":{"type":"object"}}}],"messages":[{"role":"user","content":"hello %s"}]}`, padding)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(bodyJSON))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()

		host.HTTPHandler().ServeHTTP(rec, req)

		// Request proceeds to canonical path where capability check rejects
		require.NotEqual(t, http.StatusOK, rec.Code, "canonical path rejects missing CapabilityTools")
	}
}

// TestStockHost_Historical_PersistedNeverBackendAndSteering proves that on a
// resumed session with an actual persisted NeverBackend tag and steering overlay:
//  1. The request executes canonically under a held decode permit.
//  2. Canonical snapshotAndProject reads a fresh snapshot from the conversation store once.
//  3. The tagged message is removed from the projected call forwarded to backend Open.
//  4. The steering overlay is applied to the projected call forwarded to backend Open.
//  5. Canonical Open is called exactly once with the modified call.
//  6. The client receives a 200 OK streamed response.
func TestStockHost_Historical_PersistedNeverBackendAndSteering(t *testing.T) {
	t.Parallel()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"object":"list","data":[{"id":"gpt-4o"}]}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/chat/completions") {
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(w, "data: {\"id\":\"chatcmpl-hist\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hist-fallback-ok\"},\"finish_reason\":null}]}\n\ndata: [DONE]\n\n")
			return
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()

	customYAML := fmt.Sprintf(`server:
  address: "127.0.0.1:0"

routing:
  max_attempts: 3
  default_route: "wire-backend:gpt-4o"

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
    - id: openai-legacy
      enabled: true
      config: {}
  backends:
    - kind: custom-openai-legacy-compatible
      id: wire-backend
      enabled: true
      config:
        backend_prefix: wire-backend
        base_url: %q
  features:
    - id: tool-call-repair
      enabled: false
`, upstream.URL+"/v1")

	cfgPath := filepath.Join(t.TempDir(), "stock-hist-e2e.yaml")
	if err := os.WriteFile(cfgPath, []byte(customYAML), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	var openCanonicalCalls atomic.Int32
	var capturedCall atomic.Pointer[aipapi.Call]

	host, err := runtimebundle.BuildHost(t.Context(), runtimebundle.BuildHostInput{
		ConfigPath:      cfgPath,
		Mandatory:       aipsdk.StandardDistributionRequirements(),
		LogWriter:       io.Discard,
		HandlerComposer: stdhttp.ComposeStandardHTTP,
		RegistrySetup: func(reg *pluginreg.Registry) error {
			return reg.WrapLifecycleBackend("custom-openai-legacy-compatible", func(orig pluginreg.ContextLifecycleBackendFactory) pluginreg.ContextLifecycleBackendFactory {
				return func(ctx context.Context, instanceID string, n yaml.Node, upstreamHTTP *http.Client, deps pluginreg.BackendFactoryDeps) (pluginreg.BackendBuildResult, error) {
					res, err := orig(ctx, instanceID, n, upstreamHTTP, deps)
					if err != nil {
						return pluginreg.BackendBuildResult{}, err
					}
					origOpen := res.Backend.Open
					if origOpen != nil {
						res.Backend.Open = func(ctx context.Context, call aipapi.Call, cand routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
							openCanonicalCalls.Add(1)
							clone := call
							capturedCall.Store(&clone)
							return origOpen(ctx, call, cand)
						}
					}
					return res, nil
				}
			})
		},
	})
	require.NoError(t, err)
	hostServeCleanup(t, host)

	// Obtain authoritative conversation store via active executor tagger port
	ex := hostActiveExecutor(t, host)
	convStore, ok := conversationview.AsStore(ex.ConversationViewTagger)
	require.True(t, ok, "expected ConversationViewTagger to provide conversationview.Store")
	require.NotNil(t, convStore)

	// Step 1: Initialize the session with a fresh request.
	initPadding := strings.Repeat("x", 1500)
	initBody := fmt.Sprintf(`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"init %s"}]}`, initPadding)
	initReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(initBody))
	initReq.Header.Set("Content-Type", "application/json")
	initRec := httptest.NewRecorder()
	host.HTTPHandler().ServeHTTP(initRec, initReq)
	require.Equal(t, http.StatusOK, initRec.Code)
	require.Equal(t, int32(1), openCanonicalCalls.Load(), "the fresh turn must open canonically")

	resumeTok := initRec.Header().Get("X-AIP-Resume-Token")
	sessionID := initRec.Header().Get("X-AIP-Session-ID")
	aLegID := initRec.Header().Get("X-AIP-A-Leg-ID")
	require.NotEmpty(t, resumeTok, "expected non-empty resume token")
	require.NotEmpty(t, aLegID, "expected non-empty a-leg id")

	// Step 2: Persist NeverBackend tag for a specific user message using authoritative aLegID
	msgToDrop := aipapi.Message{
		Role:  aipapi.RoleUser,
		Parts: []aipapi.Part{aipapi.TextPart("never-backend-tagged-part")},
	}
	tagID, err := conversationview.MessageIdentityOf(msgToDrop)
	require.NoError(t, err)

	_, err = convStore.TagNeverBackend(context.Background(), aLegID, []conversationview.TagRequest{
		{Identity: tagID, Reason: "test-historical-tag"},
	})
	require.NoError(t, err)

	// Step 3: Persist Steering overlay
	steeringText := "historical-steering-overlay-content"
	_, err = convStore.PutSteering(context.Background(), aLegID, conversationview.PutSteeringRequest{
		OverlayID: "hist-steering-1",
		Message: conversationview.StoredMessageV1{
			Role: aipapi.RoleSystem,
			Text: steeringText,
		},
		Placement: conversationview.StoredPlacement{
			Kind: conversationview.PlacementStablePrefix,
		},
		AnchorMissingPolicy: conversationview.AnchorStablePrefixFallback,
		Reason:              "test-historical-steering",
	})
	require.NoError(t, err)

	// Step 4: Send large payload request with resume token and session ID
	// Request contains both the tagged message to be dropped and a large user message (> 1024 bytes threshold)
	padding := strings.Repeat("z", 1500)
	bodyJSON := fmt.Sprintf(`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"never-backend-tagged-part"},{"role":"user","content":"main-content %s"}]}`, padding)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(bodyJSON))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-AIP-Resume-Token", resumeTok)
	req.Header.Set("X-AIP-Session-ID", sessionID)
	rec := httptest.NewRecorder()

	canonBefore := openCanonicalCalls.Load()

	host.HTTPHandler().ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, aLegID, rec.Header().Get("X-Aip-A-Leg-ID"), "resumed turn must retain the same A-leg identity")
	// Canonical Open must increment by exactly 1 (0 -> 1)
	require.Equal(t, canonBefore+1, openCanonicalCalls.Load(), "canonical open must increment by 1")

	// Step 5: Verify captured canonical call to backend:
	// - Tagged message MUST be removed by canonical projection
	// - Steering overlay MUST be applied as leading system message
	captured := capturedCall.Load()
	require.NotNil(t, captured)

	for _, item := range aipapi.NormalizedItems(*captured) {
		for _, part := range item.Content {
			if strings.Contains(part.Text, "never-backend-tagged-part") {
				t.Fatalf("projected backend call still contains never-backend tagged turn: %q", part.Text)
			}
		}
	}

	hasSteering := false
	for _, msgList := range [][]aipapi.Message{captured.Instructions} {
		for _, msg := range msgList {
			for _, part := range msg.Parts {
				if strings.Contains(part.Text, steeringText) {
					hasSteering = true
					break
				}
			}
		}
	}
	if !hasSteering {
		for _, item := range aipapi.NormalizedItems(*captured) {
			for _, part := range item.Content {
				if strings.Contains(part.Text, steeringText) {
					hasSteering = true
				}
			}
		}
	}
	require.True(t, hasSteering, "projected backend call must contain applied steering overlay in instructions or messages")
}

type testProducerLTHandler struct {
	id          string
	ord         int
	matchTag    string
	replyText   string
	matchCalls  atomic.Int64
	handleCalls atomic.Int64
}

func (h *testProducerLTHandler) ID() string                        { return h.id }
func (h *testProducerLTHandler) Order() int                        { return h.ord }
func (h *testProducerLTHandler) FailureMode() sdkhooks.FailureMode { return sdkhooks.FailClosed }

func (h *testProducerLTHandler) Match(_ context.Context, call aipapi.Call, meta localturn.Meta) (localturn.MatchResult, error) {
	h.matchCalls.Add(1)
	index := 0
	for _, item := range aipapi.NormalizedItems(call) {
		if item.Kind != aipapi.ItemKindMessage {
			continue
		}
		for _, p := range item.Content {
			if strings.Contains(p.Text, h.matchTag) {
				return localturn.MatchResult{Claimed: true, Indexes: []int{index}, Reason: "test-producer-tag"}, nil
			}
		}
		index++
	}
	return localturn.MatchResult{Claimed: false}, nil
}

func (h *testProducerLTHandler) Handle(_ context.Context, _ localturn.HandleInput) (localturn.Reply, error) {
	h.handleCalls.Add(1)
	return localturn.Reply{Text: h.replyText}, nil
}

// TestStockHost_Historical_ProducerTransition_ReloadAndResume proves that:
//  1. In Generation 1, an active feature producer (PlaneLocalTurnHandlers) drives local turn tagging.
//  2. A reload to Generation 2 disables the producer feature.
//  3. A resumed request retains the same A-leg identity, executes canonically, removes the
//     previously tagged message, and applies the steering overlay.
//  4. A subsequent fresh request on Generation 2 also executes canonically.
func TestStockHost_Historical_ProducerTransition_ReloadAndResume(t *testing.T) {
	t.Parallel()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"object":"list","data":[{"id":"gpt-4o"}]}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/chat/completions") {
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(w, "data: {\"id\":\"chatcmpl-prod\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"upstream-ok\"},\"finish_reason\":null}]}\n\ndata: [DONE]\n\n")
			return
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()

	customYAML := fmt.Sprintf(`server:
  address: "127.0.0.1:0"

routing:
  max_attempts: 3
  default_route: "wire-backend:gpt-4o"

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
    - id: openai-legacy
      enabled: true
      config: {}
  backends:
    - kind: custom-openai-legacy-compatible
      id: wire-backend
      enabled: true
      config:
        backend_prefix: wire-backend
        base_url: %q
  features:
    - id: tool-call-repair
      enabled: false
    - id: test-local-turn-producer
      enabled: true
      config: {}
`, upstream.URL+"/v1")

	cfgPath := filepath.Join(t.TempDir(), "stock-producer-trans-e2e.yaml")
	if err := os.WriteFile(cfgPath, []byte(customYAML), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	var openCanonicalCalls atomic.Int32
	var capturedCall atomic.Pointer[aipapi.Call]

	ltHandler := &testProducerLTHandler{
		id:        "producer-lt-1",
		ord:       10,
		matchTag:  "producer-tagged-part",
		replyText: "producer-turn-reply",
	}

	host, err := runtimebundle.BuildHost(t.Context(), runtimebundle.BuildHostInput{
		ConfigPath:      cfgPath,
		Mandatory:       aipsdk.StandardDistributionRequirements(),
		LogWriter:       io.Discard,
		HandlerComposer: stdhttp.ComposeStandardHTTP,
		RegistrySetup: func(reg *pluginreg.Registry) error {
			if err := reg.RegisterFeature("test-local-turn-producer", func(n yaml.Node) (aipfeature.FeatureBundle, error) {
				return testkit.FeatureBundle(t, "test-local-turn-producer", func(cs *aipfeature.ContributionSet) error {
					return aipfeature.Contribute(cs, aipfeature.PlaneLocalTurnHandlers, "test-local-turn-producer", []localturn.Handler{ltHandler})
				}, nil), nil
			}); err != nil {
				return err
			}

			return reg.WrapLifecycleBackend("custom-openai-legacy-compatible", func(orig pluginreg.ContextLifecycleBackendFactory) pluginreg.ContextLifecycleBackendFactory {
				return func(ctx context.Context, instanceID string, n yaml.Node, upstreamHTTP *http.Client, deps pluginreg.BackendFactoryDeps) (pluginreg.BackendBuildResult, error) {
					res, err := orig(ctx, instanceID, n, upstreamHTTP, deps)
					if err != nil {
						return pluginreg.BackendBuildResult{}, err
					}
					origOpen := res.Backend.Open
					if origOpen != nil {
						res.Backend.Open = func(ctx context.Context, call aipapi.Call, cand routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
							openCanonicalCalls.Add(1)
							clone := call
							capturedCall.Store(&clone)
							return origOpen(ctx, call, cand)
						}
					}
					return res, nil
				}
			})
		},
	})
	require.NoError(t, err)
	hostServeCleanup(t, host)

	// Verify Generation 1: PlaneLocalTurnHandlers and ConversationViewTagger are occupied in authority gate
	ex1 := hostActiveExecutor(t, host)
	require.NotEmpty(t, ex1.RuntimeSnapshot.LocalTurnHandlers())

	// Step 1 (Generation 1): Send request claimed and tagged by local turn handler
	gen1Body := `{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"producer-tagged-part"}]}`
	req1 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(gen1Body))
	req1.Header.Set("Content-Type", "application/json")
	rec1 := httptest.NewRecorder()
	host.HTTPHandler().ServeHTTP(rec1, req1)
	require.Equal(t, http.StatusOK, rec1.Code)
	require.Contains(t, rec1.Body.String(), "producer-turn-reply")
	require.Equal(t, int64(1), ltHandler.handleCalls.Load(), "producer local turn handler must be invoked")
	require.Equal(t, int32(0), openCanonicalCalls.Load(), "local turn handler short-circuits backend open")

	resumeTok := rec1.Header().Get("X-AIP-Resume-Token")
	sessionID := rec1.Header().Get("X-AIP-Session-ID")
	aLegID := rec1.Header().Get("X-Aip-A-Leg-ID")
	require.NotEmpty(t, resumeTok, "expected non-empty resume token")
	require.NotEmpty(t, sessionID, "expected non-empty session ID")
	require.NotEmpty(t, aLegID, "expected non-empty A-leg ID")

	// Also attach a steering overlay to this session to verify overlay preservation
	convStore, ok := conversationview.AsStore(ex1.ConversationViewTagger)
	require.True(t, ok)
	steeringText := "producer-transition-steering-overlay"
	_, err = convStore.PutSteering(context.Background(), aLegID, conversationview.PutSteeringRequest{
		OverlayID: "prod-steering-1",
		Message: conversationview.StoredMessageV1{
			Role: aipapi.RoleSystem,
			Text: steeringText,
		},
		Placement: conversationview.StoredPlacement{
			Kind: conversationview.PlacementStablePrefix,
		},
		AnchorMissingPolicy: conversationview.AnchorStablePrefixFallback,
		Reason:              "test-producer-steering",
	})
	require.NoError(t, err)

	// Step 2: Reload to Generation 2 disabling the producer feature
	tmpPath := filepath.Join(t.TempDir(), "gen2.yaml")
	gen2YAML := strings.Replace(customYAML, "id: test-local-turn-producer\n      enabled: true", "id: test-local-turn-producer\n      enabled: false", 1)
	require.NoError(t, os.WriteFile(tmpPath, []byte(gen2YAML), 0o600))
	require.NoError(t, replaceTestFile(tmpPath, cfgPath))

	res := host.Reload(t.Context(), sdkreload.Trigger{
		Kind:       sdkreload.TriggerAPI,
		AcceptedAt: time.Now().UTC(),
		SafeActor:  "test-producer-transition",
	})
	require.Equal(t, sdkreload.ResultPublished, res.Category, "reload must publish Generation 2: %s", res.ReasonCategory)

	// Verify Generation 2: PlaneLocalTurnHandlers and ConversationViewTagger are now unoccupied
	ex2 := hostActiveExecutor(t, host)
	require.Empty(t, ex2.RuntimeSnapshot.LocalTurnHandlers())

	// Step 3 (Generation 2): Resumed request.
	// It must retain the same A-leg identity, execute canonically with exactly one
	// backend open, remove the message tagged by the producer in Gen 1, and apply
	// the steering overlay.
	padding := strings.Repeat("z", 1500)
	resumedBody := fmt.Sprintf(`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"producer-tagged-part"},{"role":"user","content":"resumed-payload %s"}]}`, padding)
	req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(resumedBody))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("X-AIP-Resume-Token", resumeTok)
	req2.Header.Set("X-AIP-Session-ID", sessionID)
	rec2 := httptest.NewRecorder()

	host.HTTPHandler().ServeHTTP(rec2, req2)
	require.Equal(t, http.StatusOK, rec2.Code)
	require.Equal(t, aLegID, rec2.Header().Get("X-Aip-A-Leg-ID"), "resumed turn must retain the same A-leg identity")
	require.Equal(t, int32(1), openCanonicalCalls.Load(), "canonical open must be called exactly once (Open1)")

	captured := capturedCall.Load()
	require.NotNil(t, captured)
	hasSteering := false
	for _, item := range aipapi.NormalizedItems(*captured) {
		for _, part := range item.Content {
			if strings.Contains(part.Text, "producer-tagged-part") {
				t.Fatalf("canonical call still contains producer-tagged turn: %q", part.Text)
			}
			if strings.Contains(part.Text, steeringText) {
				hasSteering = true
			}
		}
	}
	require.True(t, hasSteering, "canonical call must contain applied steering overlay")

	// Step 4 (Generation 2): Fresh supported request on the same host.
	// Because the producer is now disabled, this turn executes canonically too.
	freshBody := fmt.Sprintf(`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"fresh-gen2-payload %s"}]}`, padding)
	req3 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(freshBody))
	req3.Header.Set("Content-Type", "application/json")
	rec3 := httptest.NewRecorder()

	host.HTTPHandler().ServeHTTP(rec3, req3)
	require.Equal(t, http.StatusOK, rec3.Code)
	require.Equal(t, int32(2), openCanonicalCalls.Load(), "the fresh turn must also open canonically")
}

// TestStockHost_OpenResponses_CanonicalCreates checks the stock frontend and compatible backend end to end.
func TestStockHost_OpenResponses_CanonicalCreates(t *testing.T) {
	t.Parallel()

	var openCanonicalCalls atomic.Int32
	var lastUpstreamBody atomic.Pointer[string]

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			b, _ := io.ReadAll(r.Body)
			s := string(b)
			lastUpstreamBody.Store(&s)
		}
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"object":"list","data":[{"id":"gpt-4o"},{"id":"o1"}]}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/responses") {
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			_, _ = fmt.Fprint(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_prod\",\"model\":\"gpt-4o\",\"status\":\"in_progress\"}}\n\nevent: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hello-from-upstream\"}\n\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_prod\",\"model\":\"gpt-4o\",\"status\":\"completed\"}}\n\ndata: [DONE]\n\n")
			return
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()

	customYAML := fmt.Sprintf(`server:
  address: "127.0.0.1:0"

routing:
  max_attempts: 3
  default_route: "responses-backend:gpt-4o"

model_aliases:
  - pattern: "^alias-openresponses$"
    replacement: "responses-backend:gpt-4o"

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
    - id: openresponses
      enabled: true
      config: {}
  backends:
    - kind: custom-openai-responses-compatible
      id: responses-backend
      enabled: true
      config:
        backend_prefix: responses-backend
        base_url: %q
  features:
    - id: tool-call-repair
      enabled: false
`, upstream.URL+"/v1")

	cfgPath := filepath.Join(t.TempDir(), "stock-openresponses.yaml")
	if err := os.WriteFile(cfgPath, []byte(customYAML), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	host, err := runtimebundle.BuildHost(t.Context(), runtimebundle.BuildHostInput{
		ConfigPath:      cfgPath,
		Mandatory:       aipsdk.StandardDistributionRequirements(),
		LogWriter:       io.Discard,
		HandlerComposer: stdhttp.ComposeStandardHTTP,
		RegistrySetup: func(reg *pluginreg.Registry) error {
			return reg.WrapLifecycleBackend("custom-openai-responses-compatible", func(orig pluginreg.ContextLifecycleBackendFactory) pluginreg.ContextLifecycleBackendFactory {
				return func(ctx context.Context, instanceID string, n yaml.Node, upstreamHTTP *http.Client, deps pluginreg.BackendFactoryDeps) (pluginreg.BackendBuildResult, error) {
					res, err := orig(ctx, instanceID, n, upstreamHTTP, deps)
					if err != nil {
						return pluginreg.BackendBuildResult{}, err
					}
					origOpen := res.Backend.Open
					if origOpen != nil {
						res.Backend.Open = func(ctx context.Context, call aipapi.Call, cand routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
							openCanonicalCalls.Add(1)
							return origOpen(ctx, call, cand)
						}
					}
					return res, nil
				}
			})
		},
	})
	if err != nil {
		t.Fatalf("BuildHost: %v", err)
	}
	hostServeCleanup(t, host)

	send := func(t *testing.T, body, route string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/openresponses/v1/responses", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if route != "" {
			req.Header.Set("X-AIP-Route", route)
		}
		rec := httptest.NewRecorder()
		host.HTTPHandler().ServeHTTP(rec, req)
		return rec
	}
	assertStream := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, "text/event-stream", rec.Header().Get("Content-Type"))
		require.Contains(t, rec.Body.String(), "response.created")
		require.Contains(t, rec.Body.String(), "hello-from-upstream")
		require.Contains(t, rec.Body.String(), "response.completed")
		require.Contains(t, rec.Body.String(), "data: [DONE]")
		require.NotContains(t, rec.Body.String(), `{"status":"ok"}`)
	}

	padding := strings.Repeat("x", 1500)
	prompt := "hello " + padding
	t.Run("no-store stream", func(t *testing.T) {
		before := openCanonicalCalls.Load()
		rec := send(t, fmt.Sprintf(`{"model":"gpt-4o","stream":true,"store":false,"input":%q}`, prompt), "responses-backend:gpt-4o")
		assertStream(t, rec)
		require.Equal(t, before+1, openCanonicalCalls.Load())
		require.NotNil(t, lastUpstreamBody.Load())
		require.Contains(t, *lastUpstreamBody.Load(), prompt)
	})

	t.Run("sampling options and tools", func(t *testing.T) {
		before := openCanonicalCalls.Load()
		body := `{"model":"gpt-4o","stream":true,"store":false,
			"temperature":0.2,"top_p":0.8,"max_output_tokens":256,"input":%q,
			"tools":[{"type":"function","name":"lookup","parameters":{"type":"object","properties":{}}}]}`
		assertStream(t, send(t, fmt.Sprintf(body, prompt), "responses-backend:gpt-4o"))
		require.Equal(t, before+1, openCanonicalCalls.Load())
		require.NotNil(t, lastUpstreamBody.Load())
		upstreamBody := *lastUpstreamBody.Load()
		require.Contains(t, upstreamBody, `"temperature":0.2`)
		require.Contains(t, upstreamBody, `"top_p":0.8`)
		require.Contains(t, upstreamBody, `"max_output_tokens":256`)
		require.Contains(t, upstreamBody, `"name":"lookup"`)
		require.Contains(t, upstreamBody, `"parameters":{"properties":{},"type":"object"}`)
	})

	t.Run("model alias", func(t *testing.T) {
		before := openCanonicalCalls.Load()
		const alias = "alias-openresponses"
		rec := send(t, fmt.Sprintf(`{"model":%q,"stream":true,"store":false,"input":%q}`, alias, prompt), "")
		assertStream(t, rec)
		require.Equal(t, before+1, openCanonicalCalls.Load())
		require.NotNil(t, lastUpstreamBody.Load(), "upstream must receive request body")
		require.Contains(t, *lastUpstreamBody.Load(), `"model":"gpt-4o"`, "upstream must receive the native model")
		require.NotContains(t, *lastUpstreamBody.Load(), alias)
		require.Contains(t, rec.Body.String(), `"model":"`+alias+`"`, "downstream must echo the client model")
		require.NotContains(t, rec.Body.String(), `"model":"gpt-4o"`)
	})

	for _, tc := range []struct {
		name string
		body string
	}{
		{"content part annotations", `{"model":"gpt-4o","stream":true,"store":false,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello %s","annotations":[{"type":"file_citation"}]}]}]}`},
		{"content part assistant_ref", `{"model":"gpt-4o","stream":true,"store":false,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello %s","assistant_ref":"msg_123"}]}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := openCanonicalCalls.Load()
			assertStream(t, send(t, fmt.Sprintf(tc.body, padding), "responses-backend:gpt-4o"))
			require.Equal(t, before+1, openCanonicalCalls.Load())
			require.NotNil(t, lastUpstreamBody.Load())
			require.Contains(t, *lastUpstreamBody.Load(), prompt)
		})
	}
}

// TestStockHost_OpenAIResponses_StoredCreateUsesCanonicalPath checks stored creation and replay by the local principal.
func TestStockHost_OpenAIResponses_StoredCreateUsesCanonicalPath(t *testing.T) {
	t.Parallel()

	var openCanonicalCalls atomic.Int32
	var lastUpstreamBody atomic.Pointer[string]

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			b, _ := io.ReadAll(r.Body)
			s := string(b)
			lastUpstreamBody.Store(&s)
		}
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"object":"list","data":[{"id":"gpt-4o"}]}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/responses") {
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_prod\",\"model\":\"gpt-4o\",\"status\":\"in_progress\"}}\n\nevent: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hello-openai-responses-upstream\"}\n\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_prod\",\"model\":\"gpt-4o\",\"status\":\"completed\"}}\n\ndata: [DONE]\n\n")
			return
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()

	customYAML := fmt.Sprintf(`server:
  address: "127.0.0.1:0"

routing:
  max_attempts: 3
  default_route: "responses-backend:gpt-4o"

model_aliases:
  - pattern: "^alias-responses$"
    replacement: "responses-backend:gpt-4o"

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
    - id: openai-responses
      enabled: true
      config: {}
  backends:
    - kind: custom-openai-responses-compatible
      id: responses-backend
      enabled: true
      config:
        backend_prefix: responses-backend
        base_url: %q
  features:
    - id: tool-call-repair
      enabled: false
`, upstream.URL+"/v1")

	cfgPath := filepath.Join(t.TempDir(), "stock-openairesponses.yaml")
	if err := os.WriteFile(cfgPath, []byte(customYAML), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	host, err := runtimebundle.BuildHost(t.Context(), runtimebundle.BuildHostInput{
		ConfigPath:      cfgPath,
		Mandatory:       aipsdk.StandardDistributionRequirements(),
		LogWriter:       io.Discard,
		HandlerComposer: stdhttp.ComposeStandardHTTP,
		RegistrySetup: func(reg *pluginreg.Registry) error {
			return reg.WrapLifecycleBackend("custom-openai-responses-compatible", func(orig pluginreg.ContextLifecycleBackendFactory) pluginreg.ContextLifecycleBackendFactory {
				return func(ctx context.Context, instanceID string, n yaml.Node, upstreamHTTP *http.Client, deps pluginreg.BackendFactoryDeps) (pluginreg.BackendBuildResult, error) {
					res, err := orig(ctx, instanceID, n, upstreamHTTP, deps)
					if err != nil {
						return pluginreg.BackendBuildResult{}, err
					}
					origOpen := res.Backend.Open
					if origOpen != nil {
						res.Backend.Open = func(ctx context.Context, call aipapi.Call, cand routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
							openCanonicalCalls.Add(1)
							return origOpen(ctx, call, cand)
						}
					}
					return res, nil
				}
			})
		},
	})
	if err != nil {
		t.Fatalf("BuildHost: %v", err)
	}
	hostServeCleanup(t, host)

	send := func(t *testing.T, body, route string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if route != "" {
			req.Header.Set("X-AIP-Route", route)
		}
		rec := httptest.NewRecorder()
		host.HTTPHandler().ServeHTTP(rec, req)
		return rec
	}
	assertStream := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, "text/event-stream; charset=utf-8", rec.Header().Get("Content-Type"))
		require.Contains(t, rec.Body.String(), "response.created")
		require.Contains(t, rec.Body.String(), "hello-openai-responses-upstream")
		require.Contains(t, rec.Body.String(), "response.completed")
		require.Contains(t, rec.Body.String(), "data: [DONE]")
		require.NotContains(t, rec.Body.String(), `{"status":"ok"}`)
	}

	padding := strings.Repeat("x", 1500)
	prompt := "hello " + padding
	t.Run("stored stream and replay", func(t *testing.T) {
		before := openCanonicalCalls.Load()
		rec := send(t, fmt.Sprintf(`{"model":"gpt-4o","stream":true,"input":%q}`, prompt), "responses-backend:gpt-4o")
		assertStream(t, rec)
		require.Equal(t, before+1, openCanonicalCalls.Load())
		require.NotNil(t, lastUpstreamBody.Load())
		require.Contains(t, *lastUpstreamBody.Load(), prompt)
		require.Contains(t, rec.Body.String(), `"store":true`)
		var completed struct {
			Response struct {
				ID string `json:"id"`
			} `json:"response"`
		}
		for _, frame := range testkit.ParseRecorderSSE(rec) {
			if frame.Event == "response.completed" {
				require.NoError(t, json.Unmarshal([]byte(frame.Data), &completed))
				break
			}
		}
		require.NotEmpty(t, completed.Response.ID)

		const followup = "replay this stored response"
		body := fmt.Sprintf(`{"model":"gpt-4o","stream":true,"previous_response_id":%q,"input":%q}`, completed.Response.ID, followup)
		assertStream(t, send(t, body, "responses-backend:gpt-4o"))
		require.Equal(t, before+2, openCanonicalCalls.Load())
		var replay struct {
			Input []struct {
				Role string `json:"role"`
			} `json:"input"`
		}
		require.NoError(t, json.Unmarshal([]byte(*lastUpstreamBody.Load()), &replay))
		require.Len(t, replay.Input, 3)
		require.Equal(t, "user", replay.Input[0].Role)
		require.Equal(t, "assistant", replay.Input[1].Role)
		require.Equal(t, "user", replay.Input[2].Role)
		require.Contains(t, *lastUpstreamBody.Load(), prompt)
		require.Contains(t, *lastUpstreamBody.Load(), "hello-openai-responses-upstream")
		require.Contains(t, *lastUpstreamBody.Load(), followup)
	})

	t.Run("sampling options and tools", func(t *testing.T) {
		before := openCanonicalCalls.Load()
		body := `{"model":"gpt-4o","stream":true,
			"temperature":0.2,"top_p":0.8,"max_output_tokens":256,"input":%q,
			"tools":[{"type":"function","name":"lookup","parameters":{"type":"object","properties":{}}}]}`
		assertStream(t, send(t, fmt.Sprintf(body, prompt), "responses-backend:gpt-4o"))
		require.Equal(t, before+1, openCanonicalCalls.Load())
		require.NotNil(t, lastUpstreamBody.Load())
		upstreamBody := *lastUpstreamBody.Load()
		require.Contains(t, upstreamBody, `"temperature":0.2`)
		require.Contains(t, upstreamBody, `"top_p":0.8`)
		require.Contains(t, upstreamBody, `"max_output_tokens":256`)
		require.Contains(t, upstreamBody, `"name":"lookup"`)
		require.Contains(t, upstreamBody, `"parameters":{"properties":{},"type":"object"}`)
	})

	t.Run("model alias", func(t *testing.T) {
		before := openCanonicalCalls.Load()
		const alias = "alias-responses"
		rec := send(t, fmt.Sprintf(`{"model":%q,"stream":true,"input":%q}`, alias, prompt), "")
		assertStream(t, rec)
		require.Equal(t, before+1, openCanonicalCalls.Load())
		require.NotNil(t, lastUpstreamBody.Load(), "upstream must receive request body")
		require.Contains(t, *lastUpstreamBody.Load(), `"model":"gpt-4o"`, "upstream must receive the native model")
		require.NotContains(t, *lastUpstreamBody.Load(), alias)
		require.Contains(t, rec.Body.String(), `"model":"`+alias+`"`, "downstream must echo the client model")
		require.NotContains(t, rec.Body.String(), `"model":"gpt-4o"`)
	})
}

// listStoredSessionIDs returns the set of session IDs in the ACTUAL process store
// (read-only; no executor mutation).
func listStoredSessionIDs(t *testing.T, store ssessionapp.Store) map[string]bool {
	t.Helper()
	require.NotNil(t, store)
	rows, err := store.Summary(context.Background(), securedomain.SummaryQuery{Limit: 100})
	require.NoError(t, err)
	out := make(map[string]bool, len(rows))
	for _, r := range rows {
		out[string(r.SessionID)] = true
	}
	return out
}

type storedClientInput struct {
	// One client.input transcript record from the ACTUAL process secure-session store.
	SessionID string
	TurnID    string
	TraceID   string
	Role      string
	Ordinal   int
	Parts     []string
}

// queryClientInputTranscript reads the ACTUAL process store (read-only via the existing
// runtimebundle.HostProcess testing accessor; no executor mutation) for client.input
// transcript records of one session.
func queryClientInputTranscript(t *testing.T, store ssessionapp.Store, sessionID string) []storedClientInput {
	t.Helper()
	require.NotEmpty(t, sessionID, "session ID must be present to query the store")
	require.NotNil(t, store, "process secure-session store must be present")
	items, err := store.Transcript(context.Background(), securedomain.SessionID(sessionID), securedomain.ReadOptions{Limit: 100})
	require.NoError(t, err)
	var out []storedClientInput
	for _, it := range items {
		if it.EventKind != "client.input" {
			continue
		}
		var payload struct {
			TraceID string   `json:"trace_id"`
			Role    string   `json:"role"`
			Ordinal int      `json:"ordinal"`
			Parts   []string `json:"parts"`
		}
		require.NoError(t, json.Unmarshal([]byte(it.PayloadRef), &payload), "stored client.input payload must decode")
		out = append(out, storedClientInput{
			SessionID: string(it.SessionID),
			TurnID:    string(it.TurnID),
			TraceID:   payload.TraceID,
			Role:      payload.Role,
			Ordinal:   payload.Ordinal,
			Parts:     payload.Parts,
		})
	}
	return out
}
