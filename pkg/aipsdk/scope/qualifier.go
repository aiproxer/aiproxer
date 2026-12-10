package scope

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Qualifier is a presence-aware tenant/department constraint carried by an
// authenticated management grant. The zero Qualifier is unrestricted legacy
// global authority; any other value must name a known nonempty tenant with
// an optional known nonempty department. An unknown dimension must carry no
// bytes; known-empty facts are distinct from unknown and never satisfy a
// delegated grant.
type Qualifier struct {
	Tenant     Value
	Department Value
}

// IsSafeScopeID reports whether s is a safe scope identifier: 1..128 bytes,
// valid UTF-8, no leading or trailing whitespace, no path separators, and no
// control characters. It mirrors the existing trust-boundary identifier rule
// used for block keys and backend attribution (trimmed, no "/\\", no
// controls): representable existing tenant identifiers keep working, including
// non-ASCII and interior spaces. The charset alone proves nothing about
// secrets; the Enterprise loader additionally applies the shared
// credential-shape gate to every identifier at its trust boundary.
func IsSafeScopeID(s string) bool {
	if len(s) < 1 || len(s) > 128 {
		return false
	}
	if !utf8.ValidString(s) {
		return false
	}
	if strings.TrimSpace(s) != s {
		return false
	}
	if strings.ContainsAny(s, "/\\") {
		return false
	}
	return !strings.ContainsFunc(s, unicode.IsControl)
}

// Valid reports whether q is either the zero unrestricted form or a known
// nonempty tenant with an optional known nonempty department. Unknown
// dimensions carrying bytes are rejected.
func (q Qualifier) Valid() bool {
	if q.Tenant.IsUnknown() {
		return q.Tenant.Value == "" && q.Department.IsUnknown() && q.Department.Value == ""
	}
	if !IsSafeScopeID(q.Tenant.Value) {
		return false
	}
	if q.Department.IsUnknown() {
		return q.Department.Value == ""
	}
	return IsSafeScopeID(q.Department.Value)
}

// Matches reports whether view satisfies q. An invalid qualifier matches
// nothing: unknown dimensions carrying bytes, or unsafe identifier bytes,
// are never interpreted as global authority. The zero qualifier matches every
// view. A tenant-wide grant matches any known department of its tenant.
// Unknown or known-empty view attribution never satisfies a delegated grant,
// and a display placeholder is never an identifier.
func (q Qualifier) Matches(view PrincipalScopeView) bool {
	if !q.Valid() {
		return false
	}
	if q.Tenant.IsUnknown() {
		return true
	}
	if !view.TenantID.IsKnown() || view.TenantID.Value == "" || view.TenantID.Value != q.Tenant.Value {
		return false
	}
	if q.Department.IsUnknown() {
		return true
	}
	return view.DepartmentID.IsKnown() && view.DepartmentID.Value == q.Department.Value
}

// Contains reports whether every observation authorized by o is also
// authorized by q. The zero qualifier contains all grants; a nonzero grant
// never contains the zero grant. Tenant-wide grants contain their own
// department grants; department grants contain only themselves.
func (q Qualifier) Contains(o Qualifier) bool {
	if !q.Valid() || !o.Valid() {
		return false
	}
	if q.Tenant.IsUnknown() {
		return true
	}
	if o.Tenant.IsUnknown() || o.Tenant.Value != q.Tenant.Value {
		return false
	}
	if q.Department.IsUnknown() {
		return true
	}
	return o.Department.IsKnown() && o.Department.Value == q.Department.Value
}
