package configreload

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	sdkreload "github.com/aiproxer/aiproxer/pkg/aipsdk/configreload"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

type stubCoord struct{}

func (stubCoord) Reload(context.Context, sdkreload.Trigger) sdkreload.Result {
	return sdkreload.Result{}
}
func (stubCoord) Status() sdkreload.Status { return sdkreload.Status{} }
func (stubCoord) FixedSourcePath() string  { return "test" }

type stubAuthorizer struct {
	grant management.Grant
	err   error
}

func (s stubAuthorizer) Authorize(*http.Request, management.Operation) (management.Grant, error) {
	return s.grant, s.err
}

// unknownPassAuthorizer mirrors the real delegation policy shape: recognized
// delegated credentials are denied, unknown credentials are unauthenticated
// so the control fallback keeps its own authentication stack.
type unknownPassAuthorizer struct {
	grant management.Grant
}

func (a unknownPassAuthorizer) Authorize(r *http.Request, _ management.Operation) (management.Grant, error) {
	if bearerFromAuthorization(r.Header.Get("Authorization")) == "delegate-token-abcdefghijklmnop" {
		return a.grant, management.ErrForbidden
	}
	return management.Grant{}, management.ErrNotAuthenticated
}

func TestAuthorizeOp_AttachedDenialIsForbiddenNotUnauthorized(t *testing.T) {
	t.Parallel()
	h, err := NewHandler(Options{
		Address:     "127.0.0.1:0",
		AuthMode:    AuthModeBearer,
		BearerToken: "global-bearer-token-0123456789",
		Authorizer: stubAuthorizer{
			grant: management.Grant{Actor: "tenant-a-ops", Scope: scope.Qualifier{Tenant: scope.Known("t1")}},
			err:   management.ErrForbidden,
		},
	}, stubCoord{})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, CallsPath, nil)
	req.Header.Set("Authorization", "Bearer delegate-token-abcdefghijklmnop")
	rec := httptest.NewRecorder()
	if _, ok := h.authorizeOp(rec, req, management.OpReadCalls); ok {
		t.Fatal("denied delegated operation must not authorize")
	}
	if rec.Code != http.StatusForbidden {
		t.Fatalf("denied authenticated delegate: got %d, want 403", rec.Code)
	}
}

func TestAuthorizeOp_AttachedUnknownIsUnauthorized(t *testing.T) {
	t.Parallel()
	h, err := NewHandler(Options{
		Address:     "127.0.0.1:0",
		AuthMode:    AuthModeBearer,
		BearerToken: "global-bearer-token-0123456789",
		Authorizer:  stubAuthorizer{err: management.ErrNotAuthenticated},
	}, stubCoord{})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, CallsPath, nil)
	req.Header.Set("Authorization", "Bearer wrong-token-abcdefghijklmnop")
	rec := httptest.NewRecorder()
	if _, ok := h.authorizeOp(rec, req, management.OpReadCalls); ok {
		t.Fatal("unknown credential must not authorize")
	}
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unknown credential: got %d, want 401", rec.Code)
	}
}

func TestAuthorizeOp_UnattachedLegacyPreserved(t *testing.T) {
	t.Parallel()
	h, err := NewHandler(Options{
		Address:     "127.0.0.1:0",
		AuthMode:    AuthModeBearer,
		BearerToken: "global-bearer-token-0123456789",
	}, stubCoord{})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, CallsPath, nil)
	req.Header.Set("Authorization", "Bearer global-bearer-token-0123456789")
	rec := httptest.NewRecorder()
	grant, ok := h.authorizeOp(rec, req, management.OpGlobalControl)
	if !ok || !grant.Valid() {
		t.Fatal("legacy global bearer must keep working with a valid grant")
	}
	if grant.Scope != (scope.Qualifier{}) {
		t.Fatal("legacy global grant must be unrestricted")
	}
}

func TestControlFallback_RecognizedDelegateDeniedOthersPassThrough(t *testing.T) {
	t.Parallel()
	fallback := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})
	h, err := NewHandler(Options{
		Address:        "127.0.0.1:0",
		AuthMode:       AuthModeBearer,
		BearerToken:    "global-bearer-token-0123456789",
		Authorizer:     unknownPassAuthorizer{management.Grant{Actor: "tenant-a-ops", Scope: scope.Qualifier{Tenant: scope.Known("t1")}}},
		ControlHandler: fallback,
	}, stubCoord{})
	if err != nil {
		t.Fatal(err)
	}
	delegate := httptest.NewRequest(http.MethodGet, "/control/thing", nil)
	delegate.Header.Set("Authorization", "Bearer delegate-token-abcdefghijklmnop")
	rec := httptest.NewRecorder()
	h.Mux().ServeHTTP(rec, delegate)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("recognized delegate at fallback: got %d, want 403", rec.Code)
	}
	plain := httptest.NewRequest(http.MethodGet, "/control/thing", nil)
	rec2 := httptest.NewRecorder()
	h.Mux().ServeHTTP(rec2, plain)
	if rec2.Code != http.StatusTeapot {
		t.Fatalf("nondelegated fallback caller must pass through: got %d", rec2.Code)
	}
}
