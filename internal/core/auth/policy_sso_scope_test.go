package auth

import (
	"context"
	"testing"

	sdkauth "github.com/aiproxer/aiproxer/pkg/aipsdk/auth"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/execview"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

// TestPolicyAuthenticator_apiKeySSO_remoteWithoutScopeKeepsLocalAttribution proves the
// api_key_sso composition never loses the operator-configured key attribution just
// because the delegated SSO decider returned an identity without its own scope.
// The remote principal stays authoritative; the local key's trusted dimensions fill in.
func TestPolicyAuthenticator_apiKeySSO_remoteWithoutScopeKeepsLocalAttribution(t *testing.T) {
	t.Parallel()
	a, err := NewLocalAPIKeyAuthenticator([]LocalAPIKeyRecord{{
		KeyID: "key-a", PrincipalID: "alice", Key: "test-local-api-key-16",
		Attribution: LocalAttribution{
			TenantID: "tenant-a", OrganizationID: "org-a", DepartmentID: "dept-a",
			WorkspaceID: "ws-a", ProjectID: "team-a", CostCenterID: "cc-a",
			Roles: []string{"key-role"},
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	p := PolicyAuthenticator{
		Handler:  sdkauth.HandlerRemote,
		Required: sdkauth.LevelAPIKeySSO,
		APIKey:   a,
		Remote: remoteDecisionStub{decision: sdkauth.Decision{
			Outcome:        sdkauth.OutcomeAllow,
			Principal:      execview.PrincipalView{ID: "ssouser", Roles: []string{"sso-role"}},
			SatisfiedLevel: sdkauth.LevelAPIKeySSO,
		}},
	}
	d, err := p.Authenticate(context.Background(), sdkauth.InboundCallMeta{AuthorizationBearer: "test-local-api-key-16"})
	if err != nil {
		t.Fatal(err)
	}
	if d.Outcome != sdkauth.OutcomeAllow {
		t.Fatalf("outcome = %v, want allow", d.Outcome)
	}
	if d.Principal.ID != "ssouser" {
		t.Fatalf("principal = %q, want the remote SSO identity", d.Principal.ID)
	}
	if d.Scope == nil {
		t.Fatal("the merged api_key_sso decision lost the local key scope")
	}
	for _, tc := range []struct {
		name string
		got  scope.Value
		want string
	}{
		{"tenant", d.Scope.TenantID, "tenant-a"},
		{"organization", d.Scope.OrganizationID, "org-a"},
		{"department", d.Scope.DepartmentID, "dept-a"},
		{"workspace", d.Scope.WorkspaceID, "ws-a"},
		{"project", d.Scope.ProjectID, "team-a"},
		{"cost_center", d.Scope.CostCenterID, "cc-a"},
	} {
		if !tc.got.Equal(scope.Known(tc.want)) {
			t.Errorf("%s = %+v, want %q", tc.name, tc.got, tc.want)
		}
	}
	if d.Scope.AuthMethod.String() != "api_key_sso" {
		t.Errorf("auth_method = %q, want api_key_sso", d.Scope.AuthMethod)
	}
	if want := []string{"sso-role", "key-role"}; !equalRoles(d.Scope.Roles, want) {
		t.Errorf("roles = %v, want %v", d.Scope.Roles, want)
	}
}

// TestPolicyAuthenticator_apiKeySSO_remoteScopeWinsPerDimension proves a delegated
// scope is authoritative for every dimension it knows, while the local key fills the
// dimensions the remote left unknown.
func TestPolicyAuthenticator_apiKeySSO_remoteScopeWinsPerDimension(t *testing.T) {
	t.Parallel()
	a, err := NewLocalAPIKeyAuthenticator([]LocalAPIKeyRecord{{
		KeyID: "key-a", PrincipalID: "alice", Key: "test-local-api-key-16",
		Attribution: LocalAttribution{TenantID: "tenant-local", ProjectID: "team-local"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	remoteScope := &scope.PrincipalScopeView{
		SubjectKind: scope.SubjectHuman,
		PrincipalID: scope.Known("ssouser"),
		AuthMethod:  scope.Known("oidc"),
		TenantID:    scope.Known("tenant-remote"),
		ProjectID:   scope.Unknown(),
		Roles:       []string{"sso-role"},
	}
	p := PolicyAuthenticator{
		Handler:  sdkauth.HandlerRemote,
		Required: sdkauth.LevelAPIKeySSO,
		APIKey:   a,
		Remote: remoteDecisionStub{decision: sdkauth.Decision{
			Outcome:        sdkauth.OutcomeAllow,
			Principal:      execview.PrincipalView{ID: "ssouser"},
			SatisfiedLevel: sdkauth.LevelAPIKeySSO,
			Scope:          remoteScope,
		}},
	}
	d, err := p.Authenticate(context.Background(), sdkauth.InboundCallMeta{AuthorizationBearer: "test-local-api-key-16"})
	if err != nil {
		t.Fatal(err)
	}
	if d.Scope == nil {
		t.Fatal("merged scope missing")
	}
	if !d.Scope.TenantID.Equal(scope.Known("tenant-remote")) {
		t.Errorf("tenant = %+v, want the remote tenant", d.Scope.TenantID)
	}
	if !d.Scope.ProjectID.Equal(scope.Known("team-local")) {
		t.Errorf("project = %+v, want the local project for the unknown remote dimension", d.Scope.ProjectID)
	}
	if d.Scope.AuthMethod.String() != "oidc" {
		t.Errorf("auth_method = %q, want the remote method", d.Scope.AuthMethod)
	}
}

// TestPolicyAuthenticator_apiKeySSO_remoteScopeWithoutPrincipalKeepsRemoteIdentity
// proves the local key principal can never stand in for the SSO identity when the
// delegated scope omitted its principal.
func TestPolicyAuthenticator_apiKeySSO_remoteScopeWithoutPrincipalKeepsRemoteIdentity(t *testing.T) {
	t.Parallel()
	a, err := NewLocalAPIKeyAuthenticator([]LocalAPIKeyRecord{{
		KeyID: "key-a", PrincipalID: "key-principal", Key: "test-local-api-key-16",
		Attribution: LocalAttribution{ProjectID: "team-a"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	p := PolicyAuthenticator{
		Handler:  sdkauth.HandlerRemote,
		Required: sdkauth.LevelAPIKeySSO,
		APIKey:   a,
		Remote: remoteDecisionStub{decision: sdkauth.Decision{
			Outcome:   sdkauth.OutcomeAllow,
			Principal: execview.PrincipalView{ID: "sso-user"},
			Scope:     &scope.PrincipalScopeView{TenantID: scope.Known("tenant-sso")},
		}},
	}
	d, err := p.Authenticate(context.Background(), sdkauth.InboundCallMeta{AuthorizationBearer: "test-local-api-key-16"})
	if err != nil {
		t.Fatal(err)
	}
	if d.Scope == nil {
		t.Fatal("merged scope missing")
	}
	if !d.Scope.PrincipalID.Equal(scope.Known("sso-user")) {
		t.Fatalf("principal = %+v, want the SSO identity", d.Scope.PrincipalID)
	}
	if !d.Scope.ProjectID.Equal(scope.Known("team-a")) {
		t.Fatalf("project = %+v, want the local key attribution", d.Scope.ProjectID)
	}
}

func equalRoles(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}
