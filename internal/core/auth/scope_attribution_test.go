package auth

import (
	"context"
	"errors"
	"testing"

	sdkauth "github.com/aiproxer/aiproxer/pkg/aipsdk/auth"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/execview"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

func fullClaimAttribution() ClaimAttribution {
	return ClaimAttribution{
		CredentialID:   "client",
		TenantID:       "tenant",
		OrganizationID: "org",
		WorkspaceID:    "workspace",
		ProjectID:      "project",
		DepartmentID:   "dept",
		CostCenterID:   "cost_center",
		Roles:          "groups",
	}
}

func TestClaimAttribution_applyFillsUnknownDimensionsFromVettedClaims(t *testing.T) {
	t.Parallel()
	in := scope.PrincipalScopeView{
		PrincipalID: scope.Known("alice"),
		SafeClaims: map[string]string{
			"client": "client-1", "tenant": "tenant-a", "org": "org-a", "workspace": "ws-a",
			"project": "team-a", "dept": "dept-a", "cost_center": "cc-a",
			"groups": "reader, writer ,reader",
		},
	}
	got := fullClaimAttribution().Apply(in)
	for _, tc := range []struct {
		name string
		got  scope.Value
		want string
	}{
		{"credential", got.CredentialID, "client-1"},
		{"tenant", got.TenantID, "tenant-a"},
		{"organization", got.OrganizationID, "org-a"},
		{"workspace", got.WorkspaceID, "ws-a"},
		{"project", got.ProjectID, "team-a"},
		{"department", got.DepartmentID, "dept-a"},
		{"cost_center", got.CostCenterID, "cc-a"},
	} {
		if !tc.got.Equal(scope.Known(tc.want)) {
			t.Errorf("%s = %+v, want %q", tc.name, tc.got, tc.want)
		}
	}
	if want := []string{"reader", "writer"}; !equalRoles(got.Roles, want) {
		t.Errorf("roles = %v, want %v", got.Roles, want)
	}
	// The input stays untouched: Apply must not mutate the frozen source view.
	if !in.ProjectID.IsUnknown() {
		t.Errorf("Apply mutated the input project: %+v", in.ProjectID)
	}
}

func TestClaimAttribution_explicitDimensionsWin(t *testing.T) {
	t.Parallel()
	in := scope.PrincipalScopeView{
		PrincipalID: scope.Known("alice"),
		ProjectID:   scope.Known("verified-project"),
		Roles:       []string{"verified-role"},
		SafeClaims: map[string]string{
			"project": "claim-project",
			"groups":  "claim-role,verified-role",
		},
	}
	got := fullClaimAttribution().Apply(in)
	if !got.ProjectID.Equal(scope.Known("verified-project")) {
		t.Errorf("project = %+v, want the verified value", got.ProjectID)
	}
	if want := []string{"verified-role", "claim-role"}; !equalRoles(got.Roles, want) {
		t.Errorf("roles = %v, want %v", got.Roles, want)
	}
}

func TestClaimAttribution_absentOrEmptyClaimsStayUnknown(t *testing.T) {
	t.Parallel()
	got := fullClaimAttribution().Apply(scope.PrincipalScopeView{
		PrincipalID: scope.Known("alice"),
		SafeClaims:  map[string]string{"project": "   ", "groups": ""},
	})
	if !got.ProjectID.IsUnknown() || !got.TenantID.IsUnknown() || !got.CostCenterID.IsUnknown() {
		t.Fatalf("empty claims invented dimensions: %+v", got)
	}
	if len(got.Roles) != 0 {
		t.Fatalf("empty roles claim invented roles: %v", got.Roles)
	}
}

func TestClaimAttribution_zeroMappingIsANoOp(t *testing.T) {
	t.Parallel()
	in := scope.PrincipalScopeView{
		PrincipalID: scope.Known("alice"),
		SafeClaims:  map[string]string{"project": "team-a"},
	}
	if got := (ClaimAttribution{}).Apply(in); !got.ProjectID.IsUnknown() {
		t.Fatalf("zero mapping changed the scope: %+v", got)
	}
}

func TestBuildScope_appliesClaimAttributionOnLegacyPrincipal(t *testing.T) {
	t.Parallel()
	res, err := BuildScope(ScopeBuildInput{
		Decision: sdkauth.Decision{
			Outcome:        sdkauth.OutcomeAllow,
			Principal:      execview.PrincipalView{ID: "alice", Claims: map[string]string{"project": "team-a"}},
			Device:         sdkauth.DeviceIdentity{KeyID: "key-1"},
			SatisfiedLevel: sdkauth.LevelAPIKey,
		},
		ClaimAttribution: ClaimAttribution{ProjectID: "project"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Scope.ProjectID.Equal(scope.Known("team-a")) {
		t.Fatalf("project = %+v, want team-a", res.Scope.ProjectID)
	}
	if res.Principal.ID != "alice" {
		t.Fatalf("principal projection = %+v", res.Principal)
	}
}

func TestBuildScope_rejectsCredentialLikeMappedClaimValue(t *testing.T) {
	t.Parallel()
	_, err := BuildScope(ScopeBuildInput{
		Decision: sdkauth.Decision{
			Outcome:   sdkauth.OutcomeAllow,
			Principal: execview.PrincipalView{ID: "alice", Claims: map[string]string{"project": "Bearer abcdefghijklmnop"}},
		},
		ClaimAttribution: ClaimAttribution{ProjectID: "project"},
	})
	if !errors.Is(err, ErrUnsafeScope) {
		t.Fatalf("BuildScope = %v, want ErrUnsafeScope", err)
	}
}

// TestLocalNoOpAuthenticator_appliesOperatorAttribution proves the local
// single-user method can reach every scoped-limit dimension from operator config.
func TestLocalNoOpAuthenticator_appliesOperatorAttribution(t *testing.T) {
	t.Parallel()
	a := LocalNoOpAuthenticator{
		OS: fakeOSIdentity{snap: OSIdentitySnapshot{PrincipalID: "alice", DisplayName: "Alice Example"}},
		Attribution: LocalAttribution{
			TenantID: "tenant-local", OrganizationID: "org-local", WorkspaceID: "ws-local",
			ProjectID: "team-local", DepartmentID: "dept-local", CostCenterID: "cc-local",
			Roles:        []string{"owner"},
			SafeClaims:   map[string]string{"tier": "local"},
			PolicyLabels: map[string]string{"region": "eu"},
		},
	}
	d, err := a.Authenticate(context.Background(), sdkauth.InboundCallMeta{})
	if err != nil {
		t.Fatal(err)
	}
	if d.Scope == nil {
		t.Fatal("expected scope")
	}
	for _, tc := range []struct {
		name string
		got  scope.Value
		want string
	}{
		{"tenant", d.Scope.TenantID, "tenant-local"},
		{"organization", d.Scope.OrganizationID, "org-local"},
		{"workspace", d.Scope.WorkspaceID, "ws-local"},
		{"project", d.Scope.ProjectID, "team-local"},
		{"department", d.Scope.DepartmentID, "dept-local"},
		{"cost_center", d.Scope.CostCenterID, "cc-local"},
	} {
		if !tc.got.Equal(scope.Known(tc.want)) {
			t.Errorf("%s = %+v, want %q", tc.name, tc.got, tc.want)
		}
	}
	if !equalRoles(d.Scope.Roles, []string{"owner"}) {
		t.Errorf("roles = %v", d.Scope.Roles)
	}
	if d.Scope.SafeClaims["tier"] != "local" || d.Scope.PolicyLabels["region"] != "eu" {
		t.Errorf("claims/labels = %v/%v", d.Scope.SafeClaims, d.Scope.PolicyLabels)
	}
	// The OS identity stays authoritative for the principal and the default method.
	if !d.Scope.PrincipalID.Equal(scope.Known("alice")) || d.Scope.AuthMethod.String() != "local_noop" {
		t.Errorf("principal/method = %+v/%q", d.Scope.PrincipalID, d.Scope.AuthMethod)
	}
	if d.Scope.SubjectKind != scope.SubjectLocal {
		t.Errorf("subject kind = %v", d.Scope.SubjectKind)
	}
}

func TestApplyLocalAttribution_ExistingClaimsAndLabelsWin(t *testing.T) {
	t.Parallel()
	base := scope.PrincipalScopeView{
		SafeClaims:   map[string]string{"team": "base-team", "keep": "base-keep"},
		PolicyLabels: map[string]string{"env": "base-env"},
	}
	attr := LocalAttribution{
		SafeClaims:   map[string]string{"team": "attr-team", "tier": "gold"},
		PolicyLabels: map[string]string{"env": "attr-env", "region": "eu"},
	}
	got := applyLocalAttribution(base, attr)
	if got.SafeClaims["team"] != "base-team" || got.SafeClaims["keep"] != "base-keep" || got.SafeClaims["tier"] != "gold" {
		t.Fatalf("SafeClaims = %v, want existing entries kept and new entries added", got.SafeClaims)
	}
	if got.PolicyLabels["env"] != "base-env" || got.PolicyLabels["region"] != "eu" {
		t.Fatalf("PolicyLabels = %v, want existing entries kept and new entries added", got.PolicyLabels)
	}
	bare := applyLocalAttribution(scope.PrincipalScopeView{}, attr)
	if bare.SafeClaims["team"] != "attr-team" || bare.PolicyLabels["region"] != "eu" {
		t.Fatalf("nil-map base must gain attribution claims/labels: %v/%v", bare.SafeClaims, bare.PolicyLabels)
	}
}

func TestMergeAPIKeySSOScope_RemoteNilMapsFilledFromLocalAndRemoteWinsCollision(t *testing.T) {
	t.Parallel()
	local := scope.PrincipalScopeView{
		PrincipalID:  scope.Known("local-user"),
		TenantID:     scope.Known("t-local"),
		SafeClaims:   map[string]string{"team": "core"},
		PolicyLabels: map[string]string{"env": "prod"},
	}
	remote := scope.PrincipalScopeView{PrincipalID: scope.Known("remote-user")}
	merged := mergeAPIKeySSOScope(&local, &remote)
	if merged == nil {
		t.Fatal("merged scope must not be nil")
	}
	if !merged.PrincipalID.Equal(scope.Known("remote-user")) {
		t.Fatalf("remote principal must stay authoritative: %+v", merged.PrincipalID)
	}
	if !merged.TenantID.Equal(scope.Known("t-local")) {
		t.Fatalf("local tenant must fill the remote unknown: %+v", merged.TenantID)
	}
	if merged.SafeClaims["team"] != "core" || merged.PolicyLabels["env"] != "prod" {
		t.Fatalf("local claims/labels must fill nil remote maps: %v/%v", merged.SafeClaims, merged.PolicyLabels)
	}
	remote.SafeClaims = map[string]string{"team": "remote-team"}
	merged = mergeAPIKeySSOScope(&local, &remote)
	if merged.SafeClaims["team"] != "remote-team" {
		t.Fatalf("remote claim must win collision: %v", merged.SafeClaims)
	}
}
