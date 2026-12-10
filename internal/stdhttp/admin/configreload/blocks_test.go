package configreload

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	coreauth "github.com/aiproxer/aiproxer/internal/core/auth"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
)

type identityMutationCoordinator struct {
	ReloadCoordinator
	set   *coreauth.BlockSet
	calls int
	err   error
}

func (c *identityMutationCoordinator) IdentityBlocks() *coreauth.BlockSet { return c.set }
func (c *identityMutationCoordinator) PutIdentityBlock(_ context.Context, _ coreauth.BlockKey, _ string, _ time.Duration) (coreauth.BlockRule, error) {
	c.calls++
	return coreauth.BlockRule{}, c.err
}

func (c *identityMutationCoordinator) DeleteIdentityBlock(_ context.Context, _ coreauth.BlockKey) (bool, error) {
	c.calls++
	return false, c.err
}

func TestIdentityBlocks_DurableFailureNeverFallsBack(t *testing.T) {
	const bearer = "management-secret-abc123"
	coord := &identityMutationCoordinator{set: coreauth.NewBlockSet(nil, nil), err: errors.New("private SQL connection detail")}
	h, err := NewHandler(Options{Address: "127.0.0.1:0", AuthMode: AuthModeBearer, BearerToken: bearer}, coord)
	if err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		path := PrincipalBlocksPath + "/alice"
		if method == http.MethodDelete {
			path += "?kind=principal"
		}
		r := httptest.NewRequest(method, path, strings.NewReader(`{"kind":"principal"}`))
		r.Header.Set("Authorization", "Bearer "+bearer)
		w := httptest.NewRecorder()
		h.Mux().ServeHTTP(w, r)
		if w.Code != 503 || strings.TrimSpace(w.Body.String()) != `{"category":"admin-state-unavailable"}` {
			t.Fatalf("durable failure: %d %s", w.Code, w.Body.String())
		}
	}
	if coord.calls != 2 || len(coord.set.List()) != 0 {
		t.Fatalf("calls=%d local=%v", coord.calls, coord.set.List())
	}
}

type identityLiveCoordinator struct {
	ReloadCoordinator
	*leglifecycle.Coordinator
	set *coreauth.BlockSet
}

func (c identityLiveCoordinator) IdentityBlocks() *coreauth.BlockSet { return c.set }

func TestIdentityBlocks_FutureAdmissionAndPartialWithdrawal(t *testing.T) {
	for _, kind := range []coreauth.BlockKind{"tenant", "department"} {
		t.Run(string(kind), func(t *testing.T) {
			c := identityLiveCoordinator{Coordinator: leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{}), set: coreauth.NewBlockSet(nil, nil)}
			const bearer = "management-secret-abc123"
			h, err := NewHandler(Options{Address: "127.0.0.1:0", AuthMode: AuthModeBearer, BearerToken: bearer}, c)
			if err != nil {
				t.Fatal(err)
			}
			put := func() *httptest.ResponseRecorder {
				r := httptest.NewRequest(http.MethodPut, PrincipalBlocksPath+"/future", strings.NewReader(`{"kind":"`+string(kind)+`","terminate_live":true}`))
				r.Header.Set("Authorization", "Bearer "+bearer)
				w := httptest.NewRecorder()
				h.Mux().ServeHTTP(w, r)
				return w
			}
			if w := put(); w.Code != 200 || len(c.set.List()) != 1 || !strings.Contains(w.Body.String(), `"scopes":0`) {
				t.Fatalf("currently absent attribution cannot be blocked: %d %s", w.Code, w.Body)
			}
			live := c.StartObservedALeg("shared", false, leglifecycle.LiveFacts{Tenant: "future", Department: "future"})
			sibling := c.StartObservedALeg("shared", false, leglifecycle.LiveFacts{Tenant: "other", Department: "other"})
			defer live.End()
			defer sibling.End()
			if live.Err() != nil {
				t.Fatal("an absent live target reserved future cancellation")
			}
			_, permit, err := live.BeginBLegLaunch(t.Context(), "pending")
			if err != nil {
				t.Fatal(err)
			}
			defer permit.Abort()
			w := put()
			if w.Code != 200 || !strings.Contains(w.Body.String(), `"outcome":"installed-termination-incomplete"`) || !strings.Contains(w.Body.String(), `"partial":true`) || len(c.set.List()) != 1 || !errors.Is(live.Err(), leglifecycle.ErrOperatorTerminated) || sibling.Err() != nil {
				t.Fatalf("partial cleanup undid rule or widened withdrawal: %d %s", w.Code, w.Body)
			}
		})
	}
}

func TestBlockedCallMatcher_ExactScope(t *testing.T) {
	calls := []leglifecycle.LiveCall{
		{ALegID: "shared", LiveFacts: leglifecycle.LiveFacts{Principal: "alice", Credential: "one", Tenant: "tenant-a", Department: "dept"}},
		{ALegID: "shared", LiveFacts: leglifecycle.LiveFacts{Principal: "alice", Credential: "two", Tenant: "tenant-b", Department: "other"}},
		{ALegID: "other", LiveFacts: leglifecycle.LiveFacts{Principal: "bob", Credential: "three", Tenant: "tenant-b", Department: "dept"}},
		{ALegID: "unknown"},
	}
	for _, tc := range []struct {
		key  coreauth.BlockKey
		want []bool
	}{
		{coreauth.BlockKey{Kind: coreauth.CredentialBlock, ID: "one"}, []bool{true, false, false, false}},
		{coreauth.BlockKey{Kind: coreauth.PrincipalBlock, ID: "alice"}, []bool{true, true, false, false}},
		{coreauth.BlockKey{Kind: "tenant", ID: "tenant-a"}, []bool{true, false, false, false}},
		{coreauth.BlockKey{Kind: "department", ID: "dept"}, []bool{true, false, true, false}},
	} {
		match := blockedCallMatcher(tc.key)
		for i, call := range calls {
			if match(call) != tc.want[i] {
				t.Fatalf("wrong selection for %v call %d", tc.key, i)
			}
		}
	}
}
