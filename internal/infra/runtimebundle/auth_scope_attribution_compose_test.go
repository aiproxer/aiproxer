package runtimebundle_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	coreauth "github.com/aiproxer/aiproxer/internal/core/auth"
	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/pluginreg"
	"github.com/aiproxer/aiproxer/internal/plugins/features/proxymemory"
	"github.com/aiproxer/aiproxer/internal/standardplugins"
	stdhttpauth "github.com/aiproxer/aiproxer/internal/stdhttp/auth"
	"github.com/aiproxer/aiproxer/internal/testkit"
	sdkauth "github.com/aiproxer/aiproxer/pkg/aipsdk/auth"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/execview"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"gopkg.in/yaml.v3"
)

// localScopeAttributionConfig is a single-user local_noop deployment whose
// operator declared the deployment's tenant/org/team dimensions.
func localScopeAttributionConfig() *config.Config {
	var empty yaml.Node
	return &config.Config{
		Access: config.AccessConfig{Mode: "single_user"},
		Auth: config.AuthConfig{
			Handler:       "local_noop",
			RequiredLevel: "none",
			LocalAttribution: config.AuthLocalAttribution{
				TenantID: "tenant-local", OrganizationID: "org-local", DepartmentID: "dept-local",
				WorkspaceID: "ws-local", ProjectID: "team-local", CostCenterID: "cc-local",
				Roles: []string{"owner"},
			},
		},
		Server:     config.ServerConfig{Address: "127.0.0.1:8080"},
		Routing:    config.RoutingConfig{MaxAttempts: 3},
		Continuity: config.ContinuityConfig{InMemory: true},
		Plugins: config.PluginsConfig{
			Backends: []config.PluginConfig{{Kind: "openai-responses", ID: "be", Enabled: true, Config: empty}},
		},
	}
}

// TestBuild_composedLocalNoop_carriesOperatorScopeAttribution proves the default
// local auth method reaches every scoped-limit dimension from operator config
// through the real HTTP auth middleware, and that request input adds nothing.
func TestBuild_composedLocalNoop_carriesOperatorScopeAttribution(t *testing.T) {
	t.Parallel()
	reg := pluginreg.NewRegistry()
	if err := standardplugins.InstallStandardBackendsOn(reg, standardplugins.UpstreamAPIKeys{}); err != nil {
		t.Fatal(err)
	}
	cfg := localScopeAttributionConfig()
	if err := config.Validate(cfg); err != nil {
		t.Fatal(err)
	}
	_, cand := mustProcessAndCandidate(t, cfg, &runtimebundle.BuildOptions{
		PluginRegistry: reg,
		Auth: runtimebundle.AuthOptions{OSIdentity: fixedOSIdentity{snap: coreauth.OSIdentitySnapshot{
			PrincipalID: "local-user", DisplayName: "Local User",
		}}},
	})
	h := stdhttpauth.Middleware(nil, runtimebundle.CandidateHTTPAuthProviders(cand), http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		s, ok := scope.ScopeFromContext(r.Context())
		if !ok {
			t.Error("trusted scope missing from the request context")
			return
		}
		assertScopeDimensions(t, s, map[string]string{
			"tenant": "tenant-local", "organization": "org-local", "department": "dept-local",
			"workspace": "ws-local", "project": "team-local", "cost_center": "cc-local",
		})
		if !s.PrincipalID.Equal(scope.Known("local-user")) {
			t.Errorf("principal = %+v", s.PrincipalID)
		}
		if !s.AuthMethod.Equal(scope.Known("local_noop")) {
			t.Errorf("auth_method = %+v", s.AuthMethod)
		}
	}))
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","aip":{"project_id":"forged"}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-AIP-Project", "forged-project")
	req.Header.Set("X-AIP-Tenant", "forged-tenant")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
}

// TestBuild_composedRemoteSSO_mapsVettedClaimsAndKeepsKeyAttribution proves the
// delegated token method can reach the same dimensions from vetted claims, and that
// the local API key's operator attribution survives a principal-only SSO decision.
func TestBuild_composedRemoteSSO_mapsVettedClaimsAndKeepsKeyAttribution(t *testing.T) {
	t.Parallel()
	reg := pluginreg.NewRegistry()
	if err := standardplugins.InstallStandardBackendsOn(reg, standardplugins.UpstreamAPIKeys{}); err != nil {
		t.Fatal(err)
	}
	cfg := tenantAttributionConfig("remote", "api_key_sso")
	cfg.Auth.ClaimAttribution = config.AuthClaimAttribution{
		ProjectID: "project", Roles: "groups",
	}
	// Leave the project dimension unset on the key so the claim mapping is the only
	// possible source; every other dimension still comes from the key attribution.
	for i := range cfg.Auth.LocalAPIKeys {
		cfg.Auth.LocalAPIKeys[i].Attribution.ProjectID = ""
	}
	if err := config.Validate(cfg); err != nil {
		t.Fatal(err)
	}
	_, cand := mustProcessAndCandidate(t, cfg, &runtimebundle.BuildOptions{
		PluginRegistry: reg,
		Auth: runtimebundle.AuthOptions{RemoteDecider: &testkit.StubRemoteDecider{
			Decision: sdkauth.Decision{
				Outcome:   sdkauth.OutcomeAllow,
				Principal: execview.PrincipalView{ID: "sso-user", Claims: map[string]string{"project": "team-claim", "groups": "sso-role"}},
			},
		}},
	})
	var observed scope.PrincipalScopeView
	h := stdhttpauth.Middleware(nil, runtimebundle.CandidateHTTPAuthProviders(cand), http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		observed, _ = scope.ScopeFromContext(r.Context())
	}))
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tenantAttributionKeyA)
	// Client-controlled input must never become attribution.
	req.Header.Set("X-AIP-Project", "forged-project")
	req.Header.Set("X-AIP-Tenant", "forged-tenant")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if observed.PrincipalID.String() != "sso-user" {
		t.Fatalf("principal = %+v, want the SSO identity", observed.PrincipalID)
	}
	// The claim mapping filled the project; the remote assertion wins if it ever
	// names one. The local key still supplies its tenant, org, workspace, etc.
	assertScopeDimensions(t, observed, map[string]string{
		"tenant": "tenant-a", "organization": "org-1", "department": "dept-1",
		"workspace": "ws-1", "project": "team-claim", "cost_center": "cc-1",
	})
	if !observed.AuthMethod.Equal(scope.Known("api_key_sso")) {
		t.Errorf("auth_method = %+v", observed.AuthMethod)
	}
	for _, role := range []string{"sso-role", "operator", "auditor"} {
		found := false
		for _, got := range observed.Roles {
			found = found || got == role
		}
		if !found {
			t.Errorf("roles = %v, missing %q", observed.Roles, role)
		}
	}
	// The attributed owner is usable by a downstream consumer (memory scoping),
	// which is the same frozen view the spend-limit projector reads.
	if _, reason, ok := proxymemory.CheckEligible(proxymemory.Config{Principals: []string{"*"}}, observed); !ok {
		t.Fatalf("attributed scope ineligible: %s", reason)
	}
}

// TestBuild_composedRemoteToken_mapsEveryDimensionFromVettedClaims proves the
// delegated token method (no local key leg) reaches every scoped-limit dimension
// from a claim mapping, still ignoring client-supplied scope hints.
func TestBuild_composedRemoteToken_mapsEveryDimensionFromVettedClaims(t *testing.T) {
	t.Parallel()
	reg := pluginreg.NewRegistry()
	if err := standardplugins.InstallStandardBackendsOn(reg, standardplugins.UpstreamAPIKeys{}); err != nil {
		t.Fatal(err)
	}
	cfg := tenantAttributionConfig("remote", "api_key")
	cfg.Auth.ClaimAttribution = config.AuthClaimAttribution{
		CredentialID: "client_id", TenantID: "tenant", OrganizationID: "org",
		DepartmentID: "dept", WorkspaceID: "workspace", ProjectID: "project",
		CostCenterID: "cost_center", Roles: "groups",
	}
	if err := config.Validate(cfg); err != nil {
		t.Fatal(err)
	}
	_, cand := mustProcessAndCandidate(t, cfg, &runtimebundle.BuildOptions{
		PluginRegistry: reg,
		Auth: runtimebundle.AuthOptions{RemoteDecider: &testkit.StubRemoteDecider{
			Decision: sdkauth.Decision{
				Outcome: sdkauth.OutcomeAllow,
				Principal: execview.PrincipalView{ID: "token-user", Claims: map[string]string{
					"client_id": "oauth-client-1", "tenant": "tenant-token", "org": "org-token",
					"dept": "dept-token", "workspace": "ws-token", "project": "team-token",
					"cost_center": "cc-token", "groups": "token-role",
				}},
			},
		}},
	})
	var observed scope.PrincipalScopeView
	h := stdhttpauth.Middleware(nil, runtimebundle.CandidateHTTPAuthProviders(cand), http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		observed, _ = scope.ScopeFromContext(r.Context())
	}))
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer delegated-token")
	req.Header.Set("X-AIP-Project", "forged-project")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if observed.PrincipalID.String() != "token-user" {
		t.Fatalf("principal = %+v", observed.PrincipalID)
	}
	assertScopeDimensions(t, observed, map[string]string{
		"tenant": "tenant-token", "organization": "org-token", "department": "dept-token",
		"workspace": "ws-token", "project": "team-token", "cost_center": "cc-token",
	})
	if !observed.CredentialID.Equal(scope.Known("oauth-client-1")) {
		t.Errorf("credential = %+v", observed.CredentialID)
	}
	if want := []string{"token-role"}; len(observed.Roles) != 1 || observed.Roles[0] != want[0] {
		t.Errorf("roles = %v, want %v", observed.Roles, want)
	}
}

func assertScopeDimensions(t *testing.T, got scope.PrincipalScopeView, want map[string]string) {
	t.Helper()
	values := map[string]scope.Value{
		"tenant": got.TenantID, "organization": got.OrganizationID, "department": got.DepartmentID,
		"workspace": got.WorkspaceID, "project": got.ProjectID, "cost_center": got.CostCenterID,
	}
	for name, value := range values {
		if !value.IsKnown() || value.String() != want[name] {
			t.Errorf("%s = %+v (known=%v), want %q", name, value, value.IsKnown(), want[name])
		}
	}
}
