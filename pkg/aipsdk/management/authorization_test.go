package management_test

import (
	"errors"
	"net/http"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

func TestGrant_ValidShapes(t *testing.T) {
	t.Parallel()
	global := management.Grant{Actor: "management-api"}
	if !global.Valid() {
		t.Fatal("global actor with zero scope must be valid")
	}
	delegated := management.Grant{Actor: "tenant-a-ops", Scope: scope.Qualifier{Tenant: scope.Known("t1")}}
	if !delegated.Valid() {
		t.Fatal("safe actor with valid scope must be valid")
	}
	for i, g := range []management.Grant{
		{},
		{Scope: scope.Qualifier{Tenant: scope.Known("t1")}},
		{Actor: "  "},
		{Actor: "tenant-a-ops", Scope: scope.Qualifier{Tenant: scope.Known("")}},
	} {
		if g.Valid() {
			t.Fatalf("case %d must be invalid", i)
		}
	}
}

func TestErrors_DistinctCategories(t *testing.T) {
	t.Parallel()
	if errors.Is(management.ErrForbidden, management.ErrNotAuthenticated) {
		t.Fatal("forbidden must be distinct from unauthenticated")
	}
	var _ management.Authorizer = roundTripper(func(*http.Request, management.Operation) (management.Grant, error) {
		return management.Grant{}, management.ErrNotAuthenticated
	})
}

type roundTripper func(*http.Request, management.Operation) (management.Grant, error)

func (f roundTripper) Authorize(r *http.Request, op management.Operation) (management.Grant, error) {
	return f(r, op)
}

func TestGrant_ExistingAttributionRepresentability(t *testing.T) {
	t.Parallel()
	wide := management.Grant{Actor: "tenant-a-ops", Scope: scope.Qualifier{Tenant: scope.Known("t\u00f6sen")}}
	if !wide.Valid() {
		t.Fatal("grant scoped to an existing-attribution-compatible tenant must stay valid")
	}
	unicodeScoped := scope.Qualifier{Tenant: scope.Known("t\u00f6sen")}
	if !unicodeScoped.Valid() {
		t.Fatal("unicode tenant qualifier must stay valid")
	}
}
