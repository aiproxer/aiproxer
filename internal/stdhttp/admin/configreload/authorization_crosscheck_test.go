package configreload

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
)

func TestBackendExclusionAudit_DenialsHaveNoMutationRecord(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		auth   management.Authorizer
		status int
	}{
		{"unknown", stubAuthorizer{err: management.ErrNotAuthenticated}, http.StatusUnauthorized},
		{"delegate", stubAuthorizer{grant: tenantGrant("t1"), err: management.ErrForbidden}, http.StatusForbidden},
		{"legacy", nil, http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := tableHandler(t, newTableCoord(), tc.auth)
			buf := &lockedLogBuffer{}
			h.log = slog.New(slog.NewJSONHandler(buf, nil))
			req := httptest.NewRequest(http.MethodPut, BackendExclusionsPath, strings.NewReader(`{}`))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status=%d, want %d", rec.Code, tc.status)
			}
			if log := buf.String(); strings.Contains(log, "admin_backend_exclusion") || strings.Contains(log, "management-api") {
				t.Fatalf("authorization denial fabricated mutation attribution: %s", log)
			}
		})
	}
}

func TestBackendExclusionAudit_UsesAuthenticatedActor(t *testing.T) {
	t.Parallel()
	h := tableHandler(t, newTableCoord(), stubAuthorizer{grant: management.Grant{Actor: "global-operator"}})
	buf := &lockedLogBuffer{}
	h.log = slog.New(slog.NewJSONHandler(buf, nil))
	req := httptest.NewRequest(http.MethodPut, BackendExclusionsPath, strings.NewReader(`{}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid body: %d %s", rec.Code, rec.Body)
	}
	if log := buf.String(); !strings.Contains(log, `"actor":"global-operator"`) || strings.Contains(log, "management-api") {
		t.Fatalf("rejected authenticated request lost its actor: %s", log)
	}
}

type secondaryAuditAuthorizer struct {
	secondary management.Grant
	err       error
}

func (a secondaryAuditAuthorizer) Authorize(_ *http.Request, op management.Operation) (management.Grant, error) {
	if op == management.OpManageIdentity {
		return management.Grant{Actor: "identity-operator"}, nil
	}
	return a.secondary, a.err
}

func TestAdditionalAuthorizationAudit_UsesFrozenActor(t *testing.T) {
	for _, tc := range []struct {
		name      string
		secondary management.Grant
		err       error
	}{
		{"changed", management.Grant{Actor: "unaccepted-operator"}, nil},
		{"forbidden-without-grant", management.Grant{}, management.ErrForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			coord := &identityMutationTableCoord{tableCoord: newTableCoord()}
			h := tableHandler(t, coord, secondaryAuditAuthorizer{tc.secondary, tc.err})
			buf := &lockedLogBuffer{}
			h.log = slog.New(slog.NewJSONHandler(buf, nil))
			previous := slog.Default()
			slog.SetDefault(h.log)
			t.Cleanup(func() { slog.SetDefault(previous) })
			req := httptest.NewRequest(http.MethodPut, PrincipalBlocksPath+"/victim", strings.NewReader(`{"kind":"principal","terminate_live":true}`))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden || coord.puts != 0 || len(coord.blocks.List()) != 0 {
				t.Fatalf("secondary denial: status=%d mutations=%d", rec.Code, coord.puts)
			}
			if log := buf.String(); !strings.Contains(log, `"actor":"identity-operator"`) || strings.Contains(log, "unaccepted-operator") || strings.Contains(log, "admin identity block mutation") {
				t.Fatalf("secondary denial lost frozen attribution: %s", log)
			}
		})
	}
}

func TestAuthorization_LeavesIncomingRequestContextUnchanged(t *testing.T) {
	t.Parallel()
	for _, auth := range []management.Authorizer{nil, stubAuthorizer{grant: management.Grant{Actor: "global-operator"}}} {
		for _, route := range []struct{ method, path, body string }{
			{http.MethodGet, CallsPath, ""},
			{http.MethodPost, "/calls/shared/terminate", `{}`},
			{http.MethodPost, "/calls/terminate", `{}`},
			{http.MethodPost, "/calls/shared/b-legs/selected/terminate", `{}`},
			{http.MethodPut, PrincipalBlocksPath + "/victim", `{"kind":"principal","terminate_live":true}`},
		} {
			h := tableHandler(t, newTableCoord(), auth)
			req := httptest.NewRequest(route.method, route.path, strings.NewReader(route.body))
			req.Header.Set("Authorization", "Bearer global-bearer-token-0123456789")
			original := req.Context()
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code == http.StatusUnauthorized || rec.Code == http.StatusForbidden {
				t.Fatalf("not authenticated: %d", rec.Code)
			}
			if req.Context() != original {
				t.Errorf("%s %s replaced the caller's context", route.method, route.path)
			}
		}
	}
}
