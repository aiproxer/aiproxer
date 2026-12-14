package anthropicmessages

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/credpool"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/promptcache"
)

func automaticCacheCall(t *testing.T, ttl aipapi.AutomaticCacheTTL, present bool) aipapi.Call {
	t.Helper()
	call := aipapi.Call{
		Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("stable prefix")}}},
		Items:        []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}}}},
	}
	if !present {
		return call
	}
	ext, err := aipapi.NewAutomaticCacheControl(ttl)
	if err != nil {
		t.Fatalf("NewAutomaticCacheControl(%q): %v", ttl, err)
	}
	call.SemanticExtensions = []aipapi.SemanticExtension{ext}
	return call
}

func automaticCacheCandidate() routing.AttemptCandidate {
	return routing.AttemptCandidate{Primary: routing.Primary{Model: cacheTestModel}}
}

const cacheTestModel = "claude-3-5-haiku-20241022"

type cacheWireCapture struct {
	mu     sync.Mutex
	bodies [][]byte
}

func (c *cacheWireCapture) handler(t *testing.T, failFirst bool) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read provider request: %v", err)
		}
		c.mu.Lock()
		c.bodies = append(c.bodies, body)
		attempt := len(c.bodies)
		c.mu.Unlock()
		if failFirst && attempt == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"invalid key"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, credentialRotationSuccessSSE)
	})
}

func (c *cacheWireCapture) snapshot() [][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([][]byte(nil), c.bodies...)
}

type wireCacheControl struct {
	Type string  `json:"type"`
	TTL  *string `json:"ttl"`
}

func assertWireCacheControl(t *testing.T, body []byte, wantPresent bool, wantTTL string) {
	t.Helper()
	var wire struct {
		CacheControl *wireCacheControl `json:"cache_control"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		t.Fatalf("unmarshal provider body: %v", err)
	}
	if !wantPresent {
		if wire.CacheControl != nil {
			t.Fatalf("unexpected cache_control: %+v", wire.CacheControl)
		}
		return
	}
	if wire.CacheControl == nil || wire.CacheControl.Type != "ephemeral" {
		t.Fatalf("cache_control = %+v, want ephemeral marker", wire.CacheControl)
	}
	if wantTTL == "" {
		if wire.CacheControl.TTL != nil {
			t.Fatalf("cache_control.ttl = %q, want omitted", *wire.CacheControl.TTL)
		}
		return
	}
	if wire.CacheControl.TTL == nil || *wire.CacheControl.TTL != wantTTL {
		t.Fatalf("cache_control.ttl = %v, want %q", wire.CacheControl.TTL, wantTTL)
	}
}

func TestNewBackend_AdvertisesAutomaticCacheControlOnlyWhenSupported(t *testing.T) {
	t.Parallel()
	supported := NewBackend(Config{BackendID: "anthropic", BaseURL: "https://example.invalid", APIKey: "secret", SupportsClientAutomaticCacheControl: true})
	if _, ok := supported.Caps[aipapi.CapabilityAutomaticCacheControl]; !ok {
		t.Fatal("supported adapter must advertise the automatic cache-control capability")
	}
	modelCaps := supported.ResolveCaps(t.Context(), aipapi.Call{}, automaticCacheCandidate())
	if _, ok := modelCaps[aipapi.CapabilityAutomaticCacheControl]; !ok {
		t.Fatal("model-resolved caps must retain the automatic cache-control capability")
	}
	wantRequirement := aipapi.AutomaticCacheControlRequirement()
	if !slices.Contains(supported.DialectSupport.ExtensionTypes, wantRequirement) {
		t.Fatalf("dialect support = %+v, want exact requirement %+v", supported.DialectSupport.ExtensionTypes, wantRequirement)
	}

	unsupported := NewBackend(Config{BackendID: "anthropic", BaseURL: "https://example.invalid", APIKey: "secret"})
	if _, ok := unsupported.Caps[aipapi.CapabilityAutomaticCacheControl]; ok {
		t.Fatal("unsupported adapter must not advertise the automatic cache-control capability")
	}
	unsupportedModelCaps := unsupported.ResolveCaps(t.Context(), aipapi.Call{}, automaticCacheCandidate())
	if _, ok := unsupportedModelCaps[aipapi.CapabilityAutomaticCacheControl]; ok {
		t.Fatal("unsupported model-resolved caps must not advertise the capability")
	}
	if len(unsupported.DialectSupport.ExtensionTypes) != 0 {
		t.Fatalf("unsupported dialect support = %+v, want empty", unsupported.DialectSupport.ExtensionTypes)
	}
}

func TestPrepareCacheControl_ClientDirectiveOverridesOperatorEnrollment(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		enrollment    string
		operatorTTL   string
		clientPresent bool
		clientTTL     aipapi.AutomaticCacheTTL
		wantPresent   bool
		wantTTL       aipapi.AutomaticCacheTTL
	}{
		{"absent disabled", "disabled", "", false, "", false, ""},
		{"operator 5m", "automatic", "5m", false, "", true, aipapi.AutomaticCacheTTL5m},
		{"operator 1h", "automatic", "1h", false, "", true, aipapi.AutomaticCacheTTL1h},
		{"client default over operator 1h", "automatic", "1h", true, aipapi.AutomaticCacheTTLDefault, true, aipapi.AutomaticCacheTTLDefault},
		{"client 5m", "automatic", "1h", true, aipapi.AutomaticCacheTTL5m, true, aipapi.AutomaticCacheTTL5m},
		{"client 1h over operator 5m", "automatic", "5m", true, aipapi.AutomaticCacheTTL1h, true, aipapi.AutomaticCacheTTL1h},
		{"client 1h with enrollment disabled", "disabled", "", true, aipapi.AutomaticCacheTTL1h, true, aipapi.AutomaticCacheTTL1h},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{
				CacheEnrollment:                     tc.enrollment,
				CacheTTL:                            tc.operatorTTL,
				SupportsClientAutomaticCacheControl: true,
			}
			call := automaticCacheCall(t, tc.clientTTL, tc.clientPresent)
			params, err := ParamsForCall(&call, automaticCacheCandidate())
			if err != nil {
				t.Fatal(err)
			}
			if err := prepareCacheControl(&params, cfg, call); err != nil {
				t.Fatalf("prepareCacheControl: %v", err)
			}
			gotTTL, gotPresent := cacheTTLFromParam(params.CacheControl)
			if gotPresent != tc.wantPresent || gotTTL != tc.wantTTL {
				t.Fatalf("cache control = (%q, %v), want (%q, %v)", gotTTL, gotPresent, tc.wantTTL, tc.wantPresent)
			}
		})
	}
}

func TestBackendWire_ClientAutomaticCacheControlUsesTypedParamsInBothAuthBranches(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		noAuth  bool
		ttl     aipapi.AutomaticCacheTTL
		wantTTL string
	}{
		{"auth default", false, aipapi.AutomaticCacheTTLDefault, ""},
		{"auth 5m", false, aipapi.AutomaticCacheTTL5m, "5m"},
		{"auth 1h", false, aipapi.AutomaticCacheTTL1h, "1h"},
		{"no-auth default", true, aipapi.AutomaticCacheTTLDefault, ""},
		{"no-auth 1h", true, aipapi.AutomaticCacheTTL1h, "1h"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capture := &cacheWireCapture{}
			srv := httptest.NewServer(capture.handler(t, false))
			t.Cleanup(srv.Close)
			zero := 0
			cfg := Config{
				BackendID:                           "anthropic",
				BaseURL:                             srv.URL,
				HTTPClient:                          srv.Client(),
				SDKMaxRetries:                       &zero,
				SupportsClientAutomaticCacheControl: true,
				CacheEnrollment:                     "automatic",
				CacheTTL:                            "5m",
			}
			if tc.noAuth {
				cfg.CompatibleModeAuth = true
			} else {
				cfg.APIKey = "secret"
			}
			be := NewBackend(cfg)
			stream, err := be.Open(t.Context(), automaticCacheCall(t, tc.ttl, true), automaticCacheCandidate())
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			if _, err := aipapi.Collect(t.Context(), stream); err != nil {
				t.Fatalf("Collect: %v", err)
			}
			bodies := capture.snapshot()
			if len(bodies) != 1 {
				t.Fatalf("provider requests = %d, want 1", len(bodies))
			}
			assertWireCacheControl(t, bodies[0], true, tc.wantTTL)
		})
	}
}

func TestBackendWire_UnsupportedAdapterRefusesClientDirectiveBeforeIO(t *testing.T) {
	t.Parallel()
	capture := &cacheWireCapture{}
	srv := httptest.NewServer(capture.handler(t, false))
	t.Cleanup(srv.Close)
	be := NewBackend(Config{
		BackendID:  "anthropic",
		BaseURL:    srv.URL,
		APIKey:     "secret",
		HTTPClient: srv.Client(),
	})
	_, err := be.Open(t.Context(), automaticCacheCall(t, aipapi.AutomaticCacheTTL1h, true), automaticCacheCandidate())
	if err == nil {
		t.Fatal("unsupported adapter must refuse a client directive")
	}
	if got := capture.snapshot(); len(got) != 0 {
		t.Fatalf("unsupported adapter made %d provider requests before refusing", len(got))
	}
}

func TestBackendCredentialRetry_PreservesClientDirectiveOnEveryAttempt(t *testing.T) {
	t.Parallel()
	capture := &cacheWireCapture{}
	srv := httptest.NewServer(capture.handler(t, true))
	t.Cleanup(srv.Close)
	zero := 0
	be := NewBackend(Config{
		BackendID:                           "anthropic",
		BaseURL:                             srv.URL,
		APIKeys:                             []string{"k1", "k2"},
		HTTPClient:                          srv.Client(),
		SDKMaxRetries:                       &zero,
		SupportsClientAutomaticCacheControl: true,
	})
	stream, err := be.Open(t.Context(), automaticCacheCall(t, aipapi.AutomaticCacheTTL1h, true), automaticCacheCandidate())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := aipapi.Collect(t.Context(), stream); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	bodies := capture.snapshot()
	if len(bodies) != 2 {
		t.Fatalf("provider requests = %d, want 2 credential attempts", len(bodies))
	}
	for _, body := range bodies {
		assertWireCacheControl(t, body, true, "1h")
	}
}

func TestCacheRuntime_RenewalUsesResolvedDirectiveAndLifetime(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		clientTTL    aipapi.AutomaticCacheTTL
		operatorTTL  string
		wantTTL      string
		wantDuration string
	}{
		{"client default over operator 1h", aipapi.AutomaticCacheTTLDefault, "1h", "", "5m"},
		{"client 5m over operator 1h", aipapi.AutomaticCacheTTL5m, "1h", "5m", "5m"},
		{"client 1h over operator 5m", aipapi.AutomaticCacheTTL1h, "5m", "1h", "1h"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var renewalBodies [][]byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read renewal body: %v", err)
				}
				mu.Lock()
				renewalBodies = append(renewalBodies, body)
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"usage":{"input_tokens":10,"output_tokens":0,"cache_read_input_tokens":100,"cache_creation_input_tokens":0}}`)
			}))
			t.Cleanup(srv.Close)
			zero := 0
			cfg := Config{
				BackendID:                           "anthropic",
				BaseURL:                             srv.URL,
				HTTPClient:                          srv.Client(),
				SDKMaxRetries:                       &zero,
				Credentials:                         []credpool.Credential{{ID: "c0", Secret: "secret"}},
				CacheEnrollment:                     "automatic",
				CacheTTL:                            tc.operatorTTL,
				SupportsClientAutomaticCacheControl: true,
			}
			pool, noAuth, err := buildCompatibleOrRequiredPool(cfg)
			if err != nil {
				t.Fatal(err)
			}
			runtime, err := newCacheRuntime(cfg, pool, noAuth)
			if err != nil || runtime == nil || runtime.controller == nil {
				t.Fatalf("cache runtime = %#v, err = %v", runtime, err)
			}
			call := automaticCacheCall(t, tc.clientTTL, true)
			cand := automaticCacheCandidate()
			params, err := ParamsForCall(&call, cand)
			if err != nil {
				t.Fatal(err)
			}
			if err := prepareCacheControl(&params, cfg, call); err != nil {
				t.Fatal(err)
			}
			ctx := promptcache.WithObservationLineage(t.Context(), promptcache.ObservationLineage{ALegID: "a", BLegID: "b"})
			state := runtime.state(ctx, call, params, cand, "anthropic")
			if state == nil {
				t.Fatal("eligible attempt did not create cache state")
			}
			if state.ttl != tc.wantDuration {
				t.Fatalf("observation ttl = %q, want %q", state.ttl, tc.wantDuration)
			}
			assertWireCacheControl(t, mustRenewalBody(t, state.renewal), true, tc.wantTTL)
			var snapshot struct {
				System []map[string]json.RawMessage `json:"system"`
			}
			if err := json.Unmarshal(state.renewal.RawRequest, &snapshot); err != nil {
				t.Fatal(err)
			}
			for i, block := range snapshot.System {
				if _, ok := block["cache_control"]; ok {
					t.Fatalf("renewal system block %d synthesized a cache_control marker", i)
				}
			}

			read := int64(100)
			obs, err := runtime.hook(ctx, CacheObservation{
				Lineage:      state.lineage,
				Model:        state.renewal.Model,
				TTL:          state.ttl,
				Renewal:      state.renewal,
				Evidence:     promptcache.CacheEvidence{CacheReadTokens: &read},
				ObservedAt:   state.observedAt,
				CredentialID: "c0",
			})
			if err != nil {
				t.Fatalf("cache observation: %v", err)
			}
			duration, err := time.ParseDuration(tc.wantDuration)
			if err != nil {
				t.Fatal(err)
			}
			if obs.Timing.ExpiresAt == nil || !obs.Timing.ExpiresAt.Equal(state.observedAt.Add(duration)) {
				t.Fatalf("expiry = %v, want %v", obs.Timing.ExpiresAt, state.observedAt.Add(duration))
			}
			if _, err := runtime.controller.Renew(ctx, promptcache.RenewRequest{Handle: obs.Handle, OperationID: "automatic-cache-test"}); err != nil {
				t.Fatalf("Renew: %v", err)
			}
			mu.Lock()
			bodies := append([][]byte(nil), renewalBodies...)
			mu.Unlock()
			if len(bodies) != 1 {
				t.Fatalf("renewal requests = %d, want 1", len(bodies))
			}
			assertWireCacheControl(t, bodies[0], true, tc.wantTTL)
		})
	}
}

func mustRenewalBody(t *testing.T, snapshot RenewalSnapshot) []byte {
	t.Helper()
	body, err := renewalBody(snapshot)
	if err != nil {
		t.Fatalf("renewalBody: %v", err)
	}
	return body
}

func TestCacheRuntime_ClientDirectiveAloneDoesNotEnableKeepWarm(t *testing.T) {
	t.Parallel()
	called := false
	be := NewBackend(Config{
		BackendID:                           "anthropic",
		BaseURL:                             "https://example.invalid",
		APIKey:                              "secret",
		SupportsClientAutomaticCacheControl: true,
		CacheObservation: func(context.Context, CacheObservation) (promptcache.Observation, error) {
			called = true
			return promptcache.Observation{}, nil
		},
	})
	if be.ResolvePromptCacheProfile != nil || be.RenewPromptCache != nil || be.ReleasePromptCache != nil {
		t.Fatal("client directive must not activate keep-warm when enrollment is disabled")
	}
	if called {
		t.Fatal("observation hook was called without an eligible enrollment")
	}
}

func TestRenewalSnapshotFromParams_NeverSynthesizesCacheControl(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("stable prefix")}}},
		Items:        []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}}}},
	}
	params, err := ParamsForCall(&call, automaticCacheCandidate())
	if err != nil {
		t.Fatal(err)
	}
	assertWireCacheControl(t, mustRenewalBody(t, renewalSnapshotFromParams(params)), false, "")
}
