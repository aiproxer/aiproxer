package auth

import (
	"slices"
	"testing"

	sdkauth "github.com/aiproxer/aiproxer/pkg/aipsdk/auth"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

const (
	managementAdminSecret   = "fixture-management-admin-key"
	managementPlainSecret   = "fixture-management-plain-key"
	managementClaimSecret   = "fixture-management-claim-key"
	managementForeignSecret = "fixture-management-foreign-key"
	managementAliceSecret   = "fixture-management-alice-key"
)

func managementGrantKeys(t *testing.T) *LocalAPIKeyAuthenticator {
	t.Helper()
	keys, err := NewLocalAPIKeyAuthenticator([]LocalAPIKeyRecord{
		{KeyID: "admin", PrincipalID: "svc-a", Key: managementAdminSecret, Attribution: LocalAttribution{TenantID: "tenant-a", Roles: []string{"tenant_admin", "tenant_admin"}}},
		{KeyID: "plain", PrincipalID: "svc-a", Key: managementPlainSecret, Attribution: LocalAttribution{TenantID: "tenant-a", Roles: []string{"reader"}}},
		{KeyID: "claim", PrincipalID: "alice", Key: managementClaimSecret, Attribution: LocalAttribution{TenantID: "tenant-a", SafeClaims: map[string]string{"roles": "tenant_admin"}}},
		{KeyID: "foreign", PrincipalID: "svc-b", Key: managementForeignSecret, Attribution: LocalAttribution{TenantID: "tenant-b", Roles: []string{"tenant_admin"}}},
		{KeyID: "alice", PrincipalID: "alice", Key: managementAliceSecret, Attribution: LocalAttribution{TenantID: "tenant-a", Roles: []string{"tenant_admin"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

func managementScope(tenant, principal, credential string) scope.PrincipalScopeView {
	return scope.PrincipalScopeView{
		Origin: scope.OriginClient, TenantID: scope.Known(tenant), PrincipalID: scope.Known(principal), CredentialID: scope.Known(credential),
	}
}

func managementMeta(secret string) sdkauth.InboundCallMeta {
	return sdkauth.InboundCallMeta{AuthorizationBearer: secret}
}

func TestResolveManagementGrantLocalKeyIsExactTenantPrincipalKey(t *testing.T) {
	t.Parallel()
	policy := &PolicyAuthenticator{Handler: sdkauth.HandlerLocalAPIKey, Required: sdkauth.LevelAPIKey, APIKey: managementGrantKeys(t)}
	req := ManagementGrantRequest{Scope: managementScope("tenant-a", "svc-a", "admin"), PrincipalID: "svc-a", Satisfied: sdkauth.LevelAPIKey}
	grant, ok := policy.ResolveManagementGrant(t.Context(), managementMeta(managementAdminSecret), req)
	if !ok {
		t.Fatal("exact local key grant refused")
	}
	if grant.TenantID != "tenant-a" || grant.PrincipalID != "svc-a" {
		t.Fatalf("grant = %+v", grant)
	}
	count := 0
	for _, role := range grant.Roles {
		if role == "tenant_admin" {
			count++
		}
	}
	if count != 1 || len(grant.Roles) != 1 {
		t.Fatalf("roles = %v, want one tenant_admin", grant.Roles)
	}
	for name, tc := range map[string]struct {
		edit   func(*ManagementGrantRequest)
		secret string
	}{
		"tenant":           {edit: func(r *ManagementGrantRequest) { r.Scope.TenantID = scope.Known("tenant-b") }},
		"principal":        {edit: func(r *ManagementGrantRequest) { r.PrincipalID = "svc-b" }},
		"scope-princ":      {edit: func(r *ManagementGrantRequest) { r.Scope.PrincipalID = scope.Known("svc-b") }},
		"scope-cred":       {edit: func(r *ManagementGrantRequest) { r.Scope.CredentialID = scope.Known("plain") }},
		"presented-secret": {secret: managementPlainSecret},
		"presented-alice-secret": {
			edit:   func(r *ManagementGrantRequest) { r.Scope.CredentialID = scope.Known("alice") },
			secret: managementAliceSecret,
		},
		"foreign-secret": {secret: managementForeignSecret},
		"missing-secret": {secret: ""},
		"origin":         {edit: func(r *ManagementGrantRequest) { r.Scope.Origin = scope.OriginInternal }},
		"level":          {edit: func(r *ManagementGrantRequest) { r.Satisfied = sdkauth.LevelNone }},
		"unknown":        {edit: func(r *ManagementGrantRequest) { r.Scope.TenantID = scope.Unknown() }},
		"empty-tenant":   {edit: func(r *ManagementGrantRequest) { r.Scope.TenantID = scope.Known("") }},
		"empty-princ":    {edit: func(r *ManagementGrantRequest) { r.PrincipalID = "" }},
		"scope-mismatch": {edit: func(r *ManagementGrantRequest) { r.Scope.PrincipalID = scope.Known("other") }},
		"padded-tenant":  {edit: func(r *ManagementGrantRequest) { r.Scope.TenantID = scope.Known(" tenant-a ") }},
		"padded-princ":   {edit: func(r *ManagementGrantRequest) { r.PrincipalID = " svc-a " }},
	} {
		t.Run(name, func(t *testing.T) {
			changed := req
			if tc.edit != nil {
				tc.edit(&changed)
			}
			secret := tc.secret
			if secret == "" && name != "missing-secret" {
				secret = managementAdminSecret
			}
			if grant, ok := policy.ResolveManagementGrant(t.Context(), managementMeta(secret), changed); ok {
				t.Fatalf("mismatched request granted: %+v", grant)
			}
		})
	}
}

func TestResolveManagementGrantCompositeBindsTenantAndKeyNotClaimedRoles(t *testing.T) {
	t.Parallel()
	keys := managementGrantKeys(t)
	remote := remoteDecisionStub{decision: sdkauth.Decision{Outcome: sdkauth.OutcomeAllow}}
	for _, handler := range []sdkauth.HandlerKind{sdkauth.HandlerLocalAPIKey, sdkauth.HandlerRemote} {
		t.Run(string(handler), func(t *testing.T) {
			policy := &PolicyAuthenticator{Handler: handler, Required: sdkauth.LevelAPIKeySSO, APIKey: keys, Remote: remote}
			req := ManagementGrantRequest{Scope: managementScope("tenant-a", "alice", "claim"), PrincipalID: "alice", Satisfied: sdkauth.LevelAPIKeySSO}
			// A role that only exists as a projected claim must never become a grant role.
			req.Scope.Roles = []string{"tenant_admin"}
			grant, ok := policy.ResolveManagementGrant(t.Context(), managementMeta(managementClaimSecret), req)
			if !ok {
				t.Fatal("verified composite credential refused")
			}
			if grant.TenantID != "tenant-a" || grant.PrincipalID != "alice" {
				t.Fatalf("grant = %+v", grant)
			}
			if slices.Contains(grant.Roles, "tenant_admin") {
				t.Fatalf("claim-projected role became credential provenance: %v", grant.Roles)
			}
			// A record whose principal is the acting SSO subject carries its explicit roles.
			exact := ManagementGrantRequest{Scope: managementScope("tenant-a", "alice", "alice"), PrincipalID: "alice", Satisfied: sdkauth.LevelAPIKeySSO}
			if grant, ok := policy.ResolveManagementGrant(t.Context(), managementMeta(managementAliceSecret), exact); !ok || !slices.Contains(grant.Roles, "tenant_admin") {
				t.Fatalf("principal-bound record grant = %+v ok=%v", grant, ok)
			}
			for name, tc := range map[string]struct {
				edit   func(*ManagementGrantRequest)
				secret string
			}{
				"foreign tenant":      {edit: func(r *ManagementGrantRequest) { r.Scope.TenantID = scope.Known("tenant-b") }},
				"foreign secret":      {secret: managementForeignSecret},
				"missing secret":      {secret: ""},
				"not composite level": {edit: func(r *ManagementGrantRequest) { r.Satisfied = sdkauth.LevelAPIKey }},
				"internal origin":     {edit: func(r *ManagementGrantRequest) { r.Scope.Origin = scope.OriginInternal }},
				"scope principal":     {edit: func(r *ManagementGrantRequest) { r.Scope.PrincipalID = scope.Known("bob") }},
				"padded tenant":       {edit: func(r *ManagementGrantRequest) { r.Scope.TenantID = scope.Known(" tenant-a ") }},
				"padded principal":    {edit: func(r *ManagementGrantRequest) { r.PrincipalID = " alice " }},
			} {
				t.Run(name, func(t *testing.T) {
					changed := req
					if tc.edit != nil {
						tc.edit(&changed)
					}
					secret := tc.secret
					if secret == "" && name != "missing secret" {
						secret = managementClaimSecret
					}
					if grant, ok := policy.ResolveManagementGrant(t.Context(), managementMeta(secret), changed); ok {
						t.Fatalf("mismatched composite request granted: %+v", grant)
					}
				})
			}
		})
	}
	if grant, ok := (&PolicyAuthenticator{Handler: sdkauth.HandlerLocalAPIKey, Required: sdkauth.LevelAPIKeySSO, APIKey: keys}).ResolveManagementGrant(
		t.Context(), managementMeta(managementClaimSecret),
		ManagementGrantRequest{Scope: managementScope("tenant-a", "alice", "claim"), PrincipalID: "alice", Satisfied: sdkauth.LevelAPIKeySSO},
	); ok {
		t.Fatalf("composite without a remote authority granted: %+v", grant)
	}
	// api_key_sso always requires the local leg: a remote handler at the SSO
	// level without a local authenticator fails closed here just as it does
	// for inference (policy.go authenticateAPIKeySSO misconfiguration).
	if grant, ok := (&PolicyAuthenticator{Handler: sdkauth.HandlerRemote, Required: sdkauth.LevelAPIKeySSO, Remote: remote}).ResolveManagementGrant(
		t.Context(), managementMeta(managementClaimSecret),
		ManagementGrantRequest{Scope: managementScope("tenant-a", "alice", "claim"), PrincipalID: "alice", Satisfied: sdkauth.LevelAPIKeySSO},
	); ok {
		t.Fatalf("remote-only SSO without a local key anchor granted: %+v", grant)
	}
}

func TestResolveManagementGrantRemoteUsesOnlyVerifiedRemoteScope(t *testing.T) {
	t.Parallel()
	policy := &PolicyAuthenticator{Handler: sdkauth.HandlerRemote, Required: sdkauth.LevelAPIKey, Remote: remoteDecisionStub{}}
	req := ManagementGrantRequest{Scope: managementScope("tenant-a", "bob", "oidc-cred"), PrincipalID: "bob", Satisfied: sdkauth.LevelAPIKey}
	req.Scope.Roles = []string{"tenant_admin"}
	grant, ok := policy.ResolveManagementGrant(t.Context(), sdkauth.InboundCallMeta{}, req)
	if !ok || grant.TenantID != "tenant-a" || grant.PrincipalID != "bob" {
		t.Fatalf("remote grant = %+v ok=%v", grant, ok)
	}
	if len(grant.Roles) != 0 {
		t.Fatalf("remote scope roles became provenance: %v", grant.Roles)
	}
	for name, edit := range map[string]func(*ManagementGrantRequest){
		"internal":          func(r *ManagementGrantRequest) { r.Scope.Origin = scope.OriginInternal },
		"unknown-ten":       func(r *ManagementGrantRequest) { r.Scope.TenantID = scope.Unknown() },
		"empty-ten":         func(r *ManagementGrantRequest) { r.Scope.TenantID = scope.Known("") },
		"empty-princ":       func(r *ManagementGrantRequest) { r.PrincipalID = "" },
		"scope-princ":       func(r *ManagementGrantRequest) { r.Scope.PrincipalID = scope.Known("other") },
		"padded-tenant":     func(r *ManagementGrantRequest) { r.Scope.TenantID = scope.Known(" tenant-a ") },
		"padded-princ":      func(r *ManagementGrantRequest) { r.PrincipalID = " bob " },
		"padded-credential": func(r *ManagementGrantRequest) { r.Scope.CredentialID = scope.Known(" oidc-cred ") },
		"satisfied-none":    func(r *ManagementGrantRequest) { r.Satisfied = sdkauth.LevelNone },
		"satisfied-empty":   func(r *ManagementGrantRequest) { r.Satisfied = "" },
	} {
		t.Run(name, func(t *testing.T) {
			changed := req
			edit(&changed)
			if grant, ok := policy.ResolveManagementGrant(t.Context(), sdkauth.InboundCallMeta{}, changed); ok {
				t.Fatalf("mismatched remote request granted: %+v", grant)
			}
		})
	}
	noRemote := &PolicyAuthenticator{Handler: sdkauth.HandlerRemote, Required: sdkauth.LevelAPIKey}
	if grant, ok := noRemote.ResolveManagementGrant(t.Context(), sdkauth.InboundCallMeta{}, req); ok {
		t.Fatalf("remote authority without a decider granted: %+v", grant)
	}
}

func TestResolveManagementGrantRemoteLevelGate(t *testing.T) {
	t.Parallel()
	req := ManagementGrantRequest{Scope: managementScope("tenant-a", "bob", "oidc-cred"), PrincipalID: "bob", Satisfied: sdkauth.LevelAPIKey}
	for name, tc := range map[string]struct {
		required, satisfied sdkauth.RequiredLevel
		want                bool
	}{
		"unknown required":                 {sdkauth.RequiredLevel("future"), sdkauth.LevelAPIKeySSO, false},
		"unknown satisfied":                {sdkauth.LevelAPIKey, sdkauth.RequiredLevel("future"), false},
		"legacy external unreported level": {sdkauth.LevelNone, "", true},
		"stronger satisfied":               {sdkauth.LevelAPIKey, sdkauth.LevelAPIKeySSO, true},
	} {
		t.Run(name, func(t *testing.T) {
			policy := &PolicyAuthenticator{Handler: sdkauth.HandlerRemote, Required: tc.required, Remote: remoteDecisionStub{}}
			changed := req
			changed.Satisfied = tc.satisfied
			grant, ok := policy.ResolveManagementGrant(t.Context(), sdkauth.InboundCallMeta{}, changed)
			if ok != tc.want {
				t.Fatalf("required=%q satisfied=%q: ok=%v grant=%+v, want ok=%v", tc.required, tc.satisfied, ok, grant, tc.want)
			}
			if tc.want && len(grant.Roles) != 0 {
				t.Fatalf("remote grant roles = %v, want none", grant.Roles)
			}
		})
	}
}

func TestResolveManagementGrantUnsupportedAuthorities(t *testing.T) {
	t.Parallel()
	noop := &PolicyAuthenticator{Handler: sdkauth.HandlerLocalNoop, Required: sdkauth.LevelNone, Noop: LocalNoOpAuthenticator{Attribution: LocalAttribution{TenantID: "tenant-a", Roles: []string{"tenant_admin"}}}}
	custom := &PolicyAuthenticator{Handler: sdkauth.HandlerLocalAPIKey, Required: sdkauth.LevelAPIKey, APIKey: LocalNoOpAuthenticator{}}
	unknown := &PolicyAuthenticator{Handler: sdkauth.HandlerKind("future"), Required: sdkauth.LevelAPIKey}
	req := ManagementGrantRequest{Scope: managementScope("tenant-a", "alice", "admin"), PrincipalID: "alice", Satisfied: sdkauth.LevelAPIKey}
	for name, p := range map[string]*PolicyAuthenticator{"local noop": noop, "custom local": custom, "unknown handler": unknown, "nil": nil} {
		t.Run(name, func(t *testing.T) {
			if grant, ok := p.ResolveManagementGrant(t.Context(), managementMeta(managementAdminSecret), req); ok {
				t.Fatalf("unsupported authority granted: %+v", grant)
			}
		})
	}
	keys := managementGrantKeys(t)
	for name, p := range map[string]*PolicyAuthenticator{
		"composite local noop":     {Handler: sdkauth.HandlerLocalNoop, Required: sdkauth.LevelAPIKeySSO, APIKey: keys, Remote: remoteDecisionStub{}},
		"composite future handler": {Handler: sdkauth.HandlerKind("future"), Required: sdkauth.LevelAPIKeySSO, APIKey: keys, Remote: remoteDecisionStub{}},
	} {
		t.Run(name, func(t *testing.T) {
			reqSSO := ManagementGrantRequest{Scope: managementScope("tenant-a", "alice", "claim"), PrincipalID: "alice", Satisfied: sdkauth.LevelAPIKeySSO}
			if grant, ok := p.ResolveManagementGrant(t.Context(), managementMeta(managementClaimSecret), reqSSO); ok {
				t.Fatalf("unsupported composite authority granted: %+v", grant)
			}
		})
	}
}

func TestResolveManagementGrantVerifiesPresentedLocalCredential(t *testing.T) {
	policy := &PolicyAuthenticator{
		Handler: sdkauth.HandlerLocalAPIKey, Required: sdkauth.LevelAPIKeySSO,
		APIKey: managementGrantKeys(t), Remote: remoteDecisionStub{},
	}
	for _, tc := range []struct {
		name, secret, remoteCredential string
		wantGrant, wantRole            bool
	}{
		{"unpresented admin record", managementPlainSecret, "alice", true, false},
		{"independent remote credential", managementAliceSecret, "oidc-device", true, true},
		{"foreign local record", managementForeignSecret, "alice", false, false},
		{"missing local credential", "", "alice", false, false},
		{"invalid local credential", "unknown-management-key", "alice", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := ManagementGrantRequest{
				Scope:       managementScope("tenant-a", "alice", tc.remoteCredential),
				PrincipalID: "alice", Satisfied: sdkauth.LevelAPIKeySSO,
			}
			grant, ok := policy.ResolveManagementGrant(t.Context(), managementMeta(tc.secret), req)
			if ok != tc.wantGrant {
				t.Fatalf("grant = %+v, ok=%v; want grant=%v tenant_admin=%v", grant, ok, tc.wantGrant, tc.wantRole)
			}
			if ok && (grant.TenantID != "tenant-a" || grant.PrincipalID != "alice" || slices.Contains(grant.Roles, "tenant_admin") != tc.wantRole) {
				t.Fatalf("grant = %+v; want tenant-a/alice tenant_admin=%v", grant, tc.wantRole)
			}
		})
	}
}

func TestResolveManagementGrantRolesDoNotAliasRecordState(t *testing.T) {
	policy := &PolicyAuthenticator{Handler: sdkauth.HandlerLocalAPIKey, Required: sdkauth.LevelAPIKey, APIKey: managementGrantKeys(t)}
	req := ManagementGrantRequest{Scope: managementScope("tenant-a", "svc-a", "admin"), PrincipalID: "svc-a", Satisfied: sdkauth.LevelAPIKey}
	first, ok := policy.ResolveManagementGrant(t.Context(), managementMeta(managementAdminSecret), req)
	if !ok {
		t.Fatal("grant refused")
	}
	first.Roles[0] = "mutated"
	second, ok := policy.ResolveManagementGrant(t.Context(), managementMeta(managementAdminSecret), req)
	if !ok || !slices.Equal(second.Roles, []string{"tenant_admin"}) {
		t.Fatalf("record role state aliased: %v", second.Roles)
	}
}
