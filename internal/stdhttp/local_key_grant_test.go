package stdhttp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	coreauth "github.com/aiproxer/aiproxer/internal/core/auth"
	"github.com/aiproxer/aiproxer/internal/core/config"
	stdauth "github.com/aiproxer/aiproxer/internal/stdhttp/auth"
	sdkauth "github.com/aiproxer/aiproxer/pkg/aipsdk/auth"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/execview"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/transport/httpauth"
)

type policyRemoteFixture struct {
	principal string
	tenant    scope.Value
	level     sdkauth.RequiredLevel
}

func (f policyRemoteFixture) Decide(context.Context, sdkauth.InboundCallMeta) (sdkauth.Decision, error) {
	v := scope.PrincipalScopeView{PrincipalID: scope.Known(f.principal), TenantID: f.tenant, Origin: scope.OriginClient, SubjectKind: scope.SubjectService, Roles: []string{"tenant_admin"}}
	return sdkauth.Decision{Outcome: sdkauth.OutcomeAllow, Principal: execview.PrincipalView{ID: f.principal}, SatisfiedLevel: f.level, Scope: &v}, nil
}

func (f policyRemoteFixture) Authenticate(ctx context.Context, meta sdkauth.InboundCallMeta) (sdkauth.Decision, error) {
	return f.Decide(ctx, meta)
}

func requireScopedGrantError(t *testing.T, w *httptest.ResponseRecorder, status int, category string) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status = %d, want %d (%s)", w.Code, status, w.Body.String())
	}
	if got := w.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("content type = %q, want application/json", got)
	}
	var body map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("scoped refusal is not JSON: %q", w.Body.String())
	}
	if body["category"] != category {
		t.Fatalf("category = %q, want %q", body["category"], category)
	}
}

func TestLocalKeyGrantGuardWritesCategoryJSON(t *testing.T) {
	h := stdauth.LocalKeyGrantGuard(nil, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("unauthenticated request reached handler")
	}))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/admin/tenant-limits", nil))
	requireScopedGrantError(t, w, http.StatusUnauthorized, "unauthorized")
}

func TestScopeAuthenticatedGrantRefusesUnsupportedAuthorities(t *testing.T) {
	remote := policyRemoteFixture{"same", scope.Known("tenant-a"), sdkauth.LevelAPIKey}
	for _, tc := range []struct {
		name    string
		handler sdkauth.HandlerKind
		level   sdkauth.RequiredLevel
		auth    coreauth.Authenticator
	}{
		{"custom local lookalike", sdkauth.HandlerLocalAPIKey, sdkauth.LevelAPIKey, remote},
		{"remote lookalike", sdkauth.HandlerRemote, sdkauth.LevelAPIKey, &coreauth.PolicyAuthenticator{Handler: sdkauth.HandlerRemote, Required: sdkauth.LevelAPIKey, Remote: remote}},
		{"local noop", sdkauth.HandlerLocalNoop, sdkauth.LevelNone, &coreauth.PolicyAuthenticator{Handler: sdkauth.HandlerLocalNoop, Required: sdkauth.LevelNone, Noop: coreauth.LocalNoOpAuthenticator{Attribution: coreauth.LocalAttribution{TenantID: "tenant-a", Roles: []string{"tenant_admin"}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			providers := []httpauth.Provider{stdauth.NewPolicyProvider(tc.auth, nil, stdauth.PolicySnapshot{HandlerKind: tc.handler, RequiredLevel: tc.level}, nil)}
			h := stdauth.Middleware(nil, providers, stdauth.LocalKeyGrantGuard(providers, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				t.Fatal("unbound authority reached tenant handler")
			})))
			for _, method := range []string{http.MethodGet, http.MethodPut} {
				w := httptest.NewRecorder()
				h.ServeHTTP(w, httptest.NewRequest(method, "/admin/tenant-limits", nil))
				requireScopedGrantError(t, w, http.StatusForbidden, "forbidden")
			}
		})
	}
}

func TestScopeAuthenticatedGrantMatchesAllRecordIDs(t *testing.T) {
	keys, err := coreauth.NewLocalAPIKeyAuthenticator([]coreauth.LocalAPIKeyRecord{{
		KeyID: "k", PrincipalID: "p", Key: "fixture-direct-grant", Attribution: coreauth.LocalAttribution{TenantID: "t", Roles: []string{"tenant_admin"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	policy := &coreauth.PolicyAuthenticator{Handler: sdkauth.HandlerLocalAPIKey, Required: sdkauth.LevelAPIKey, APIKey: keys}
	verify := policy.LocalKeyGrantVerifier()
	v := scope.PrincipalScopeView{Origin: scope.OriginClient, TenantID: scope.Known("t"), PrincipalID: scope.Known("p"), CredentialID: scope.Known("k")}
	if g, ok := verify(v, "p", "k"); !ok || !slices.Contains(g.Roles, "tenant_admin") {
		t.Fatal("exact record refused")
	}
	for _, edit := range []func(*scope.PrincipalScopeView){
		func(v *scope.PrincipalScopeView) { v.TenantID = scope.Known("other") },
		func(v *scope.PrincipalScopeView) { v.PrincipalID = scope.Known("other") },
		func(v *scope.PrincipalScopeView) { v.CredentialID = scope.Known("other") },
		func(v *scope.PrincipalScopeView) { v.CredentialID = scope.Unknown() },
		func(v *scope.PrincipalScopeView) { v.Origin = scope.OriginInternal },
	} {
		mismatch := v
		edit(&mismatch)
		if _, ok := verify(mismatch, "p", "k"); ok {
			t.Fatal("mismatched binding granted")
		}
	}
	if _, ok := verify(v, "p", "unknown-key"); ok {
		t.Fatal("missing record granted")
	}
}

func TestScopeAuthenticatedMountUsesExactLocalGrant(t *testing.T) {
	records := []coreauth.LocalAPIKeyRecord{
		{KeyID: "admin-key", PrincipalID: "same", Key: "local-admin-fixture-key", Attribution: coreauth.LocalAttribution{TenantID: "tenant-a", Roles: []string{"tenant_admin"}}},
		{KeyID: "normal-key", PrincipalID: "same", Key: "local-normal-fixture-key", Attribution: coreauth.LocalAttribution{TenantID: "tenant-a"}},
		{KeyID: "foreign-key", PrincipalID: "same", Key: "local-foreign-fixture-key", Attribution: coreauth.LocalAttribution{TenantID: "tenant-b", Roles: []string{"tenant_admin"}}},
		{KeyID: "claim-key", PrincipalID: "same", Key: "local-claim-fixture-key", Attribution: coreauth.LocalAttribution{Roles: []string{"tenant_admin"}, SafeClaims: map[string]string{"tenant": "tenant-a"}}},
		{KeyID: "role-claim-key", PrincipalID: "same", Key: "local-role-claim-fixture-key", Attribution: coreauth.LocalAttribution{TenantID: "tenant-a", SafeClaims: map[string]string{"roles": "tenant_admin"}}},
	}
	keys, err := coreauth.NewLocalAPIKeyAuthenticator(records)
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []struct {
		name     string
		required sdkauth.RequiredLevel
		remote   policyRemoteFixture
	}{
		{"local", sdkauth.LevelAPIKey, policyRemoteFixture{}},
		{"composite matching", sdkauth.LevelAPIKeySSO, policyRemoteFixture{"same", scope.Known("tenant-a"), sdkauth.LevelAPIKeySSO}},
		{"composite other tenant", sdkauth.LevelAPIKeySSO, policyRemoteFixture{"same", scope.Known("tenant-b"), sdkauth.LevelAPIKeySSO}},
		{"composite other principal", sdkauth.LevelAPIKeySSO, policyRemoteFixture{"other", scope.Known("tenant-a"), sdkauth.LevelAPIKeySSO}},
		{"composite local tenant fallback", sdkauth.LevelAPIKeySSO, policyRemoteFixture{"same", scope.Unknown(), sdkauth.LevelAPIKeySSO}},
	} {
		t.Run(mode.name, func(t *testing.T) {
			required := mode.required
			authenticator := &coreauth.PolicyAuthenticator{Handler: sdkauth.HandlerLocalAPIKey, Required: required, APIKey: keys, Remote: mode.remote}
			provider := stdauth.NewPolicyProvider(authenticator, nil, stdauth.PolicySnapshot{HandlerKind: sdkauth.HandlerLocalAPIKey, RequiredLevel: required}, nil)
			provider.ClaimAttribution = coreauth.ClaimAttribution{TenantID: "tenant", Roles: "roles"}
			providers := []httpauth.Provider{provider}
			mux := http.NewServeMux()
			cfg := &config.Config{Diagnostics: config.DiagnosticsConfig{SharedSecret: "operator-fixture"}}
			if err := mountAdminMounts(adminMountsInput{Mux: mux, Cfg: cfg, Providers: providers, Mounts: []AdminMount{
				{Path: "/admin/scoped", ScopeAuthenticated: true, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					grant, ok := stdauth.LocalKeyGrantFromContext(r.Context())
					if !ok {
						t.Fatal("missing grant")
					}
					for _, role := range grant.Roles {
						if role == "tenant_admin" {
							_, _ = w.Write([]byte(grant.TenantID))
							return
						}
					}
					w.WriteHeader(http.StatusForbidden)
				})},
				{Path: "/admin/operator", Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })},
			}}); err != nil {
				t.Fatal(err)
			}
			mux.HandleFunc("/inference", func(w http.ResponseWriter, r *http.Request) {
				principal, tenant := "same", scope.Known("tenant-a")
				if required == sdkauth.LevelAPIKeySSO {
					principal = mode.remote.principal
					if mode.remote.tenant.IsKnown() {
						tenant = mode.remote.tenant
					}
				}
				v, ok := httpauth.ScopeFromContext(r.Context())
				if !ok || v.PrincipalID != scope.Known(principal) || v.TenantID != tenant || !slices.Contains(v.Roles, "tenant_admin") {
					t.Fatalf("inference attribution changed: %+v", v)
				}
				w.WriteHeader(204)
			})
			h := stdauth.Middleware(nil, providers, mux)
			for _, tc := range []struct {
				key, path string
				want      int
				body      string
			}{
				{"local-admin-fixture-key", "/admin/scoped", 200, "tenant-a"},
				{"local-normal-fixture-key", "/admin/scoped", 403, ""},
				{"local-foreign-fixture-key", "/admin/scoped", 200, "tenant-b"},
				{"local-claim-fixture-key", "/admin/scoped", 403, ""},
				{"local-role-claim-fixture-key", "/admin/scoped", 403, ""},
				{"local-admin-fixture-key", "/admin/operator", 403, ""},
				{"local-admin-fixture-key", "/inference", 204, ""},
			} {
				want, body := tc.want, tc.body
				if required == sdkauth.LevelAPIKeySSO && tc.path == "/admin/scoped" {
					want, body = 403, ""
				}
				for _, method := range []string{http.MethodGet, http.MethodPut} {
					r := httptest.NewRequest(method, tc.path, nil)
					r.Header.Set("Authorization", "Bearer "+tc.key)
					w := httptest.NewRecorder()
					h.ServeHTTP(w, r)
					if w.Code != want || body != "" && w.Body.String() != body {
						t.Fatalf("%s %s/%s: %d %q", method, tc.key, tc.path, w.Code, w.Body.String())
					}
				}
			}
		})
	}
}
