package configreload

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

// enterpriseDenyPolicy is a test-only stand-in for the Enterprise Task-1
// policy: the global bearer keeps full authority while any recognized
// delegated credential authenticates to a valid scoped grant and is denied.
type enterpriseDenyPolicy struct {
	global string
	token  string
	grant  management.Grant
}

func (p enterpriseDenyPolicy) Authorize(r *http.Request, _ management.Operation) (management.Grant, error) {
	got := bearerFromAuthorization(r.Header.Get("Authorization"))
	switch got {
	case p.global:
		return management.Grant{Actor: "management-api"}, nil
	case p.token:
		return p.grant, management.ErrForbidden
	default:
		return management.Grant{}, management.ErrNotAuthenticated
	}
}

func startDenyListener(t *testing.T) (addr string, shutdown func()) {
	t.Helper()
	const global = "listener-global-bearer-0123456789"
	const delegated = "listener-delegate-token-abcdefgh"
	policy := enterpriseDenyPolicy{
		global: global,
		token:  delegated,
		grant: management.Grant{
			Actor: "tenant-a-ops",
			Scope: scope.Qualifier{Tenant: scope.Known("t1")},
		},
	}
	srv, err := New(Options{
		Address:     "127.0.0.1:0",
		AuthMode:    AuthModeBearer,
		BearerToken: global,
		Authorizer:  policy,
	}, stubCoord{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	get := func(token string) int {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+srv.Addr()+StatusPath, nil)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if got := get(global); got != http.StatusOK {
		t.Fatalf("global bearer on attached listener: got %d, want 200", got)
	}
	if got := get(delegated); got != http.StatusForbidden {
		t.Fatalf("recognized delegate on global route: got %d, want 403", got)
	}
	if got := get("unknown-token-zzzzzzzzzzzzzz"); got != http.StatusUnauthorized {
		t.Fatalf("unknown credential: got %d, want 401", got)
	}
	if got := get(""); got != http.StatusUnauthorized {
		t.Fatalf("missing credential: got %d, want 401", got)
	}
	return srv.Addr(), func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAttachedAuthorizer_MissingBearerRefuses(t *testing.T) {
	t.Setenv(AddressEnv, "127.0.0.1:0")
	t.Setenv(TokenEnv, "")
	fixture := newMultiUserFixture(nil)
	srv, err := StartFromEnvironmentWithAuthorizer(t.Context(), fixture.Config, fixture.Logger, stubCoord{}, nil, stubAuthorizer{})
	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}
	if err == nil {
		t.Fatal("explicitly enabled attached authorizer silently disabled without a bearer")
	}
}

func TestAttachedListener_GlobalAllowedDelegatesDenied(t *testing.T) {
	t.Parallel()
	_, shutdown := startDenyListener(t)
	shutdown()
}

func TestAttachedListener_RestartRetainsAuthority(t *testing.T) {
	t.Parallel()
	const global = "listener-global-bearer-0123456789"
	const delegated = "listener-delegate-token-abcdefgh"
	policy := enterpriseDenyPolicy{
		global: global,
		token:  delegated,
		grant: management.Grant{
			Actor: "tenant-a-ops",
			Scope: scope.Qualifier{Tenant: scope.Known("t1")},
		},
	}
	srv, err := New(Options{
		Address:     "127.0.0.1:0",
		AuthMode:    AuthModeBearer,
		BearerToken: global,
		Authorizer:  policy,
	}, stubCoord{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	get := func(addr, token string) int {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+StatusPath, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	for incarnation := 0; incarnation < 2; incarnation++ {
		if err := srv.Start(ctx); err != nil {
			t.Fatal(err)
		}
		addr := srv.Addr()
		if addr == "" {
			t.Fatal("listener has no address after Start")
		}
		if got := get(addr, delegated); got != http.StatusForbidden {
			t.Fatalf("incarnation %d: delegate got %d, want 403", incarnation, got)
		}
		if got := get(addr, global); got != http.StatusOK {
			t.Fatalf("incarnation %d: global got %d, want 200", incarnation, got)
		}
		shutdownCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		if err := srv.Shutdown(shutdownCtx); err != nil {
			cancel()
			t.Fatal(err)
		}
		cancel()
	}
}
