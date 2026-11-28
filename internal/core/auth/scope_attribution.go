package auth

import (
	"slices"
	"strings"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

// ClaimAttribution is the operator-configured mapping from an already-vetted safe
// claim name to a frozen scope dimension. It never reads request headers, request
// bodies, or raw credentials: [ClaimAttribution.Apply] only looks at claims that
// trusted authenticator code already placed on the decision scope.
//
// An empty claim name disables that dimension. Explicit scope values always win:
// the mapping fills unknown dimensions only, so a verified identity assertion is
// never overridden by a claim.
type ClaimAttribution struct {
	CredentialID   string
	TenantID       string
	OrganizationID string
	WorkspaceID    string
	ProjectID      string
	DepartmentID   string
	CostCenterID   string
	// Roles names a claim whose value is a comma-separated role list appended to
	// the scope roles. Existing roles are preserved and duplicates are dropped.
	Roles string
}

// IsZero reports whether no dimension is mapped.
func (a ClaimAttribution) IsZero() bool {
	return a == ClaimAttribution{}
}

// Apply returns a copy of s with every unknown single-valued dimension filled from
// its configured safe claim. Known dimensions are preserved, and claim roles are
// appended without duplicating an existing role.
func (a ClaimAttribution) Apply(s scope.PrincipalScopeView) scope.PrincipalScopeView {
	out := s.Clone()
	if a.IsZero() {
		return out
	}
	fill := func(claim string, dst *scope.Value) {
		name := strings.TrimSpace(claim)
		if name == "" || dst.IsKnown() {
			return
		}
		value, ok := out.SafeClaims[name]
		if !ok {
			return
		}
		if v := strings.TrimSpace(value); v != "" {
			*dst = scope.Known(v)
		}
	}
	fill(a.CredentialID, &out.CredentialID)
	fill(a.TenantID, &out.TenantID)
	fill(a.OrganizationID, &out.OrganizationID)
	fill(a.WorkspaceID, &out.WorkspaceID)
	fill(a.ProjectID, &out.ProjectID)
	fill(a.DepartmentID, &out.DepartmentID)
	fill(a.CostCenterID, &out.CostCenterID)

	if name := strings.TrimSpace(a.Roles); name != "" {
		for raw := range strings.SplitSeq(out.SafeClaims[name], ",") {
			role := strings.TrimSpace(raw)
			if role == "" || slices.Contains(out.Roles, role) {
				continue
			}
			out.Roles = append(out.Roles, role)
		}
	}
	return out
}

// applyLocalAttribution projects operator-configured attribution onto a base scope.
// Configured display name and auth method override the base values only when set.
func applyLocalAttribution(s scope.PrincipalScopeView, a LocalAttribution) scope.PrincipalScopeView {
	out := s.Clone()
	if dn := strings.TrimSpace(a.DisplayName); dn != "" {
		out.DisplayName = scope.Known(dn)
	}
	if am := strings.TrimSpace(a.AuthMethod); am != "" {
		out.AuthMethod = scope.Known(am)
	}
	if v := strings.TrimSpace(a.TenantID); v != "" {
		out.TenantID = scope.Known(v)
	}
	if v := strings.TrimSpace(a.OrganizationID); v != "" {
		out.OrganizationID = scope.Known(v)
	}
	if v := strings.TrimSpace(a.WorkspaceID); v != "" {
		out.WorkspaceID = scope.Known(v)
	}
	if v := strings.TrimSpace(a.ProjectID); v != "" {
		out.ProjectID = scope.Known(v)
	}
	if v := strings.TrimSpace(a.DepartmentID); v != "" {
		out.DepartmentID = scope.Known(v)
	}
	if v := strings.TrimSpace(a.CostCenterID); v != "" {
		out.CostCenterID = scope.Known(v)
	}
	for _, role := range a.Roles {
		role = strings.TrimSpace(role)
		if role == "" || slices.Contains(out.Roles, role) {
			continue
		}
		out.Roles = append(out.Roles, role)
	}
	if len(a.SafeClaims) > 0 {
		if out.SafeClaims == nil {
			out.SafeClaims = make(map[string]string, len(a.SafeClaims))
		}
		for k, v := range a.SafeClaims {
			if _, exists := out.SafeClaims[k]; !exists {
				out.SafeClaims[k] = v
			}
		}
	}
	if len(a.PolicyLabels) > 0 {
		if out.PolicyLabels == nil {
			out.PolicyLabels = make(map[string]string, len(a.PolicyLabels))
		}
		for k, v := range a.PolicyLabels {
			if _, exists := out.PolicyLabels[k]; !exists {
				out.PolicyLabels[k] = v
			}
		}
	}
	return out
}

// mergeAPIKeySSOScope merges the local API-key scope with the authoritative scope
// returned by the delegated SSO decider. The remote scope wins for every dimension
// it knows; the local operator-configured attribution fills the dimensions the
// remote left unknown. Roles, safe claims, and policy labels are additive, with the
// remote value winning on a collision. A nil remote scope leaves the local scope
// untouched. The result is never nil unless both inputs are nil.
func mergeAPIKeySSOScope(local, remote *scope.PrincipalScopeView) *scope.PrincipalScopeView {
	switch {
	case local == nil && remote == nil:
		return nil
	case remote == nil:
		out := local.Clone()
		return &out
	case local == nil:
		out := remote.Clone()
		return &out
	}
	out := remote.Clone()
	fill := func(dst *scope.Value, src scope.Value) {
		if dst.IsUnknown() && src.IsKnown() {
			*dst = src
		}
	}
	if out.DisplayName.IsUnknown() {
		out.DisplayName = local.DisplayName
	}
	fill(&out.CredentialID, local.CredentialID)
	fill(&out.TenantID, local.TenantID)
	fill(&out.OrganizationID, local.OrganizationID)
	fill(&out.WorkspaceID, local.WorkspaceID)
	fill(&out.ProjectID, local.ProjectID)
	fill(&out.DepartmentID, local.DepartmentID)
	fill(&out.CostCenterID, local.CostCenterID)
	fill(&out.ParentTraceID, local.ParentTraceID)
	if out.Origin == "" {
		out.Origin = local.Origin
	}
	for _, role := range local.Roles {
		if !slices.Contains(out.Roles, role) {
			out.Roles = append(out.Roles, role)
		}
	}
	out.SafeClaims = mergeStringMaps(out.SafeClaims, local.SafeClaims)
	out.PolicyLabels = mergeStringMaps(out.PolicyLabels, local.PolicyLabels)
	return &out
}

// mergeStringMaps adds the keys of fallback that primary does not already carry.
func mergeStringMaps(primary, fallback map[string]string) map[string]string {
	if len(fallback) == 0 {
		return primary
	}
	if primary == nil {
		primary = make(map[string]string, len(fallback))
	}
	for k, v := range fallback {
		if _, exists := primary[k]; !exists {
			primary[k] = v
		}
	}
	return primary
}
