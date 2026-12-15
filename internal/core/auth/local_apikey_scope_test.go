package auth

import (
	"context"
	"strings"
	"testing"

	sdkauth "github.com/aiproxer/aiproxer/pkg/aipsdk/auth"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

// TestLocalAPIKeyAuthenticator_validBearerBuildsScope proves a matched local API key
// populates the authoritative scope from validated attribution (requirement 1.4, 2.5, 3.1).
func TestLocalAPIKeyAuthenticator_validBearerBuildsScope(t *testing.T) {
	t.Parallel()
	secret := "my-api-key-value-16"
	a, err := NewLocalAPIKeyAuthenticator([]LocalAPIKeyRecord{
		{
			KeyID:       "app1",
			PrincipalID: "svc-1",
			Key:         secret,
			Attribution: LocalAttribution{
				DisplayName:  "Service One",
				TenantID:     "t1",
				Roles:        []string{"reader"},
				SafeClaims:   map[string]string{"team": "core"},
				PolicyLabels: map[string]string{"env": "prod"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	d, err := a.Authenticate(context.Background(), sdkauth.InboundCallMeta{
		AuthorizationBearer: "Bearer " + secret,
	})
	if err != nil {
		t.Fatal(err)
	}
	if d.Outcome != sdkauth.OutcomeAllow {
		t.Fatalf("Outcome: got %v", d.Outcome)
	}
	if d.Scope == nil {
		t.Fatal("expected scope on local api key allow decision")
	}
	if d.Scope.SubjectKind != scope.SubjectService {
		t.Fatalf("SubjectKind: got %v want service", d.Scope.SubjectKind)
	}
	if !d.Scope.PrincipalID.Equal(scope.Known("svc-1")) {
		t.Fatalf("PrincipalID: %+v", d.Scope.PrincipalID)
	}
	if !d.Scope.CredentialID.Equal(scope.Known("app1")) {
		t.Fatalf("CredentialID: %+v", d.Scope.CredentialID)
	}
	if d.Scope.AuthMethod.String() != "local_api_key" {
		t.Fatalf("AuthMethod: got %q", d.Scope.AuthMethod)
	}
	if d.Scope.DisplayName.String() != "Service One" {
		t.Fatalf("DisplayName: got %q", d.Scope.DisplayName)
	}
	if !d.Scope.TenantID.Equal(scope.Known("t1")) {
		t.Fatalf("TenantID: %+v", d.Scope.TenantID)
	}
	if len(d.Scope.Roles) != 1 || d.Scope.Roles[0] != "reader" {
		t.Fatalf("Roles: %+v", d.Scope.Roles)
	}
	if d.Scope.SafeClaims["team"] != "core" {
		t.Fatalf("SafeClaims: %+v", d.Scope.SafeClaims)
	}
	if d.Scope.PolicyLabels["env"] != "prod" {
		t.Fatalf("PolicyLabels: %+v", d.Scope.PolicyLabels)
	}
	// Missing optional org fields remain unknown (requirement 3.5).
	if !d.Scope.ProjectID.IsUnknown() || !d.Scope.DepartmentID.IsUnknown() || !d.Scope.CostCenterID.IsUnknown() {
		t.Fatal("optional org fields must remain unknown when not configured")
	}
}

// TestLocalAPIKeyAuthenticator_scopeOmitsRawKey proves raw key material never enters the
// scope snapshot (requirement 2.6, 5.2).
func TestLocalAPIKeyAuthenticator_scopeOmitsRawKey(t *testing.T) {
	t.Parallel()
	secret := "my-api-key-value-16"
	a, err := NewLocalAPIKeyAuthenticator([]LocalAPIKeyRecord{
		{KeyID: "app1", PrincipalID: "svc-1", Key: secret},
	})
	if err != nil {
		t.Fatal(err)
	}
	d, err := a.Authenticate(context.Background(), sdkauth.InboundCallMeta{
		AuthorizationBearer: "Bearer " + secret,
	})
	if err != nil {
		t.Fatal(err)
	}
	if d.Scope == nil {
		t.Fatal("expected scope")
	}
	blob := strings.Join([]string{
		d.Scope.PrincipalID.String(), d.Scope.CredentialID.String(),
		d.Scope.AuthMethod.String(), d.Scope.DisplayName.String(),
	}, " ")
	if strings.Contains(blob, secret) {
		t.Fatalf("scope leaked raw key material: %q", blob)
	}
}

func scopeVerifierFixtureKeys(t *testing.T) *LocalAPIKeyAuthenticator {
	t.Helper()
	keys, err := NewLocalAPIKeyAuthenticator([]LocalAPIKeyRecord{
		{
			KeyID:       "app1",
			PrincipalID: "svc-1",
			Key:         "scope-verifier-key-one",
			Attribution: LocalAttribution{
				TenantID:       "t1",
				OrganizationID: "org1",
				WorkspaceID:    "ws1",
				ProjectID:      "p1",
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

func exactScopeTarget() scope.PrincipalScopeView {
	return scope.PrincipalScopeView{
		TenantID:       scope.Known("t1"),
		OrganizationID: scope.Known("org1"),
		WorkspaceID:    scope.Known("ws1"),
		ProjectID:      scope.Known("p1"),
		PrincipalID:    scope.Known("svc-1"),
	}
}

func TestPolicyAuthenticator_LocalScopeVerifierOnlyForBuiltInLocalKeyAuthority(t *testing.T) {
	t.Parallel()
	keys := scopeVerifierFixtureKeys(t)
	var nilPolicy *PolicyAuthenticator
	for name, tc := range map[string]struct {
		policy *PolicyAuthenticator
		want   bool
	}{
		"nil policy":               {policy: nilPolicy},
		"remote handler":           {policy: &PolicyAuthenticator{Handler: sdkauth.HandlerRemote, Required: sdkauth.LevelAPIKey, APIKey: keys}},
		"sso level":                {policy: &PolicyAuthenticator{Handler: sdkauth.HandlerLocalAPIKey, Required: sdkauth.LevelAPIKeySSO, APIKey: keys}},
		"none level":               {policy: &PolicyAuthenticator{Handler: sdkauth.HandlerLocalAPIKey, Required: sdkauth.LevelNone, APIKey: keys}},
		"custom authenticator":     {policy: &PolicyAuthenticator{Handler: sdkauth.HandlerLocalAPIKey, Required: sdkauth.LevelAPIKey, APIKey: LocalNoOpAuthenticator{}}},
		"typed nil local keys":     {policy: &PolicyAuthenticator{Handler: sdkauth.HandlerLocalAPIKey, Required: sdkauth.LevelAPIKey, APIKey: (*LocalAPIKeyAuthenticator)(nil)}},
		"missing local keys":       {policy: &PolicyAuthenticator{Handler: sdkauth.HandlerLocalAPIKey, Required: sdkauth.LevelAPIKey}},
		"built-in local key level": {policy: &PolicyAuthenticator{Handler: sdkauth.HandlerLocalAPIKey, Required: sdkauth.LevelAPIKey, APIKey: keys}, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			verifier := tc.policy.LocalScopeVerifier(ClaimAttribution{})
			if (verifier != nil) != tc.want {
				t.Fatalf("verifier exposed=%v want %v", verifier != nil, tc.want)
			}
		})
	}
}

func TestLocalScopeVerifier_ExactScopeOnly(t *testing.T) {
	t.Parallel()
	policy := &PolicyAuthenticator{Handler: sdkauth.HandlerLocalAPIKey, Required: sdkauth.LevelAPIKey, APIKey: scopeVerifierFixtureKeys(t)}
	verifier := policy.LocalScopeVerifier(ClaimAttribution{})
	if verifier == nil {
		t.Fatal("built-in local key authority must expose a verifier")
	}
	got, ok := verifier(exactScopeTarget())
	if !ok {
		t.Fatal("exact scope target refused")
	}
	if !got.TenantID.Equal(scope.Known("t1")) || !got.PrincipalID.Equal(scope.Known("svc-1")) {
		t.Fatalf("verified scope = %+v, want t1/svc-1", got)
	}
	for name, edit := range map[string]func(*scope.PrincipalScopeView){
		"tenant mismatch":       func(s *scope.PrincipalScopeView) { s.TenantID = scope.Known("other") },
		"organization mismatch": func(s *scope.PrincipalScopeView) { s.OrganizationID = scope.Known("other") },
		"workspace mismatch":    func(s *scope.PrincipalScopeView) { s.WorkspaceID = scope.Known("other") },
		"project mismatch":      func(s *scope.PrincipalScopeView) { s.ProjectID = scope.Known("other") },
		"principal mismatch":    func(s *scope.PrincipalScopeView) { s.PrincipalID = scope.Known("svc-2") },
		"tenant unknown":        func(s *scope.PrincipalScopeView) { s.TenantID = scope.Unknown() },
		"principal unknown":     func(s *scope.PrincipalScopeView) { s.PrincipalID = scope.Unknown() },
		"principal empty":       func(s *scope.PrincipalScopeView) { s.PrincipalID = scope.Known("") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			target := exactScopeTarget()
			edit(&target)
			if scope, ok := verifier(target); ok {
				t.Fatalf("mismatched target verified: %+v", scope)
			}
		})
	}
	var nilKeys *LocalAPIKeyAuthenticator
	if _, ok := nilKeys.verifyScope(exactScopeTarget(), ClaimAttribution{}); ok {
		t.Fatal("nil local keys must not verify any scope")
	}
}

func TestLocalScopeVerifier_AmbiguousRecordsFailClosed(t *testing.T) {
	t.Parallel()
	keys, err := NewLocalAPIKeyAuthenticator([]LocalAPIKeyRecord{
		{KeyID: "app1", PrincipalID: "svc-1", Key: "scope-verifier-key-one", Attribution: LocalAttribution{TenantID: "t1"}},
		{KeyID: "app2", PrincipalID: "svc-1", Key: "scope-verifier-key-two", Attribution: LocalAttribution{TenantID: "t1"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	policy := &PolicyAuthenticator{Handler: sdkauth.HandlerLocalAPIKey, Required: sdkauth.LevelAPIKey, APIKey: keys}
	verifier := policy.LocalScopeVerifier(ClaimAttribution{})
	if verifier == nil {
		t.Fatal("verifier must be exposed for ambiguity to fail closed")
	}
	target := scope.PrincipalScopeView{TenantID: scope.Known("t1"), PrincipalID: scope.Known("svc-1")}
	if scope, ok := verifier(target); ok {
		t.Fatalf("ambiguous duplicate records verified: %+v", scope)
	}
}

// TestLocalAPIKeyAuthenticator_deniedHasNoScope proves a denied local api key attempt never
// carries a successful lifecycle scope (requirement 1.6).
func TestLocalAPIKeyAuthenticator_deniedHasNoScope(t *testing.T) {
	t.Parallel()
	a, err := NewLocalAPIKeyAuthenticator([]LocalAPIKeyRecord{
		{KeyID: "app1", PrincipalID: "svc-1", Key: "my-api-key-value-16"},
	})
	if err != nil {
		t.Fatal(err)
	}
	d, err := a.Authenticate(context.Background(), sdkauth.InboundCallMeta{
		AuthorizationBearer: "Bearer wrong",
	})
	if err != nil {
		t.Fatal(err)
	}
	if d.Outcome != sdkauth.OutcomeDeny {
		t.Fatalf("Outcome: got %v", d.Outcome)
	}
	if d.Scope != nil {
		t.Fatalf("denied decision must not carry scope, got %+v", d.Scope)
	}
}
