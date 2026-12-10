package auth_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	coreauth "github.com/aiproxer/aiproxer/internal/core/auth"
	"github.com/aiproxer/aiproxer/internal/stdhttp/auth"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/transport/httpauth"
)

func TestBlockAdmission_AutomaticTrustedChainAndIndependentManual(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	q := scope.Qualifier{Tenant: scope.Known("tenant-a"), Department: scope.Known("dept")}
	key := coreauth.BlockKey{Kind: coreauth.CredentialBlock, ID: "key", Qualifier: q}
	set := coreauth.NewBlockSet(func() time.Time { return now }, nil)
	prepared, err := coreauth.PrepareAutomaticBlocks([]coreauth.AutomaticBlock{{BlockKey: key, ExpiresAt: now.Add(time.Minute)}})
	if err != nil {
		t.Fatal(err)
	}
	set.InstallAutomatic(prepared)
	for _, tc := range []struct {
		name       string
		credential scope.Value
		tenant     scope.Value
		department scope.Value
		reject     bool
		want       int
	}{
		{"own", scope.Known("key"), q.Tenant, q.Department, false, 403},
		{"sibling", scope.Known("other"), q.Tenant, q.Department, false, 204},
		{"foreign", scope.Known("key"), scope.Known("tenant-b"), q.Department, false, 204},
		{"foreign-department", scope.Known("key"), q.Tenant, scope.Known("other"), false, 204},
		{"unknown-tenant", scope.Known("key"), scope.Unknown(), q.Department, false, 204},
		{"unknown-department", scope.Known("key"), q.Tenant, scope.Unknown(), false, 204},
		{"unknown-credential", scope.Unknown(), q.Tenant, q.Department, false, 204},
		{"known-empty-tenant", scope.Known("key"), scope.Known(""), q.Department, false, 204},
		{"chain-reject", scope.Known("key"), q.Tenant, q.Department, true, 401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := scope.PrincipalScopeView{
				PrincipalID: scope.Known("key"), CredentialID: tc.credential, TenantID: tc.tenant, DepartmentID: tc.department,
				SafeClaims: map[string]string{"tenant_id": "tenant-a", "department_id": "dept"},
			}
			chain := []httpauth.Provider{stubProvider{res: httpauth.AuthenticationResult{Type: httpauth.TypePrincipal, Scope: &view}}}
			if tc.reject {
				chain = append(chain, stubProvider{res: httpauth.AuthenticationResult{Type: httpauth.TypeReject, HTTPStatus: 401}})
			}
			hits := 0
			h := auth.Middleware(nil, chain, auth.BlockAdmission(set, chain, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits++
				if coreauth.BlockedAdmission(r.Context()) {
					t.Fatal("allowed chain retained a widened block context")
				}
				w.WriteHeader(204)
			})))
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			req.Header.Set("X-Tenant-ID", "tenant-a")
			req.Header.Set("X-Department-ID", "dept")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want || (hits == 1) != (tc.want == 204) {
				t.Fatalf("status=%d hits=%d body=%s", rec.Code, hits, rec.Body.String())
			}
			if rec.Code == 403 && rec.Header().Get("WWW-Authenticate") != "" {
				t.Fatal("automatic refusal introduced an authentication challenge")
			}
		})
	}
	if _, err := set.Put(key, "manual", 0); err != nil {
		t.Fatal(err)
	}
	set.InstallAutomatic(coreauth.PreparedBlocks{})
	view := scope.PrincipalScopeView{CredentialID: scope.Known("key"), TenantID: q.Tenant, DepartmentID: q.Department}
	chain := []httpauth.Provider{stubProvider{res: httpauth.AuthenticationResult{Type: httpauth.TypePrincipal, Scope: &view}}}
	h := auth.Middleware(nil, chain, auth.BlockAdmission(set, chain, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("automatic removal erased independent manual HTTP refusal")
	})))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
	if rec.Code != 403 {
		t.Fatalf("surviving manual status=%d", rec.Code)
	}
}

func TestBlockAdmission_AutomaticRecheckDoesNotCancelAdmittedWork(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	set := coreauth.NewBlockSet(func() time.Time { return now }, nil)
	key := coreauth.BlockKey{Kind: coreauth.CredentialBlock, ID: "key"}
	prepared, err := coreauth.PrepareAutomaticBlocks([]coreauth.AutomaticBlock{{BlockKey: key, ExpiresAt: now.Add(time.Minute)}})
	if err != nil {
		t.Fatal(err)
	}
	view := scope.PrincipalScopeView{PrincipalID: scope.Known("alice"), CredentialID: scope.Known("key")}
	chain := []httpauth.Provider{stubProvider{res: httpauth.AuthenticationResult{Type: httpauth.TypePrincipal, Scope: &view}}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hits := 0
	h := auth.Middleware(nil, chain, auth.BlockAdmission(set, chain, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if coreauth.BlockedAdmission(r.Context()) {
			t.Fatal("empty lane refused admitted work")
		}
		set.InstallAutomatic(prepared)
		if !coreauth.BlockedAdmission(r.Context()) || r.Context().Err() != nil {
			t.Fatal("trusted recheck missed new block or existing work was cancelled")
		}
		w.WriteHeader(204)
	})))
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx)
	h.ServeHTTP(rec, req)
	if rec.Code != 204 || hits != 1 || ctx.Err() != nil {
		t.Fatalf("admitted work did not finish: status=%d hits=%d err=%v", rec.Code, hits, ctx.Err())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 403 || hits != 1 {
		t.Fatalf("new admission entered downstream: status=%d hits=%d", rec.Code, hits)
	}
	now = now.Add(time.Minute)
	if coreauth.BlockedAdmission(coreauth.WithBlockAdmission(ctx, set, view)) {
		t.Fatal("HTTP-installed automatic restriction outlived its exact deadline")
	}
}
