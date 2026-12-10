package configreload

import (
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

func remediationHandler(t *testing.T, authorizer management.Authorizer, fallback http.Handler) *Handler {
	t.Helper()
	h, err := NewHandler(Options{
		Address:        "127.0.0.1:0",
		AuthMode:       AuthModeBearer,
		BearerToken:    "global-bearer-token-0123456789",
		Authorizer:     authorizer,
		ControlHandler: fallback,
	}, stubCoord{})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestRemediation_ControlFallbackInvalidGrantFailsClosed(t *testing.T) {
	t.Parallel()
	called := false
	fallback := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusTeapot)
	})
	h := remediationHandler(t, stubAuthorizer{}, fallback)
	req := httptest.NewRequest(http.MethodGet, "/control/thing", nil)
	req.Header.Set("Authorization", "Bearer delegate-token-abcdefghijklmnop")
	rec := httptest.NewRecorder()
	h.Mux().ServeHTTP(rec, req)
	if called {
		t.Fatal("invalid successful grant must never reach the fallback's own auth stack")
	}
	if rec.Code != http.StatusForbidden {
		t.Fatalf("invalid successful grant at fallback: got %d, want 403", rec.Code)
	}
}

func TestRemediation_ControlFallbackPolicyErrorFailsClosed(t *testing.T) {
	t.Parallel()
	called := false
	fallback := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusTeapot)
	})
	h := remediationHandler(t, stubAuthorizer{
		grant: management.Grant{Actor: "tenant-a-ops", Scope: scope.Qualifier{Tenant: scope.Known("t1")}},
		err:   errors.New("policy store unavailable"),
	}, fallback)
	req := httptest.NewRequest(http.MethodGet, "/control/thing", nil)
	req.Header.Set("Authorization", "Bearer delegate-token-abcdefghijklmnop")
	rec := httptest.NewRecorder()
	h.Mux().ServeHTTP(rec, req)
	if called {
		t.Fatal("unexpected policy error must fail closed before the fallback runs")
	}
	if rec.Code != http.StatusForbidden {
		t.Fatalf("policy error at fallback: got %d, want 403", rec.Code)
	}
}

func TestRemediation_AuthorizeOpForbiddenPreservesValidGrant(t *testing.T) {
	t.Parallel()
	h := remediationHandler(t, stubAuthorizer{
		grant: management.Grant{Actor: "tenant-a-ops", Scope: scope.Qualifier{Tenant: scope.Known("t1")}},
		err:   management.ErrForbidden,
	}, nil)
	req := httptest.NewRequest(http.MethodGet, CallsPath, nil)
	req.Header.Set("Authorization", "Bearer delegate-token-abcdefghijklmnop")
	rec := httptest.NewRecorder()
	grant, ok := h.authorizeOp(rec, req, management.OpReadCalls)
	if ok {
		t.Fatal("denied delegated operation must not authorize")
	}
	if rec.Code != http.StatusForbidden {
		t.Fatalf("denied authenticated delegate: got %d, want 403", rec.Code)
	}
	if !grant.Valid() || grant.Actor != "tenant-a-ops" || grant.Scope.Tenant.Value != "t1" {
		t.Fatalf("denial must preserve the validated grant for attribution: %+v", grant)
	}
}

func TestRemediation_AuthorizeOpInvalidGrantFailsClosed(t *testing.T) {
	t.Parallel()
	h := remediationHandler(t, stubAuthorizer{}, nil)
	req := httptest.NewRequest(http.MethodGet, CallsPath, nil)
	req.Header.Set("Authorization", "Bearer delegate-token-abcdefghijklmnop")
	rec := httptest.NewRecorder()
	grant, ok := h.authorizeOp(rec, req, management.OpReadCalls)
	if ok {
		t.Fatal("invalid grant must not authorize")
	}
	if rec.Code != http.StatusForbidden {
		t.Fatalf("invalid grant: got %d, want 403", rec.Code)
	}
	if grant.Valid() {
		t.Fatalf("invalid grant must not be preserved as attribution: %+v", grant)
	}
}

type lockedLogBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *lockedLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func auditLoggedHandler(t *testing.T, authorizer management.Authorizer) (*Handler, *lockedLogBuffer) {
	t.Helper()
	h := remediationHandler(t, authorizer, nil)
	buf := &lockedLogBuffer{}
	h.log = slog.New(slog.NewJSONHandler(buf, nil))
	return h, buf
}

func TestRemediation_DenialAuditAttributesSafeIdentity(t *testing.T) {
	t.Parallel()
	const token = "audit-delegate-token-abcdefghijklmnop"
	h, buf := auditLoggedHandler(t, stubAuthorizer{
		grant: management.Grant{Actor: "tenant-a-ops", Scope: scope.Qualifier{Tenant: scope.Known("t1"), Department: scope.Known("d1")}},
		err:   management.ErrForbidden,
	})
	req := httptest.NewRequest(http.MethodGet, CallsPath, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	if _, ok := h.authorizeOp(rec, req, management.OpReadCalls); ok {
		t.Fatal("denied delegated operation must not authorize")
	}
	out := buf.String()
	for _, want := range []string{`"outcome":"forbidden"`, `"operation":"read_calls"`, "tenant-a-ops", `"t1"`, `"d1"`} {
		if !strings.Contains(out, want) {
			t.Fatalf("denial audit must carry %s, got %s", want, out)
		}
	}
	if strings.Contains(out, token) {
		t.Fatalf("denial audit must never carry token bytes: %s", out)
	}
}

func TestWithdrawalDenial_NoMutationAudit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		authorizer management.Authorizer
		status     int
	}{
		{"unknown", stubAuthorizer{err: management.ErrNotAuthenticated}, http.StatusUnauthorized},
		{"delegate", stubAuthorizer{grant: tenantGrant("t1"), err: management.ErrForbidden}, http.StatusForbidden},
		{"legacy-unknown", nil, http.StatusUnauthorized},
	} {
		for _, path := range []string{"/calls/terminate", "/calls/shared/b-legs/selected/terminate"} {
			t.Run(tc.name+path, func(t *testing.T) {
				h := tableHandler(t, newTableCoord(), tc.authorizer)
				buf := &lockedLogBuffer{}
				h.log = slog.New(slog.NewJSONHandler(buf, nil))
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
				req.Header.Set("Authorization", "Bearer unknown-token-zzzzzzzzzzzzzzzz")
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code != tc.status {
					t.Fatalf("denied withdrawal: %d %s", rec.Code, rec.Body)
				}
				log := buf.String()
				if strings.Contains(log, "management-api") || strings.Contains(log, "management bulk call termination") || strings.Contains(log, "management b-leg termination") || strings.Contains(log, "unknown-token") {
					t.Fatalf("denied withdrawal emitted fabricated mutation attribution: %s", log)
				}
				if tc.authorizer != nil && !strings.Contains(log, "management authorization denial") {
					t.Fatal("authorization denial audit missing")
				}
			})
		}
	}
}

func TestRemediation_DenialAuditFabricatesNoActor(t *testing.T) {
	t.Parallel()
	const token = "audit-unknown-token-zzzzzzzzzzzzzzzz"
	for _, authorizer := range []management.Authorizer{
		stubAuthorizer{},
		stubAuthorizer{err: management.ErrNotAuthenticated},
	} {
		h, buf := auditLoggedHandler(t, authorizer)
		req := httptest.NewRequest(http.MethodGet, CallsPath, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		if _, ok := h.authorizeOp(rec, req, management.OpReadCalls); ok {
			t.Fatal("unknown credential must not authorize")
		}
		out := buf.String()
		if strings.Contains(out, `"actor"`) || strings.Contains(out, token) {
			t.Fatalf("unknown/invalid denial must carry no actor and no secret: %s", out)
		}
	}
}
