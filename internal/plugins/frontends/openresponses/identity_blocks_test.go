package openresponses_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	coreauth "github.com/aiproxer/aiproxer/internal/core/auth"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openresponses"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

func TestWebSocketTurn_IdentityBlockAfterUpgrade(t *testing.T) {
	for _, q := range []scope.Qualifier{{}, {Tenant: scope.Known("tenant-a"), Department: scope.Known("shared")}} {
		t.Run(q.Tenant.Value, func(t *testing.T) {
			set := coreauth.NewBlockSet(nil, nil)
			key := coreauth.BlockKey{Kind: coreauth.CredentialBlock, ID: "key-one", Qualifier: q}
			view := scope.PrincipalScopeView{PrincipalID: scope.Known("alice"), CredentialID: scope.Known(key.ID), TenantID: q.Tenant, DepartmentID: q.Department}
			exec := &wsRouteOriginExecutor{}
			runner := openresponses.NewSessionRunner(openresponses.SessionRunnerConfig{Executor: exec, ResponseIDSource: deterministicResponseMetadata{id: "resp_block", now: time.Unix(1_700_000_400, 0)}, ResponseClock: deterministicResponseMetadata{id: "resp_block", now: time.Unix(1_700_000_400, 0)}, DefaultRouteSelector: "stub:model", RoutePrefixes: []string{"stub"}})
			handler := openresponses.NewWebSocketHandler(openresponses.WebSocketHandlerConfig{AllowUnauthenticated: true, Config: wsTestConfig(nil), Runner: runner})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				handler.ServeHTTP(w, r.WithContext(coreauth.WithBlockAdmission(r.Context(), set, view)))
			}))
			t.Cleanup(srv.Close)
			conn := wsDial(t, srv, nil)
			defer func() { _ = conn.Close() }()
			if _, err := set.Put(key, "", 0); err != nil {
				t.Fatal(err)
			}
			wsText(t, conn, `{"type":"response.create","model":"stub:model","input":"blocked"}`)
			frames := wsReadUntilTerminal(t, conn, 3*time.Second)
			if len(frames) != 1 || frames[0].data["type"] != "error" || frames[0].data["status"] != float64(403) {
				t.Fatalf("unexpected denial: %+v", frames)
			}
			exec.mu.Lock()
			n := len(exec.origins)
			exec.mu.Unlock()
			if n != 0 {
				t.Fatal("blocked turn executed")
			}
			set.Delete(key)
			wsText(t, conn, `{"type":"response.create","model":"stub:model","input":"allowed"}`)
			wsReadUntilTerminal(t, conn, 3*time.Second)
			exec.mu.Lock()
			defer exec.mu.Unlock()
			if len(exec.origins) != 1 {
				t.Fatal("unblocked turn did not execute")
			}
		})
	}
}

// A denied continuation turn is still a 4xx failure of a turn that referenced a
// connection-local parent, so the parent is evicted exactly like every other
// classified rejection. Unblocking must not revive it, and unrelated cached
// parents stay continuable.
func TestWebSocketContinuation_BlockedTurnEvictsReferencedParent(t *testing.T) {
	set := coreauth.NewBlockSet(nil, nil)
	key := coreauth.BlockKey{Kind: coreauth.CredentialBlock, ID: "continuation-key"}
	view := scope.PrincipalScopeView{PrincipalID: scope.Known("alice"), CredentialID: scope.Known(key.ID)}
	exec := &wsTurnExecutor{streams: []aipapi.EventStream{
		successStream("referenced-answer"),
		successStream("retained-answer"),
		successStream("after-unblock-answer"),
	}}
	var captured *trackingLocalStore
	lc := defaultLocalContinuation()
	lc.StoreFactory = func(storeScope aipcont.Scope) aipcont.Store {
		inner := openresponses.NewWSLocalStore(storeScope, lc.Limits)
		captured = &trackingLocalStore{Store: inner}
		return captured
	}
	srv, _ := newWSContinuationServerAdmitting(t, exec, &seqIDs{now: time.Unix(1_700_005_000, 0)}, lc, func(r *http.Request) *http.Request {
		return r.WithContext(coreauth.WithBlockAdmission(r.Context(), set, view))
	})
	conn := wsDial(t, srv, nil)
	defer func() { _ = conn.Close() }()

	// Two cached parents: the blocked turn references one of them.
	wsText(t, conn, `{"type":"response.create","model":"gpt-4o","input":"first"}`)
	referenced := wsResponseID(t, wsReadUntilTerminal(t, conn, 3*time.Second))
	wsText(t, conn, `{"type":"response.create","model":"gpt-4o","input":"second"}`)
	retained := wsResponseID(t, wsReadUntilTerminal(t, conn, 3*time.Second))
	if captured == nil {
		t.Fatal("connection-local store was not allocated")
	}

	if _, err := set.Put(key, "", 0); err != nil {
		t.Fatal(err)
	}
	wsText(t, conn, `{"type":"response.create","model":"gpt-4o","previous_response_id":"`+referenced+`","input":"denied"}`)
	denied := wsReadUntilTerminal(t, conn, 3*time.Second)
	if len(denied) != 1 || denied[0].data["status"] != float64(http.StatusForbidden) {
		t.Fatalf("blocked continuation frames=%v, want one 403 error envelope", frameTypes(denied))
	}
	if exec.count() != 2 {
		t.Fatalf("blocked continuation reached the executor: calls=%d", exec.count())
	}
	if !captured.deleted(referenced) {
		t.Fatalf("blocked continuation did not evict %q", referenced)
	}

	// A blocked malformed frame carries no usable reference: it is still refused
	// and evicts nothing.
	deletes := captured.deleteCount()
	wsText(t, conn, `not-json`)
	malformed := wsReadUntilTerminal(t, conn, 3*time.Second)
	if len(malformed) != 1 || malformed[0].data["status"] != float64(http.StatusForbidden) {
		t.Fatalf("blocked malformed frame frames=%v, want one 403 error envelope", frameTypes(malformed))
	}
	if captured.deleteCount() != deletes {
		t.Fatal("blocked malformed frame evicted a parent")
	}

	set.Delete(key)
	wsText(t, conn, `{"type":"response.create","model":"gpt-4o","previous_response_id":"`+referenced+`","input":"retry"}`)
	retry := wsReadTextFrame(t, conn, 3*time.Second)
	if code, _ := wsErrorEnvelope(t, retry); code != "previous_response_not_found" {
		t.Fatalf("post-eviction code=%q, want previous_response_not_found", code)
	}
	if exec.count() != 2 {
		t.Fatalf("evicted parent reached the executor: calls=%d", exec.count())
	}

	wsText(t, conn, `{"type":"response.create","model":"gpt-4o","previous_response_id":"`+retained+`","input":"unrelated"}`)
	frames := wsReadUntilTerminal(t, conn, 3*time.Second)
	if !containsDelta(frames, "after-unblock-answer") {
		t.Fatalf("unrelated cached parent did not continue: %v", frameTypes(frames))
	}
}
