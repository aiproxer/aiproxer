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
	roles     []string
}

func (f policyRemoteFixture) Decide(context.Context, sdkauth.InboundCallMeta) (sdkauth.Decision, error) {
	v := scope.PrincipalScopeView{
		PrincipalID: scope.Known(f.principal), TenantID: f.tenant, Origin: scope.OriginClient,
		SubjectKind: scope.SubjectHuman, Roles: slices.Clone(f.roles),
	}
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

var managementGrantRecords = []coreauth.LocalAPIKeyRecord{
	{KeyID: "admin-key", PrincipalID: "svc-a", Key: "local-admin-fixture-key", Attribution: coreauth.LocalAttribution{TenantID: "tenant-a", Roles: []string{"tenant_admin"}}},
	{KeyID: "normal-key", PrincipalID: "svc-a", Key: "local-normal-fixture-key", Attribution: coreauth.LocalAttribution{TenantID: "tenant-a"}},
	{KeyID: "foreign-key", PrincipalID: "svc-b", Key: "local-foreign-fixture-key", Attribution: coreauth.LocalAttribution{TenantID: "tenant-b", Roles: []string{"tenant_admin"}}},
	{KeyID: "claim-key", PrincipalID: "svc-a", Key: "local-claim-fixture-key", Attribution: coreauth.LocalAttribution{TenantID: "tenant-a", SafeClaims: map[string]string{"roles": "tenant_admin"}}},
	{KeyID: "alice-key", PrincipalID: "alice", Key: "local-alice-fixture-key", Attribution: coreauth.LocalAttribution{TenantID: "tenant-a", Roles: []string{"tenant_admin"}}},
}

type grantProbe struct {
	seen  *[]coreauth.ManagementGrant
	roles bool
}

func (p grantProbe) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g, ok := stdauth.ManagementGrantFromContext(r.Context())
	if !ok || p.roles && !slices.Contains(g.Roles, "tenant_admin") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"category":"forbidden"}`))
		return
	}
	if p.seen != nil {
		*p.seen = append(*p.seen, g)
	}
	w.WriteHeader(http.StatusOK)
}

func grantRequest(t *testing.T, h http.Handler, method, path, key string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, nil)
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestManagementGrantGuardWritesCategoryJSON(t *testing.T) {
	h := stdauth.ManagementGrantGuard(nil, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("unauthenticated request reached handler")
	}))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/admin/tenant-limits", nil))
	requireScopedGrantError(t, w, http.StatusUnauthorized, "unauthorized")
}

func TestManagementGrantGuardRefusesUnsupportedAuthorities(t *testing.T) {
	remote := policyRemoteFixture{"same", scope.Known("tenant-a"), sdkauth.LevelAPIKey, []string{"tenant_admin"}}
	// The guard itself must refuse these authorities; reaching the next handler
	// at all is the failure, whatever status the handler would write.
	for _, tc := range []struct {
		name    string
		handler sdkauth.HandlerKind
		level   sdkauth.RequiredLevel
		auth    coreauth.Authenticator
	}{
		{"custom local lookalike", sdkauth.HandlerLocalAPIKey, sdkauth.LevelAPIKey, remote},
		{"local noop", sdkauth.HandlerLocalNoop, sdkauth.LevelNone, &coreauth.PolicyAuthenticator{Handler: sdkauth.HandlerLocalNoop, Required: sdkauth.LevelNone, Noop: coreauth.LocalNoOpAuthenticator{Attribution: coreauth.LocalAttribution{TenantID: "tenant-a", Roles: []string{"tenant_admin"}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			providers := []httpauth.Provider{stdauth.NewPolicyProvider(tc.auth, nil, stdauth.PolicySnapshot{HandlerKind: tc.handler, RequiredLevel: tc.level}, nil)}
			h := stdauth.Middleware(nil, providers, stdauth.ManagementGrantGuard(providers, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				t.Fatal("unbound authority reached tenant handler")
			})))
			for _, method := range []string{http.MethodGet, http.MethodPut} {
				w := grantRequest(t, h, method, "/admin/tenant-limits", "")
				requireScopedGrantError(t, w, http.StatusForbidden, "forbidden")
			}
		})
	}
	// A remote authority is proven, but it carries no record role: a role-gated
	// handler still refuses it. Delegated administration is the owning handler's
	// decision, never a transport shortcut.
	p := &coreauth.PolicyAuthenticator{Handler: sdkauth.HandlerRemote, Required: sdkauth.LevelAPIKey, Remote: remote}
	providers := []httpauth.Provider{stdauth.NewPolicyProvider(p, nil, stdauth.PolicySnapshot{HandlerKind: sdkauth.HandlerRemote, RequiredLevel: sdkauth.LevelAPIKey}, nil)}
	h := stdauth.Middleware(nil, providers, stdauth.ManagementGrantGuard(providers, grantProbe{roles: true}))
	requireScopedGrantError(t, grantRequest(t, h, http.MethodGet, "/admin/tenant-limits", ""), http.StatusForbidden, "forbidden")
}

func TestManagementGrantGuardLocalKey(t *testing.T) {
	keys, err := coreauth.NewLocalAPIKeyAuthenticator(managementGrantRecords)
	if err != nil {
		t.Fatal(err)
	}
	policy := &coreauth.PolicyAuthenticator{Handler: sdkauth.HandlerLocalAPIKey, Required: sdkauth.LevelAPIKey, APIKey: keys}
	providers := []httpauth.Provider{stdauth.NewPolicyProvider(policy, nil, stdauth.PolicySnapshot{HandlerKind: sdkauth.HandlerLocalAPIKey, RequiredLevel: sdkauth.LevelAPIKey}, nil)}
	var seen []coreauth.ManagementGrant
	h := stdauth.Middleware(nil, providers, stdauth.ManagementGrantGuard(providers, grantProbe{seen: &seen, roles: true}))
	for _, tc := range []struct {
		key  string
		want int
	}{
		{"local-admin-fixture-key", http.StatusOK},
		{"local-normal-fixture-key", http.StatusForbidden},
		{"local-claim-fixture-key", http.StatusForbidden},
		{"local-foreign-fixture-key", http.StatusOK},
	} {
		w := grantRequest(t, h, http.MethodGet, "/admin/tenant-limits", tc.key)
		if w.Code != tc.want {
			t.Fatalf("%s: %d %q", tc.key, w.Code, w.Body.String())
		}
	}
	if len(seen) != 2 {
		t.Fatalf("seen %+v", seen)
	}
	if g := seen[0]; g.TenantID != "tenant-a" || g.PrincipalID != "svc-a" {
		t.Fatalf("grant = %+v", g)
	}
	if g := seen[1]; g.TenantID != "tenant-b" || g.PrincipalID != "svc-b" {
		t.Fatalf("foreign grant = %+v", g)
	}
}

func TestManagementGrantGuardCompositeBindsSSOPrincipalToKeyTenant(t *testing.T) {
	keys, err := coreauth.NewLocalAPIKeyAuthenticator(managementGrantRecords)
	if err != nil {
		t.Fatal(err)
	}
	for _, remote := range []policyRemoteFixture{
		{"alice", scope.Known("tenant-a"), sdkauth.LevelAPIKeySSO, nil},
		{"alice", scope.Unknown(), sdkauth.LevelAPIKeySSO, nil},
	} {
		policy := &coreauth.PolicyAuthenticator{Handler: sdkauth.HandlerLocalAPIKey, Required: sdkauth.LevelAPIKeySSO, APIKey: keys, Remote: remote}
		provider := stdauth.NewPolicyProvider(policy, nil, stdauth.PolicySnapshot{HandlerKind: sdkauth.HandlerLocalAPIKey, RequiredLevel: sdkauth.LevelAPIKeySSO}, nil)
		provider.ClaimAttribution = coreauth.ClaimAttribution{Roles: "roles"}
		providers := []httpauth.Provider{provider}
		var seen []coreauth.ManagementGrant
		h := stdauth.Middleware(nil, providers, stdauth.ManagementGrantGuard(providers, grantProbe{seen: &seen, roles: true}))
		for _, tc := range []struct {
			key  string
			want int
		}{
			{"local-alice-fixture-key", http.StatusOK},
			{"local-admin-fixture-key", http.StatusForbidden},
			{"local-normal-fixture-key", http.StatusForbidden},
			{"local-claim-fixture-key", http.StatusForbidden},
			{"local-foreign-fixture-key", http.StatusForbidden},
		} {
			w := grantRequest(t, h, http.MethodGet, "/admin/tenant-limits", tc.key)
			if w.Code != tc.want {
				t.Fatalf("%s: %d %q", tc.key, w.Code, w.Body.String())
			}
		}
		if len(seen) != 1 {
			t.Fatalf("seen %+v", seen)
		}
		g := seen[0]
		if g.TenantID != "tenant-a" || g.PrincipalID != "alice" {
			t.Fatalf("grant = %+v", g)
		}
		if !slices.Contains(g.Roles, "tenant_admin") {
			t.Fatalf("personal key record roles missing: %+v", g)
		}
	}
}

func TestManagementGrantGuardInferenceAttributionIsNotProvenance(t *testing.T) {
	keys, err := coreauth.NewLocalAPIKeyAuthenticator(managementGrantRecords)
	if err != nil {
		t.Fatal(err)
	}
	remote := policyRemoteFixture{"alice", scope.Known("tenant-a"), sdkauth.LevelAPIKeySSO, []string{"tenant_admin"}}
	policy := &coreauth.PolicyAuthenticator{Handler: sdkauth.HandlerLocalAPIKey, Required: sdkauth.LevelAPIKeySSO, APIKey: keys, Remote: remote}
	provider := stdauth.NewPolicyProvider(policy, nil, stdauth.PolicySnapshot{HandlerKind: sdkauth.HandlerLocalAPIKey, RequiredLevel: sdkauth.LevelAPIKeySSO}, nil)
	provider.ClaimAttribution = coreauth.ClaimAttribution{Roles: "roles"}
	providers := []httpauth.Provider{provider}
	mux := http.NewServeMux()
	var inferenceScope scope.PrincipalScopeView
	mux.HandleFunc("/inference", func(w http.ResponseWriter, r *http.Request) {
		v, ok := httpauth.ScopeFromContext(r.Context())
		if !ok {
			t.Fatal("missing inference scope")
		}
		inferenceScope = v
		w.WriteHeader(http.StatusNoContent)
	})
	mux.Handle("/admin/tenant-limits", stdauth.ManagementGrantGuard(providers, grantProbe{roles: true}))
	h := stdauth.Middleware(nil, providers, mux)
	// A complete inference call with the personal admin key proves a tenant_admin
	// inference attribution for alice.
	if w := grantRequest(t, h, http.MethodGet, "/inference", "local-alice-fixture-key"); w.Code != http.StatusNoContent {
		t.Fatalf("inference: %d %q", w.Code, w.Body.String())
	}
	if !slices.Contains(inferenceScope.Roles, "tenant_admin") || inferenceScope.TenantID != scope.Known("tenant-a") {
		t.Fatalf("inference scope = %+v", inferenceScope)
	}
	// The same SSO identity with a different same-tenant key must not borrow it.
	requireScopedGrantError(t, grantRequest(t, h, http.MethodPut, "/admin/tenant-limits", "local-normal-fixture-key"), http.StatusForbidden, "forbidden")
	// A context that only carries a fabricated inference-style scope is not a grant.
	fabricated := httpauth.WithScope(context.Background(), inferenceScope)
	next := stdauth.ManagementGrantGuard(providers, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("scope-only context reached the tenant handler")
	}))
	r := httptest.NewRequest(http.MethodPut, "/admin/tenant-limits", nil).WithContext(fabricated)
	w := httptest.NewRecorder()
	next.ServeHTTP(w, r)
	requireScopedGrantError(t, w, http.StatusUnauthorized, "unauthorized")
}

type managementRemoteDeviceFixture struct {
	policyRemoteFixture
	device     sdkauth.DeviceIdentity
	credential scope.Value
}

func (f managementRemoteDeviceFixture) Decide(ctx context.Context, meta sdkauth.InboundCallMeta) (sdkauth.Decision, error) {
	d, err := f.policyRemoteFixture.Decide(ctx, meta)
	d.Device = f.device
	d.Scope.CredentialID = f.credential
	return d, err
}

func TestManagementGrantCompositeUsesPresentedLocalKey(t *testing.T) {
	keys, err := coreauth.NewLocalAPIKeyAuthenticator(managementGrantRecords)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, presented, remoteKey, principal, tenant string
		want                                          int
	}{
		{"unpresented admin record", "local-normal-fixture-key", "alice-key", "alice", "tenant-a", http.StatusForbidden},
		{"unpresented foreign record", "local-normal-fixture-key", "foreign-key", "svc-b", "tenant-b", http.StatusForbidden},
		{"independent remote credential", "local-alice-fixture-key", "oidc-device", "alice", "tenant-a", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remote := managementRemoteDeviceFixture{
				policyRemoteFixture: policyRemoteFixture{tc.principal, scope.Known(tc.tenant), sdkauth.LevelAPIKeySSO, nil},
				device:              sdkauth.DeviceIdentity{KeyID: tc.remoteKey}, credential: scope.Known(tc.remoteKey),
			}
			policy := &coreauth.PolicyAuthenticator{Handler: sdkauth.HandlerLocalAPIKey, Required: sdkauth.LevelAPIKeySSO, APIKey: keys, Remote: remote}
			providers := []httpauth.Provider{stdauth.NewPolicyProvider(policy, nil, stdauth.PolicySnapshot{HandlerKind: sdkauth.HandlerLocalAPIKey, RequiredLevel: sdkauth.LevelAPIKeySSO}, nil)}
			var seen []coreauth.ManagementGrant
			h := stdauth.Middleware(nil, providers, stdauth.ManagementGrantGuard(providers, grantProbe{seen: &seen, roles: true}))
			w := grantRequest(t, h, http.MethodGet, "/admin/tenant-limits", tc.presented)
			if w.Code != tc.want {
				t.Fatalf("status = %d, want %d: %s; grants=%+v", w.Code, tc.want, w.Body.String(), seen)
			}
			if tc.want == http.StatusOK && (len(seen) != 1 || seen[0].TenantID != tc.tenant || seen[0].PrincipalID != tc.principal) {
				t.Fatalf("grant did not bind presented key: %+v", seen)
			}
		})
	}
}

func TestManagementGrantGuardIsNotAttachedToOperatorMounts(t *testing.T) {
	keys, err := coreauth.NewLocalAPIKeyAuthenticator(managementGrantRecords)
	if err != nil {
		t.Fatal(err)
	}
	policy := &coreauth.PolicyAuthenticator{Handler: sdkauth.HandlerLocalAPIKey, Required: sdkauth.LevelAPIKey, APIKey: keys}
	provider := stdauth.NewPolicyProvider(policy, nil, stdauth.PolicySnapshot{HandlerKind: sdkauth.HandlerLocalAPIKey, RequiredLevel: sdkauth.LevelAPIKey}, nil)
	providers := []httpauth.Provider{provider}
	mux := http.NewServeMux()
	if err := mountAdminMounts(adminMountsInput{
		Mux: mux, Cfg: &config.Config{Diagnostics: config.DiagnosticsConfig{SharedSecret: "operator-fixture"}}, Providers: providers,
		Mounts: []AdminMount{
			{Path: "/admin/scoped", ScopeAuthenticated: true, Handler: grantProbe{roles: true}},
			{Path: "/admin/operator", Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })},
		},
	}); err != nil {
		t.Fatal(err)
	}
	h := stdauth.Middleware(nil, providers, mux)
	if w := grantRequest(t, h, http.MethodGet, "/admin/operator", "local-admin-fixture-key"); w.Code != http.StatusForbidden {
		t.Fatalf("operator mount accepted a tenant grant: %d %q", w.Code, w.Body.String())
	}
	if w := grantRequest(t, h, http.MethodGet, "/admin/scoped", "local-admin-fixture-key"); w.Code != http.StatusOK {
		t.Fatalf("scoped: %d %q", w.Code, w.Body.String())
	}
}

func TestManagementGrantGuardClaimAttributionCannotForgeTenantOrRole(t *testing.T) {
	records := []coreauth.LocalAPIKeyRecord{
		{KeyID: "admin-key", PrincipalID: "svc-a", Key: "local-admin-fixture-key", Attribution: coreauth.LocalAttribution{TenantID: "tenant-a", Roles: []string{"tenant_admin"}}},
		{KeyID: "claim-tenant-key", PrincipalID: "svc-a", Key: "local-claim-tenant-fixture-key", Attribution: coreauth.LocalAttribution{SafeClaims: map[string]string{"tenant": "tenant-a"}}},
		{KeyID: "claim-role-key", PrincipalID: "svc-a", Key: "local-claim-role-fixture-key", Attribution: coreauth.LocalAttribution{TenantID: "tenant-a", SafeClaims: map[string]string{"roles": "tenant_admin"}}},
	}
	keys, err := coreauth.NewLocalAPIKeyAuthenticator(records)
	if err != nil {
		t.Fatal(err)
	}
	policy := &coreauth.PolicyAuthenticator{Handler: sdkauth.HandlerLocalAPIKey, Required: sdkauth.LevelAPIKey, APIKey: keys}
	provider := stdauth.NewPolicyProvider(policy, nil, stdauth.PolicySnapshot{HandlerKind: sdkauth.HandlerLocalAPIKey, RequiredLevel: sdkauth.LevelAPIKey}, nil)
	provider.ClaimAttribution = coreauth.ClaimAttribution{TenantID: "tenant", Roles: "roles"}
	providers := []httpauth.Provider{provider}
	mux := http.NewServeMux()
	var inferenceScope scope.PrincipalScopeView
	mux.HandleFunc("/inference", func(w http.ResponseWriter, r *http.Request) {
		v, ok := httpauth.ScopeFromContext(r.Context())
		if !ok {
			t.Fatal("missing inference scope")
		}
		inferenceScope = v
		w.WriteHeader(http.StatusNoContent)
	})
	var seen []coreauth.ManagementGrant
	mux.Handle("/admin/tenant-limits", stdauth.ManagementGrantGuard(providers, grantProbe{seen: &seen}))
	h := stdauth.Middleware(nil, providers, mux)

	// Inference attribution still projects claims as before.
	if w := grantRequest(t, h, http.MethodGet, "/inference", "local-claim-tenant-fixture-key"); w.Code != http.StatusNoContent {
		t.Fatalf("claim tenant inference: %d %q", w.Code, w.Body.String())
	}
	if inferenceScope.TenantID != scope.Known("tenant-a") {
		t.Fatalf("claim tenant projection lost: %+v", inferenceScope)
	}
	if w := grantRequest(t, h, http.MethodGet, "/inference", "local-claim-role-fixture-key"); w.Code != http.StatusNoContent {
		t.Fatalf("claim role inference: %d %q", w.Code, w.Body.String())
	}
	if !slices.Contains(inferenceScope.Roles, "tenant_admin") {
		t.Fatalf("claim role projection lost: %+v", inferenceScope)
	}

	// A tenant that exists only as a projected claim is not management
	// provenance: the guard refuses before the handler runs.
	requireScopedGrantError(t, grantRequest(t, h, http.MethodGet, "/admin/tenant-limits", "local-claim-tenant-fixture-key"), http.StatusForbidden, "forbidden")
	if len(seen) != 0 {
		t.Fatalf("claim-tenant key reached handler: %+v", seen)
	}

	// A role that exists only as a projected claim reaches the handler as
	// provenance without the role; the handler, not the claim, authorizes.
	if w := grantRequest(t, h, http.MethodGet, "/admin/tenant-limits", "local-claim-role-fixture-key"); w.Code != http.StatusOK {
		t.Fatalf("claim role scoped: %d %q", w.Code, w.Body.String())
	}
	if len(seen) != 1 {
		t.Fatalf("seen %+v", seen)
	}
	if g := seen[0]; g.TenantID != "tenant-a" || g.PrincipalID != "svc-a" || len(g.Roles) != 0 {
		t.Fatalf("claim role became grant role: %+v", g)
	}

	// Control: the record-configured tenant_admin still grants.
	if w := grantRequest(t, h, http.MethodGet, "/admin/tenant-limits", "local-admin-fixture-key"); w.Code != http.StatusOK {
		t.Fatalf("record role scoped: %d %q", w.Code, w.Body.String())
	}
	if len(seen) != 2 || !slices.Contains(seen[1].Roles, "tenant_admin") {
		t.Fatalf("record role grant lost: %+v", seen)
	}
}

// remoteClaimTenantFixture is a remote authority whose vetted safe claims carry
// the tenant while its explicit scope leaves the tenant unknown.
type remoteClaimTenantFixture struct {
	principal string
	claims    map[string]string
}

func (f remoteClaimTenantFixture) Decide(context.Context, sdkauth.InboundCallMeta) (sdkauth.Decision, error) {
	v := scope.PrincipalScopeView{
		Origin: scope.OriginClient, SubjectKind: scope.SubjectHuman,
		PrincipalID: scope.Known(f.principal), TenantID: scope.Unknown(), SafeClaims: f.claims,
		Roles: []string{"tenant_admin"},
	}
	return sdkauth.Decision{
		Outcome: sdkauth.OutcomeAllow, Principal: execview.PrincipalView{ID: f.principal},
		SatisfiedLevel: sdkauth.LevelAPIKey, Scope: &v,
	}, nil
}

func (f remoteClaimTenantFixture) Authenticate(ctx context.Context, meta sdkauth.InboundCallMeta) (sdkauth.Decision, error) {
	return f.Decide(ctx, meta)
}

func TestManagementGrantGuardRemoteClaimFilledTenantCarriesNoRole(t *testing.T) {
	remote := remoteClaimTenantFixture{principal: "alice", claims: map[string]string{"tenant": "tenant-a"}}
	policy := &coreauth.PolicyAuthenticator{Handler: sdkauth.HandlerRemote, Required: sdkauth.LevelAPIKey, Remote: remote}
	provider := stdauth.NewPolicyProvider(policy, nil, stdauth.PolicySnapshot{HandlerKind: sdkauth.HandlerRemote, RequiredLevel: sdkauth.LevelAPIKey}, nil)
	provider.ClaimAttribution = coreauth.ClaimAttribution{TenantID: "tenant", Roles: "roles"}
	providers := []httpauth.Provider{provider}

	// The claim-filled tenant is provenance, but it carries no record role:
	// a role-gated handler still refuses until an operator delegation exists.
	h := stdauth.Middleware(nil, providers, stdauth.ManagementGrantGuard(providers, grantProbe{roles: true}))
	requireScopedGrantError(t, grantRequest(t, h, http.MethodGet, "/admin/tenant-limits", ""), http.StatusForbidden, "forbidden")

	var seen []coreauth.ManagementGrant
	h = stdauth.Middleware(nil, providers, stdauth.ManagementGrantGuard(providers, grantProbe{seen: &seen}))
	if w := grantRequest(t, h, http.MethodGet, "/admin/tenant-limits", ""); w.Code != http.StatusOK {
		t.Fatalf("claim-filled remote tenant: %d %q", w.Code, w.Body.String())
	}
	if len(seen) != 1 || seen[0].TenantID != "tenant-a" || seen[0].PrincipalID != "alice" || len(seen[0].Roles) != 0 {
		t.Fatalf("grant = %+v, want tenant-a/alice with no roles", seen)
	}
}
