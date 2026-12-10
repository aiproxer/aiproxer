package configreload

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	coreauth "github.com/aiproxer/aiproxer/internal/core/auth"
	coregeoip "github.com/aiproxer/aiproxer/internal/core/geoip"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

// tableCoord mounts every protected route with inert stubs: authorization
// runs before any coordinator work, so a deny policy never touches these.
type tableCoord struct {
	stubCoord
	blocks *coreauth.BlockSet
	ips    *coregeoip.IPBlocks
}

func newTableCoord() *tableCoord {
	return &tableCoord{
		blocks: coreauth.NewBlockSet(time.Now, func() {}),
		ips:    coregeoip.NewIPBlocks(time.Now),
	}
}

func (c *tableCoord) LiveCalls() []leglifecycle.LiveCall { return nil }

func (c *tableCoord) CallVisibility(context.Context, bool) (leglifecycle.VisibilityView, error) {
	return leglifecycle.VisibilityView{}, nil
}

func (c *tableCoord) TerminateLineage(context.Context, string, func() error) (leglifecycle.TerminationResult, error) {
	return leglifecycle.TerminationResult{}, nil
}

func (c *tableCoord) TerminateBLeg(context.Context, string, string) (leglifecycle.BLegTerminationResult, error) {
	return leglifecycle.BLegTerminationResult{}, nil
}

func (c *tableCoord) TerminateExecutions(context.Context, func(leglifecycle.LiveCall) bool) (leglifecycle.TerminationResult, error) {
	return leglifecycle.TerminationResult{}, nil
}

func (c *tableCoord) IdentityBlocks() *coreauth.BlockSet { return c.blocks }

func (c *tableCoord) BackendStates(context.Context) ([]BackendState, error) { return nil, nil }

func (c *tableCoord) SetBackendDisabled(context.Context, string, bool, string, string) (bool, error) {
	return false, nil
}

func (c *tableCoord) BackendExclusions(context.Context) (BackendExclusionList, error) {
	return BackendExclusionList{}, nil
}

func (c *tableCoord) SetBackendExclusion(context.Context, BackendExclusionRule, bool, string) (BackendExclusionList, bool, error) {
	return BackendExclusionList{}, false, nil
}

func (c *tableCoord) SessionBlocks() []leglifecycle.SessionBlock { return nil }

func (c *tableCoord) RemoveSessionBlockQualified(leglifecycle.SessionBlockKey) bool { return false }

func (c *tableCoord) IPBlocks() *coregeoip.IPBlocks { return c.ips }

// recordingAuthorizer records every operation the live dispatch asks about.
// Deny mode authenticates the delegate grant and denies every operation, the
// Task 1 Enterprise posture; allow mode grants one fixed operation set.
type recordingAuthorizer struct {
	mu             sync.Mutex
	ops            []management.Operation
	deny           bool
	allow          map[management.Operation]bool
	grant          management.Grant
	secondaryGrant *management.Grant
	global         string
}

func denyRecordingAuthorizer() *recordingAuthorizer {
	return &recordingAuthorizer{
		deny: true,
		grant: management.Grant{
			Actor: "tenant-a-ops",
			Scope: scope.Qualifier{Tenant: scope.Known("t1")},
		},
	}
}

func (a *recordingAuthorizer) Authorize(r *http.Request, op management.Operation) (management.Grant, error) {
	a.mu.Lock()
	a.ops = append(a.ops, op)
	a.mu.Unlock()
	if a.deny {
		return a.grant, management.ErrForbidden
	}
	if a.global != "" && bearerFromAuthorization(r.Header.Get("Authorization")) == a.global {
		return management.Grant{Actor: "management-api"}, nil
	}
	if a.allow[op] {
		if op == management.OpWithdrawCalls && a.secondaryGrant != nil {
			return *a.secondaryGrant, nil
		}
		return a.grant, nil
	}
	return a.grant, management.ErrForbidden
}

func (a *recordingAuthorizer) recorded() []management.Operation {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]management.Operation(nil), a.ops...)
}

func tableHandler(t *testing.T, coord ReloadCoordinator, authorizer management.Authorizer) *Handler {
	t.Helper()
	h, err := NewHandler(Options{
		Address:        "127.0.0.1:0",
		AuthMode:       AuthModeBearer,
		BearerToken:    "global-bearer-token-0123456789",
		Authorizer:     authorizer,
		ControlHandler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
	}, coord)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// TestRouteTable_OperationsOnLiveDispatch proves the route-to-operation table
// on actual Handler/Mux dispatch: every primary route authorizes with its
// bound operation, and the fallback path authorizes as control_fallback. The
// deny policy returns 403 for the delegate on all of them.
func TestRouteTable_OperationsOnLiveDispatch(t *testing.T) {
	t.Parallel()
	routes := []struct {
		method, path string
		body         string
		want         management.Operation
	}{
		{http.MethodPost, ReloadPath, "", management.OpGlobalControl},
		{http.MethodGet, StatusPath, "", management.OpGlobalControl},
		{http.MethodGet, CallsPath, "", management.OpReadCalls},
		{http.MethodGet, CallSessionsPath, "", management.OpReadCalls},
		{http.MethodGet, CallsWatchPath, "", management.OpReadCalls},
		{http.MethodGet, BackendsPath, "", management.OpGlobalControl},
		{http.MethodGet, BackendExclusionsPath, "", management.OpGlobalControl},
		{http.MethodPut, PrincipalBlocksPath + "/some-id", `{"kind":"principal"}`, management.OpManageIdentity},
		{http.MethodGet, SessionBlocksPath, "", management.OpManageSessions},
		{http.MethodGet, IPBlocksPath, "", management.OpGlobalControl},
		{http.MethodPost, CallsPath + "/abc/terminate", `{"reason":"done"}`, management.OpWithdrawCalls},
		{http.MethodPost, CallsPath + "/terminate", `{"reason":"done"}`, management.OpWithdrawCalls},
		{http.MethodPost, CallsPath + "/a1/b-legs/b1/terminate", `{"reason":"done"}`, management.OpWithdrawCalls},
		{http.MethodGet, "/control/thing", "", management.OpControlFallback},
	}
	for _, route := range routes {
		t.Run(route.method+" "+route.path, func(t *testing.T) {
			t.Parallel()
			auth := denyRecordingAuthorizer()
			h := tableHandler(t, newTableCoord(), auth)
			var req *http.Request
			if route.body == "" {
				req = httptest.NewRequest(route.method, route.path, nil)
			} else {
				req = httptest.NewRequest(route.method, route.path, strings.NewReader(route.body))
			}
			req.Header.Set("Authorization", "Bearer delegate-token-abcdefghijklmnop")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("%s %s delegate: got %d, want 403", route.method, route.path, rec.Code)
			}
			ops := auth.recorded()
			if len(ops) != 1 || ops[0] != route.want {
				t.Fatalf("%s %s: recorded ops %q, want exactly [%q]", route.method, route.path, ops, route.want)
			}
		})
	}
}

// TestRouteTable_GlobalKeepsExistingOperations proves the attached deny
// policy does not disturb the global bearer on the sampled global routes.
func TestRouteTable_GlobalKeepsExistingOperations(t *testing.T) {
	t.Parallel()
	auth := denyRecordingAuthorizer()
	auth.deny = false
	auth.global = "global-bearer-token-0123456789"
	h := tableHandler(t, newTableCoord(), auth)
	for _, path := range []string{StatusPath, CallsPath} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer global-bearer-token-0123456789")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s global: got %d, want 200", path, rec.Code)
		}
	}
}

type identityMutationTableCoord struct {
	*tableCoord
	puts int
}

func (c *identityMutationTableCoord) PutIdentityBlock(_ context.Context, key coreauth.BlockKey, reason string, ttl time.Duration) (coreauth.BlockRule, error) {
	c.puts++
	return c.blocks.Put(key, reason, ttl)
}

func (c *identityMutationTableCoord) DeleteIdentityBlock(_ context.Context, key coreauth.BlockKey) (bool, error) {
	return c.blocks.Delete(key), nil
}

// Identity and session block control are qualified owned operations, covered
// by the owned-control tests. Scoped grants stay refused here for every
// operation this slice does not qualify.
func TestScopedGrant_UnqualifiedOperationsRefused(t *testing.T) {
	t.Parallel()
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, StatusPath},
		{http.MethodGet, IPBlocksPath},
		{http.MethodGet, BackendsPath},
		{http.MethodGet, BackendExclusionsPath},
		{http.MethodPost, ReloadPath},
	} {
		t.Run(route.method+" "+route.path, func(t *testing.T) {
			coord := newTableCoord()
			key := coreauth.BlockKey{Kind: coreauth.PrincipalBlock, ID: "victim"}
			if _, err := coord.blocks.Put(key, "", 0); err != nil {
				t.Fatal(err)
			}
			h := tableHandler(t, coord, stubAuthorizer{grant: tenantGrant("t1")})
			req := httptest.NewRequest(route.method, route.path, nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Errorf("scoped grant reached unqualified operation: %d %s", rec.Code, rec.Body)
			}
			if strings.Contains(rec.Body.String(), "victim") || len(coord.blocks.List()) != 1 {
				t.Fatal("global rule disclosed or mutated")
			}
		})
	}
}

func TestScopedGrant_TerminateAndBlockStaysContained(t *testing.T) {
	t.Parallel()
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	own, foreign := seedSharedALeg(t, coord)
	defer own.End()
	defer foreign.End()
	grant := tenantGrant("t1")
	h := tableHandler(t, terminationTestCoordinator{Coordinator: coord}, stubAuthorizer{grant: grant})
	req := httptest.NewRequest(http.MethodPost, "/calls/shared/terminate", strings.NewReader(`{"block_session":true}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("scoped terminate-and-block: %d %s", rec.Code, rec.Body)
	}
	if !errors.Is(own.Err(), leglifecycle.ErrOperatorTerminated) || foreign.Err() != nil {
		t.Fatal("scoped terminate-and-block withdrew the wrong work")
	}
	if blocks := coord.SessionBlocks(); len(blocks) != 1 || blocks[0].Qualifier != grant.Scope || coord.SessionBlocked("shared") {
		t.Fatal("scoped terminate-and-block installed global authority")
	}
}

func TestRouteTable_SecondaryPermissionOnLiveDispatch(t *testing.T) {
	t.Parallel()
	for _, storage := range []string{"local", "mutator"} {
		for _, tc := range []struct {
			name      string
			secondary *management.Grant
		}{
			{"denied", nil},
			{"changed-actor", &management.Grant{Actor: "other-operator"}},
			{"changed-scope", &management.Grant{Actor: "identity-operator", Scope: scope.Qualifier{Tenant: scope.Known("t1")}}},
		} {
			t.Run(tc.name+"-"+storage, func(t *testing.T) {
				auth := &recordingAuthorizer{
					grant: management.Grant{Actor: "identity-operator"}, secondaryGrant: tc.secondary,
					allow: map[management.Operation]bool{management.OpManageIdentity: true, management.OpWithdrawCalls: tc.secondary != nil},
				}
				base := newTableCoord()
				mutations := &identityMutationTableCoord{tableCoord: base}
				var coord ReloadCoordinator = base
				if storage == "mutator" {
					coord = mutations
				}
				h := tableHandler(t, coord, auth)
				req := httptest.NewRequest(http.MethodPut, PrincipalBlocksPath+"/some-id", strings.NewReader(`{"kind":"principal","terminate_live":true}`))
				req.Header.Set("Authorization", "Bearer identity-token-abcdefghijklmnop")
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code != http.StatusForbidden {
					t.Fatalf("secondary denial: got %d, want 403", rec.Code)
				}
				if mutations.puts != 0 || len(base.blocks.List()) != 0 {
					t.Fatalf("refused combined request mutated admission: puts=%d rules=%v", mutations.puts, base.blocks.List())
				}
				ops := auth.recorded()
				if len(ops) != 2 || ops[0] != management.OpManageIdentity || ops[1] != management.OpWithdrawCalls {
					t.Fatalf("secondary permission sequence: got %q, want [manage_identity withdraw_calls]", ops)
				}
			})
		}
	}
}
