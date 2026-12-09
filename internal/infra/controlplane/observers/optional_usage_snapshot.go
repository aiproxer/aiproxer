package observers

import (
	"strings"

	cp "github.com/aiproxer/aiproxer/pkg/aipsdk/controlplane"
)

func ownOptionalUsageEvent(ev cp.Event, detail cp.UsageDetail) (optionalUsageEntry, bool) {
	fields := optionalUsageStringFields(&ev, &detail)
	remaining := optionalUsageMaxEventBytes
	charge := func(s string) bool {
		if len(s) > remaining {
			return false
		}
		remaining -= len(s)
		return true
	}
	for _, field := range fields {
		if !charge(*field) {
			return optionalUsageEntry{}, false
		}
	}
	p := &ev.Scope.Principal
	for _, role := range p.Roles {
		if !charge(role) {
			return optionalUsageEntry{}, false
		}
	}
	for _, entries := range [...]map[string]string{p.SafeClaims, p.PolicyLabels} {
		for key, value := range entries {
			if !charge(key) || !charge(value) {
				return optionalUsageEntry{}, false
			}
		}
	}

	for _, field := range fields {
		*field = strings.Clone(*field)
	}
	if p.Roles != nil {
		roles := make([]string, len(p.Roles))
		for i, role := range p.Roles {
			roles[i] = strings.Clone(role)
		}
		p.Roles = roles
	}
	p.SafeClaims = cloneOptionalUsageMap(p.SafeClaims)
	p.PolicyLabels = cloneOptionalUsageMap(p.PolicyLabels)
	ev.Detail = &detail
	return optionalUsageEntry{event: ev, bytes: optionalUsageMaxEventBytes - remaining}, true
}

func cloneOptionalUsageMap(src map[string]string) map[string]string {
	if src == nil {
		return nil
	}
	out := make(map[string]string, len(src))
	for key, value := range src {
		out[strings.Clone(key)] = strings.Clone(value)
	}
	return out
}

// Charge and copy from the same inventory, including both presence-aware scope views.
func optionalUsageStringFields(ev *cp.Event, detail *cp.UsageDetail) []*string {
	c, s, p := &ev.Correlation, &ev.Scope, &ev.Scope.Principal
	return []*string{
		&ev.ID.StoreID, &ev.SourceEventKey, (*string)(&ev.Category),
		(*string)(&ev.Visibility), (*string)(&ev.EvidenceState), (*string)(&ev.RedactionState), &ev.Summary,
		&ev.Source.Name, &ev.Source.Version,
		&c.TraceID, &c.RequestID, &c.SessionID, &c.ALegID, &c.BLegID,
		&c.FrontendID, &c.BackendID, &c.Model, &c.ParentTraceID,
		&s.PrincipalID.Value, &s.CredentialID.Value, &s.TenantID.Value, &s.OrganizationID.Value,
		&s.WorkspaceID.Value, &s.ProjectID.Value, &s.DepartmentID.Value, &s.CostCenterID.Value,
		(*string)(&p.SubjectKind), (*string)(&p.Origin), &p.ParentTraceID.Value,
		&p.PrincipalID.Value, &p.CredentialID.Value, &p.DisplayName.Value, &p.AuthMethod.Value,
		&p.TenantID.Value, &p.OrganizationID.Value, &p.WorkspaceID.Value, &p.ProjectID.Value,
		&p.DepartmentID.Value, &p.CostCenterID.Value,
		(*string)(&detail.Plane), (*string)(&detail.Availability), (*string)(&detail.Perspective),
		(*string)(&detail.Boundary), (*string)(&detail.LifecycleScope), (*string)(&detail.Provenance),
		(*string)(&detail.FactKind), (*string)(&detail.Surfaced),
		&detail.PolicyVersion.ID, &detail.PolicyVersion.Version, &detail.RatingVersion.ID, &detail.RatingVersion.Version,
		&detail.Currency, &detail.AccountingAuthority, &detail.CostSource,
	}
}
