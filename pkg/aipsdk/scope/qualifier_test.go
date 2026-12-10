package scope_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

func TestQualifier_ZeroIsUnrestrictedValid(t *testing.T) {
	t.Parallel()
	var q scope.Qualifier
	if !q.Valid() {
		t.Fatal("zero Qualifier must be valid unrestricted")
	}
	view := scope.PrincipalScopeView{TenantID: scope.Known("t1")}
	if !q.Matches(view) {
		t.Fatal("zero Qualifier must match any view")
	}
	if !q.Contains(scope.Qualifier{Tenant: scope.Known("t1")}) {
		t.Fatal("zero Qualifier must contain any qualifier")
	}
}

func TestQualifier_TenantWideMatchesOwnTenantOnly(t *testing.T) {
	t.Parallel()
	q := scope.Qualifier{Tenant: scope.Known("t1")}
	if !q.Valid() {
		t.Fatal("tenant-wide qualifier must be valid")
	}
	if !q.Matches(scope.PrincipalScopeView{TenantID: scope.Known("t1"), DepartmentID: scope.Known("d9")}) {
		t.Fatal("tenant-wide grant must match any department of its tenant")
	}
	if q.Matches(scope.PrincipalScopeView{TenantID: scope.Known("t2")}) {
		t.Fatal("grant must not match a foreign tenant")
	}
	if q.Matches(scope.PrincipalScopeView{}) {
		t.Fatal("grant must not match unknown attribution")
	}
	if q.Matches(scope.PrincipalScopeView{TenantID: scope.Known("")}) {
		t.Fatal("known-empty tenant is not a delegated identity and must not match")
	}
}

func TestQualifier_DepartmentNarrowsTenant(t *testing.T) {
	t.Parallel()
	q := scope.Qualifier{Tenant: scope.Known("t1"), Department: scope.Known("d1")}
	if !q.Valid() {
		t.Fatal("department qualifier must be valid")
	}
	if !q.Matches(scope.PrincipalScopeView{TenantID: scope.Known("t1"), DepartmentID: scope.Known("d1")}) {
		t.Fatal("department grant must match its own department")
	}
	if q.Matches(scope.PrincipalScopeView{TenantID: scope.Known("t1"), DepartmentID: scope.Known("d2")}) {
		t.Fatal("department grant must not match a sibling department")
	}
	if q.Matches(scope.PrincipalScopeView{TenantID: scope.Known("t1")}) {
		t.Fatal("department grant must not match unknown department")
	}
}

func TestQualifier_InvalidShapesRejected(t *testing.T) {
	t.Parallel()
	cases := []scope.Qualifier{
		{Tenant: scope.Unknown(), Department: scope.Known("d1")},
		{Tenant: scope.Known("")},
		{Tenant: scope.Known("t1"), Department: scope.Known("")},
		{Tenant: scope.Value{Known: false, Value: "t1"}},
	}
	for i, q := range cases {
		if q.Valid() {
			t.Fatalf("case %d must be invalid", i)
		}
	}
}

func TestQualifier_Containment(t *testing.T) {
	t.Parallel()
	wide := scope.Qualifier{Tenant: scope.Known("t1")}
	narrow := scope.Qualifier{Tenant: scope.Known("t1"), Department: scope.Known("d1")}
	other := scope.Qualifier{Tenant: scope.Known("t1"), Department: scope.Known("d2")}
	foreign := scope.Qualifier{Tenant: scope.Known("t2")}
	var zero scope.Qualifier
	if !wide.Contains(narrow) || !wide.Contains(wide) {
		t.Fatal("tenant-wide must contain its departments and itself")
	}
	if narrow.Contains(wide) || narrow.Contains(other) {
		t.Fatal("department grant must not contain tenant-wide or sibling grants")
	}
	if wide.Contains(foreign) || wide.Contains(zero) || narrow.Contains(zero) {
		t.Fatal("nonzero grants never contain foreign or global scope")
	}
	if !narrow.Contains(narrow) {
		t.Fatal("grant must contain itself")
	}
}

func TestQualifier_InvalidNeverMatches(t *testing.T) {
	t.Parallel()
	views := []scope.PrincipalScopeView{
		{},
		{TenantID: scope.Known("t1")},
		{TenantID: scope.Known("t1"), DepartmentID: scope.Known("d1")},
		{TenantID: scope.Known("foreign")},
	}
	invalid := []scope.Qualifier{
		{Tenant: scope.Value{Known: false, Value: "foreign"}},
		{Tenant: scope.Value{Known: false, Value: "t1"}, Department: scope.Known("d1")},
		{Tenant: scope.Known("")},
		{Tenant: scope.Known("t1"), Department: scope.Value{Known: false, Value: "d1"}},
	}
	for i, q := range invalid {
		if q.Valid() {
			t.Fatalf("case %d must be invalid", i)
		}
		for j, view := range views {
			if q.Matches(view) {
				t.Fatalf("invalid case %d must not match view %d", i, j)
			}
		}
	}
}

func TestIsSafeScopeID_TrustBoundary(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"t1", "tenant-a.ops_d1", "T9.-_x", "t\u00f6sen", "\u00e9quipe-1", "tenant one"} {
		if !scope.IsSafeScopeID(id) {
			t.Fatalf("existing-attribution-compatible id %q must be accepted", id)
		}
	}
	tooLong := ""
	for len(tooLong) <= 128 {
		tooLong += "0123456789abcdef"
	}
	for _, id := range []string{"", "  ", " t1", "t1 ", "t/1", "t\\1", "t\n1", "t\t1", "t\u00001", tooLong} {
		if scope.IsSafeScopeID(id) {
			t.Fatalf("unsafe id %q must be rejected", id)
		}
	}
}
