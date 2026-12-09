package auth_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	coreauth "github.com/aiproxer/aiproxer/internal/core/auth"
	"github.com/aiproxer/aiproxer/internal/stdhttp/auth"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/transport/httpauth"
)

func TestBlockAdmission_OnlyTrustedOrganizationalDimensions(t *testing.T) {
	for _, kind := range []coreauth.BlockKind{"tenant", "department"} {
		t.Run(string(kind), func(t *testing.T) {
			set := coreauth.NewBlockSet(nil, nil)
			if _, err := set.Put(coreauth.BlockKey{Kind: kind, ID: "blocked"}, "", 0); err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				name                       string
				view                       scope.PrincipalScopeView
				tenantWant, departmentWant int
			}{
				{"unknown with spoofed headers and unmapped claims", scope.PrincipalScopeView{SafeClaims: map[string]string{"tenant_id": "blocked", "department_id": "blocked"}}, 204, 204},
				{"tenant", scope.PrincipalScopeView{TenantID: scope.Known("blocked")}, 403, 204},
				{"department in another tenant", scope.PrincipalScopeView{TenantID: scope.Known("other"), DepartmentID: scope.Known("blocked")}, 204, 403},
			} {
				t.Run(tc.name, func(t *testing.T) {
					providers := []httpauth.Provider{stubProvider{res: httpauth.AuthenticationResult{Type: httpauth.TypePrincipal, Scope: &tc.view}}}
					hits := 0
					next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits++; w.WriteHeader(204) })
					h := auth.Middleware(nil, providers, auth.BlockAdmission(set, providers, next))
					req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
					req.Header.Set("X-Tenant-ID", "blocked")
					req.Header.Set("X-Department-ID", "blocked")
					rec := httptest.NewRecorder()
					h.ServeHTTP(rec, req)
					want := tc.tenantWant
					if kind == "department" {
						want = tc.departmentWant
					}
					if rec.Code != want || (hits == 1) != (want == 204) {
						t.Fatalf("status=%d hits=%d body=%s", rec.Code, hits, rec.Body.String())
					}
				})
			}
		})
	}
}

func TestBlockAdmission_QualifiedCredentialUsesOnlyTrustedTenantAndDepartment(t *testing.T) {
	q := scope.Qualifier{Tenant: scope.Known("tenant-a"), Department: scope.Known("shared")}
	set := coreauth.NewBlockSet(nil, nil)
	if _, err := set.Put(coreauth.BlockKey{Kind: coreauth.CredentialBlock, ID: "shared", Qualifier: q}, "", 0); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		tenant     scope.Value
		department scope.Value
		credential string
		want       int
	}{
		{"own", q.Tenant, q.Department, "shared", 403},
		{"foreign", scope.Known("tenant-b"), q.Department, "shared", 204},
		{"sibling-department", q.Tenant, scope.Known("other"), "shared", 204},
		{"unknown-tenant", scope.Unknown(), q.Department, "shared", 204},
		{"known-empty-tenant", scope.Known(""), q.Department, "shared", 204},
		{"unknown-department", q.Tenant, scope.Unknown(), "shared", 204},
		{"sibling-credential", q.Tenant, q.Department, "other", 204},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := scope.PrincipalScopeView{
				PrincipalID: scope.Known("shared"), CredentialID: scope.Known(tc.credential), TenantID: tc.tenant, DepartmentID: tc.department,
				SafeClaims: map[string]string{"tenant_id": "tenant-a", "department_id": "shared"},
			}
			providers := []httpauth.Provider{stubProvider{res: httpauth.AuthenticationResult{Type: httpauth.TypePrincipal, Scope: &view}}}
			hits := 0
			next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits++; w.WriteHeader(204) })
			h := auth.Middleware(nil, providers, auth.BlockAdmission(set, providers, next))
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			req.Header.Set("X-Tenant-ID", "tenant-a")
			req.Header.Set("X-Department-ID", "shared")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want || (hits == 1) != (tc.want == 204) {
				t.Fatalf("status=%d hits=%d body=%s", rec.Code, hits, rec.Body.String())
			}
		})
	}
}

func TestBlockAdmission_FullChainAndExactCredential(t *testing.T) {
	set := coreauth.NewBlockSet(nil, nil)
	if _, err := set.Put(coreauth.BlockKey{Kind: coreauth.CredentialBlock, ID: "one"}, "", 0); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, key string
		reject    bool
		want      int
	}{{"blocked", "one", false, 403}, {"sibling", "two", false, 204}, {"other", "three", false, 204}, {"chain rejection", "one", true, 401}} {
		t.Run(tc.name, func(t *testing.T) {
			view := scope.PrincipalScopeView{PrincipalID: scope.Known("alice"), CredentialID: scope.Known(tc.key)}
			if tc.key == "three" {
				view.PrincipalID = scope.Known("bob")
			}
			chain := []httpauth.Provider{stubProvider{res: httpauth.AuthenticationResult{Type: httpauth.TypePrincipal, Scope: &view}}}
			if tc.reject {
				chain = append(chain, stubProvider{res: httpauth.AuthenticationResult{Type: httpauth.TypeReject, HTTPStatus: 401}})
			}
			hits := 0
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++; w.WriteHeader(204) })
			h := auth.Middleware(nil, chain, auth.BlockAdmission(set, chain, next))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
			if rec.Code != tc.want || (hits == 1) != (tc.want == 204) {
				t.Fatalf("status=%d hits=%d body=%s", rec.Code, hits, rec.Body.String())
			}
			if tc.want == 403 && rec.Header().Get("WWW-Authenticate") != "" {
				t.Fatal("unexpected challenge")
			}
		})
	}
}
