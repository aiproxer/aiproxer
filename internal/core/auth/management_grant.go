package auth

import (
	"context"
	"slices"
	"strings"

	sdkauth "github.com/aiproxer/aiproxer/pkg/aipsdk/auth"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

// ManagementGrant is the tenant-bound authority proved for exactly one
// management request. TenantID and PrincipalID come from that request's
// accepted credential evidence; Roles come only from the exact
// operator-configured key record. Request-supplied claims and the merged
// inference scope never contribute a role.
type ManagementGrant struct {
	TenantID    string
	PrincipalID string
	Roles       []string
}

// ManagementGrantRequest carries the accepted authentication result of the
// current management request. For local and composite policies the resolver
// independently verifies the presented local credential in the call metadata;
// merged remote device IDs cannot select a local key record.
type ManagementGrantRequest struct {
	Scope       scope.PrincipalScopeView
	PrincipalID string
	Satisfied   sdkauth.RequiredLevel
}

// ResolveManagementGrant proves the tenant+principal+credential binding of one
// management request without borrowing inference attribution.
//
//   - A local API-key policy requires the exact record (tenant, principal, key)
//     and returns only the roles configured on that record.
//   - A composite api_key_sso policy requires the local key record to anchor
//     the tenant and the credential id, then binds the SSO principal. Record
//     roles apply only when the record itself names that principal.
//   - A remote-only policy binds the tenant and principal asserted by the
//     remote authority and returns no record roles; an operator delegation is
//     then the only way to obtain tenant administration. The satisfied level
//     must meet the required level; legacy external deciders that report no
//     level satisfy only a none policy.
//
// Unsupported, ambiguous, or unverifiable authorities fail closed.
func (a *PolicyAuthenticator) ResolveManagementGrant(ctx context.Context, meta sdkauth.InboundCallMeta, req ManagementGrantRequest) (ManagementGrant, bool) {
	if a == nil || req.Scope.Origin != scope.OriginClient || !req.Scope.TenantID.IsKnown() {
		return ManagementGrant{}, false
	}
	tenant := req.Scope.TenantID.String()
	principal := req.PrincipalID
	// Identities are exact, never trimmed into an alias: a padded tenant or
	// principal is a different (unverified) identity, matching the delegation
	// registry's rejection of padded identities.
	if tenant == "" || tenant != strings.TrimSpace(tenant) || principal == "" || principal != strings.TrimSpace(principal) || !req.Scope.PrincipalID.Equal(scope.Known(principal)) {
		return ManagementGrant{}, false
	}
	composite := a.Required == sdkauth.LevelAPIKeySSO && (a.Handler == sdkauth.HandlerLocalAPIKey || a.Handler == sdkauth.HandlerRemote)
	switch {
	case composite:
		if a.Remote == nil || req.Satisfied != sdkauth.LevelAPIKeySSO {
			return ManagementGrant{}, false
		}
		record, ok := a.localManagementRecord(meta, tenant)
		if !ok {
			return ManagementGrant{}, false
		}
		grant := ManagementGrant{TenantID: tenant, PrincipalID: principal}
		if record.principalID == principal {
			grant.Roles = recordRoles(record.attribution.Roles)
		}
		return grant, true
	case a.Handler == sdkauth.HandlerLocalAPIKey && a.Required == sdkauth.LevelAPIKey:
		if req.Satisfied != sdkauth.LevelAPIKey {
			return ManagementGrant{}, false
		}
		record, ok := a.localManagementRecord(meta, tenant)
		if !ok || record.principalID != principal || !req.Scope.CredentialID.Equal(scope.Known(record.keyID)) {
			return ManagementGrant{}, false
		}
		return ManagementGrant{
			TenantID: tenant, PrincipalID: principal,
			Roles: recordRoles(record.attribution.Roles),
		}, true
	case a.Handler == sdkauth.HandlerRemote:
		if a.Remote == nil || !remoteLevelSatisfies(req.Satisfied, a.Required) {
			return ManagementGrant{}, false
		}
		if credential := req.Scope.CredentialID; credential.IsKnown() && credential.String() != strings.TrimSpace(credential.String()) {
			return ManagementGrant{}, false
		}
		return ManagementGrant{TenantID: tenant, PrincipalID: principal}, true
	default:
		return ManagementGrant{}, false
	}
}

// localManagementRecord verifies the presented local credential and returns
// its record only when the record is configured for the asserted tenant. The
// remote credential remains authoritative for inference, not for the
// local-record binding of a management request.
func (a *PolicyAuthenticator) localManagementRecord(meta sdkauth.InboundCallMeta, tenant string) (localAPIKeyEntry, bool) {
	keys, ok := a.APIKey.(*LocalAPIKeyAuthenticator)
	if !ok || keys == nil {
		return localAPIKeyEntry{}, false
	}
	record, ok := keys.matchedRecord(meta.AuthorizationBearer)
	if !ok || strings.TrimSpace(record.attribution.TenantID) != tenant {
		return localAPIKeyEntry{}, false
	}
	return record, true
}

func recordRoles(raw []string) []string {
	var out []string
	for _, role := range raw {
		role = strings.TrimSpace(role)
		if role == "" || slices.Contains(out, role) {
			continue
		}
		out = append(out, role)
	}
	return out
}

// remoteLevelSatisfies reports whether the auth level a remote decision
// actually satisfied meets the level the policy required. An unreported
// level counts as none: it satisfies a none policy, where an operator
// delegation is then the tenant-admin gate, but never an api_key policy.
// Unknown levels fail closed.
func remoteLevelSatisfies(satisfied, required sdkauth.RequiredLevel) bool {
	requiredRank, ok := authLevelRank(required)
	if !ok {
		return false
	}
	satisfiedRank := 0
	if satisfied != "" {
		var rankOK bool
		satisfiedRank, rankOK = authLevelRank(satisfied)
		if !rankOK {
			return false
		}
	}
	return satisfiedRank >= requiredRank
}

func authLevelRank(level sdkauth.RequiredLevel) (int, bool) {
	switch level {
	case sdkauth.LevelNone:
		return 0, true
	case sdkauth.LevelAPIKey:
		return 1, true
	case sdkauth.LevelAPIKeySSO:
		return 2, true
	default:
		return 0, false
	}
}
