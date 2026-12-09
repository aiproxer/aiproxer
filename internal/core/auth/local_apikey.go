package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"slices"
	"strings"

	sdkauth "github.com/aiproxer/aiproxer/pkg/aipsdk/auth"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/execview"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

// LocalAPIKeyAuthenticator validates bearer API keys against operator-configured records.
// Records must pass [ValidateLocalAPIKeyRecords] before construction.
type LocalAPIKeyAuthenticator struct {
	records []localAPIKeyEntry
}

type localAPIKeyEntry struct {
	keyID        string
	principalID  string
	secretDigest [sha256.Size]byte
	fingerprint  string
	attribution  LocalAttribution
}

// NewLocalAPIKeyAuthenticator builds an authenticator from validated key records.
func NewLocalAPIKeyAuthenticator(records []LocalAPIKeyRecord) (*LocalAPIKeyAuthenticator, error) {
	if err := ValidateLocalAPIKeyRecords(records); err != nil {
		return nil, err
	}
	out := make([]localAPIKeyEntry, 0, len(records))
	for _, r := range records {
		kid := strings.TrimSpace(r.KeyID)
		pid := strings.TrimSpace(r.PrincipalID)
		sec := strings.TrimSpace(r.Key)
		attribution := r.Attribution
		attribution.Roles = slices.Clone(attribution.Roles)
		out = append(out, localAPIKeyEntry{
			keyID:        kid,
			principalID:  pid,
			secretDigest: sha256.Sum256([]byte(sec)),
			fingerprint:  redactedAPIKeyFingerprint(kid, sec),
			attribution:  attribution,
		})
	}
	return &LocalAPIKeyAuthenticator{records: out}, nil
}

// redactedAPIKeyFingerprint derives a stable, non-reversible-at-a-glance fingerprint using
// HMAC-SHA256 keyed by non-secret key_id over the secret (design: fingerprinting, not storage).
func redactedAPIKeyFingerprint(keyID, secret string) string {
	mac := hmac.New(sha256.New, []byte(keyID))
	_, _ = mac.Write([]byte(secret))
	sum := mac.Sum(nil)
	return hex.EncodeToString(sum[:12])
}

// Authenticate implements [Authenticator].
func (a *LocalAPIKeyAuthenticator) Authenticate(ctx context.Context, req sdkauth.InboundCallMeta) (sdkauth.Decision, error) {
	_ = ctx
	if a == nil || len(a.records) == 0 {
		return sdkauth.Decision{Outcome: sdkauth.OutcomeDeny, ReasonCode: "api_key_misconfigured"}, nil
	}
	raw := stripBearer(strings.TrimSpace(req.AuthorizationBearer))
	if len(raw) == 0 {
		return sdkauth.Decision{Outcome: sdkauth.OutcomeDeny, ReasonCode: "missing_api_key"}, nil
	}
	presentedDigest := sha256.Sum256([]byte(raw))
	matched := -1
	for i, r := range a.records {
		if subtle.ConstantTimeCompare(presentedDigest[:], r.secretDigest[:]) == 1 {
			matched = i
		}
	}
	if matched >= 0 {
		r := a.records[matched]
		principal := execview.PrincipalView{ID: strings.TrimSpace(r.principalID)}
		return sdkauth.Decision{
			Outcome:        sdkauth.OutcomeAllow,
			Principal:      principal,
			Device:         sdkauth.DeviceIdentity{ID: r.principalID + ":" + r.keyID, KeyID: r.keyID, Fingerprint: r.fingerprint},
			SatisfiedLevel: sdkauth.LevelAPIKey,
			Scope:          scopeFromLocalAPIKey(r),
		}, nil
	}
	return sdkauth.Decision{Outcome: sdkauth.OutcomeDeny, ReasonCode: "unknown_api_key"}, nil
}

// verifyScope resolves an exact, unambiguous scope without credential material.
func (a *LocalAPIKeyAuthenticator) verifyScope(target scope.PrincipalScopeView, attribution ClaimAttribution) (scope.PrincipalScopeView, bool) {
	var matched scope.PrincipalScopeView
	found := false
	if a == nil || !target.PrincipalID.IsKnown() || target.PrincipalID.String() == "" {
		return matched, false
	}
	for _, r := range a.records {
		if r.principalID != target.PrincipalID.String() {
			continue
		}
		result, err := normalizeTrustedScope(*scopeFromLocalAPIKey(r), attribution)
		if err != nil {
			continue
		}
		s := result.Scope
		if s.TenantID != target.TenantID || s.OrganizationID != target.OrganizationID || s.WorkspaceID != target.WorkspaceID || s.ProjectID != target.ProjectID || s.PrincipalID != target.PrincipalID {
			continue
		}
		if found {
			return scope.PrincipalScopeView{}, false
		}
		matched, found = s, true
	}
	return matched, found
}

// LocalKeyGrant contains only the explicit non-secret binding of one key record.
type LocalKeyGrant struct {
	TenantID, PrincipalID, KeyID string
	Roles                        []string
}

func (a *LocalAPIKeyAuthenticator) verifyGrant(v scope.PrincipalScopeView, principal, key string) (LocalKeyGrant, bool) {
	if a == nil || v.Origin != scope.OriginClient || !v.TenantID.IsKnown() || v.TenantID.String() == "" ||
		principal == "" || key == "" || v.PrincipalID != scope.Known(principal) || v.CredentialID != scope.Known(key) {
		return LocalKeyGrant{}, false
	}
	for _, r := range a.records {
		if r.keyID != key {
			continue
		}
		tenant := strings.TrimSpace(r.attribution.TenantID)
		if tenant == "" || tenant != v.TenantID.String() || r.principalID != principal {
			return LocalKeyGrant{}, false
		}
		g := LocalKeyGrant{TenantID: tenant, PrincipalID: principal, KeyID: key}
		for _, role := range r.attribution.Roles {
			role = strings.TrimSpace(role)
			if role != "" && !slices.Contains(g.Roles, role) {
				g.Roles = append(g.Roles, role)
			}
		}
		return g, true
	}
	return LocalKeyGrant{}, false
}

// scopeFromLocalAPIKey builds the authoritative scope from a matched record's non-secret
// attribution. AuthMethod defaults to "local_api_key" (the authenticator knows its method).
// Missing optional fields remain unknown (requirement 3.5). Raw key material never enters.
func scopeFromLocalAPIKey(r localAPIKeyEntry) *scope.PrincipalScopeView {
	base := scope.PrincipalScopeView{
		SubjectKind:  scope.SubjectService,
		Origin:       scope.OriginClient,
		PrincipalID:  scope.Known(r.principalID),
		CredentialID: scope.Known(r.keyID),
		AuthMethod:   knownOrDefault(r.attribution.AuthMethod, "local_api_key"),
		DisplayName:  knownOrUnknown(r.attribution.DisplayName),
	}
	s := applyLocalAttribution(base, r.attribution)
	return &s
}

func knownOrUnknown(configured string) scope.Value {
	if v := strings.TrimSpace(configured); v != "" {
		return scope.Known(v)
	}
	return scope.Unknown()
}

func knownOrDefault(configured, def string) scope.Value {
	if v := strings.TrimSpace(configured); v != "" {
		return scope.Known(v)
	}
	return scope.Known(def)
}

func stripBearer(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 7 && strings.EqualFold(s[:7], "bearer ") {
		return strings.TrimSpace(s[7:])
	}
	return s
}
