package configreload

// Task 3: delegated withdrawal must be exact. The double below models the
// approved post-Task-3 Enterprise policy (fixed scoped grant; ONLY reads and
// withdrawal allowed). It is exact: the ONLY variable under test is whether
// the handlers and coordinator honor the frozen grant. The core rows below
// were observed RED first (delegated requests withdrew through the global
// lineage unit / first-found B-leg owner without intersecting grant
// authority) and now assert the approved GREEN behavior.

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

const delegatedWithdrawToken = "delegate-withdraw-token-aaaaaaaaaaaa"

// delegatedWithdrawAuthorizer models the approved Task 3 Enterprise policy:
// one bearer maps to a fixed scoped grant, allowed OpReadCalls and
// OpWithdrawCalls, denied everything else. Unknown credentials stay
// unauthenticated.
type delegatedWithdrawAuthorizer struct {
	grant management.Grant
}

func (a delegatedWithdrawAuthorizer) Authorize(r *http.Request, op management.Operation) (management.Grant, error) {
	if bearerFromAuthorization(r.Header.Get("Authorization")) != delegatedWithdrawToken {
		return management.Grant{}, management.ErrNotAuthenticated
	}
	if op == management.OpReadCalls || op == management.OpWithdrawCalls {
		return a.grant, nil
	}
	return a.grant, management.ErrForbidden
}

func delegatedWithdrawGrant() management.Grant {
	return management.Grant{Actor: "tenant-a-ops", Scope: scope.Qualifier{Tenant: scope.Known("t1")}}
}

func delegatedWithdrawHandler(t *testing.T, coord *leglifecycle.Coordinator) *Handler {
	t.Helper()
	h, err := NewHandler(Options{
		Address:     "127.0.0.1:0",
		AuthMode:    AuthModeBearer,
		BearerToken: bulkTestBearer,
		Authorizer:  delegatedWithdrawAuthorizer{grant: delegatedWithdrawGrant()},
	}, terminationTestCoordinator{Coordinator: coord})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func delegatedWithdrawRequest(h *Handler, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+delegatedWithdrawToken)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func seedSharedALeg(t *testing.T, coord *leglifecycle.Coordinator) (own, foreign *leglifecycle.ALeg) {
	t.Helper()
	base := trustedFacts(time.Unix(2000, 0), "alice", "key-a", "t1", "d1", true, true)
	own = coord.StartObservedALeg("shared", false, base)
	if own == nil {
		t.Fatal("blocked own seed")
	}
	foreignFacts := trustedFacts(time.Unix(2000, 0), "bob", "key-b", "t2", "", true, false)
	foreign = coord.StartObservedALeg("shared", false, foreignFacts)
	if foreign == nil {
		t.Fatal("blocked foreign seed")
	}
	return own, foreign
}

// RED: a delegated A-leg terminate must withdraw ONLY grant-matching
// observations sharing that A-leg, never a foreign sibling through the
// global lineage unit.
func TestDelegatedWithdraw_ALegTerminatesOnlyAuthorizedObservations(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	h := delegatedWithdrawHandler(t, coord)
	own, foreign := seedSharedALeg(t, coord)
	defer own.End()
	defer foreign.End()

	w := delegatedWithdrawRequest(h, http.MethodPost, "/calls/shared/terminate", `{}`)
	if w.Code != http.StatusOK {
		t.Fatalf("delegated own terminate: got %d %s, want 200", w.Code, w.Body)
	}
	if own.Err() == nil {
		t.Fatal("authorized own observation was not withdrawn")
	}
	if foreign.Err() != nil {
		t.Fatalf("RED: foreign sibling canceled through the global lineage unit: %v", foreign.Err())
	}
}

// RED: delegated bulk terminate must intersect caller filters with the grant
// on the same observation; a filter matching nothing authorized is 404 and
// cancels nothing.
func TestDelegatedWithdraw_BulkFilterCannotCancelForeignSibling(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	h := delegatedWithdrawHandler(t, coord)
	own, foreign := seedSharedALeg(t, coord)
	defer own.End()
	defer foreign.End()

	w := delegatedWithdrawRequest(h, http.MethodPost, "/calls/terminate?principal=bob", `{}`)
	if w.Code != http.StatusNotFound {
		t.Fatalf("foreign-only bulk: got %d %s, want 404", w.Code, w.Body)
	}
	if own.Err() != nil || foreign.Err() != nil {
		t.Fatalf("RED: non-matching bulk canceled an execution own=%v foreign=%v", own.Err(), foreign.Err())
	}
}

// RED: an unknown-owned target is nondisclosing 404 without canceling.
func TestDelegatedWithdraw_UnknownTenantIsNotFoundWithoutCancel(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	h := delegatedWithdrawHandler(t, coord)
	unknown := coord.StartObservedALeg("stranger", false, trustedFacts(time.Unix(2000, 0), "mallory", "key-m", "", "", false, false))
	if unknown == nil {
		t.Fatal("blocked unknown seed")
	}
	defer unknown.End()

	w := delegatedWithdrawRequest(h, http.MethodPost, "/calls/stranger/terminate", `{}`)
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown target: got %d %s, want 404", w.Code, w.Body)
	}
	if unknown.Err() != nil {
		t.Fatalf("RED: unknown-owned execution canceled: %v", unknown.Err())
	}
}

// RED: a selected B-leg owned by a foreign observation is 404 even though
// another same-A-leg row qualifies — no cross-observation authority transfer.
func TestDelegatedWithdraw_SelectedBLegOwnedByForeignIsNotFound(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	h := delegatedWithdrawHandler(t, coord)
	own, foreign := seedSharedALeg(t, coord)
	defer own.End()
	defer foreign.End()
	attempt := new(bulkTestAttempt)
	if err := foreign.RegisterBLeg(t.Context(), leglifecycle.BLegHandle{ID: "selected", Attempt: attempt}); err != nil {
		t.Fatal(err)
	}

	w := delegatedWithdrawRequest(h, http.MethodPost, "/calls/shared/b-legs/selected/terminate", `{}`)
	if w.Code != http.StatusNotFound {
		t.Fatalf("RED: foreign-owned B-leg: got %d %s, want 404", w.Code, w.Body)
	}
	if attempt.cancels.Load() != 0 {
		t.Fatal("RED: foreign-owned B-leg attempt canceled")
	}
}

// RED: the same (ALegID, BLegID) owned by distinct observations (turn scopes)
// is ambiguous and must refuse, never withdraw a map-iteration winner.
func TestDelegatedWithdraw_AmbiguousBLEgOwnersRefuseRatherThanWinner(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	h := delegatedWithdrawHandler(t, coord)
	ownTurn := coord.StartObservedALeg("dupe", true, trustedFacts(time.Unix(2000, 0), "alice", "key-a", "t1", "d1", true, true))
	foreignTurn := coord.StartObservedALeg("dupe", true, trustedFacts(time.Unix(2000, 0), "bob", "key-b", "t2", "", true, false))
	if ownTurn == nil || foreignTurn == nil {
		t.Fatal("blocked turn seeds")
	}
	defer ownTurn.End()
	defer foreignTurn.End()
	ownAttempt, foreignAttempt := new(bulkTestAttempt), new(bulkTestAttempt)
	if err := ownTurn.RegisterBLeg(t.Context(), leglifecycle.BLegHandle{ID: "dupe-b", Attempt: ownAttempt}); err != nil {
		t.Fatal(err)
	}
	if err := foreignTurn.RegisterBLeg(t.Context(), leglifecycle.BLegHandle{ID: "dupe-b", Attempt: foreignAttempt}); err != nil {
		t.Fatal(err)
	}

	w := delegatedWithdrawRequest(h, http.MethodPost, "/calls/dupe/b-legs/dupe-b/terminate", `{}`)
	if w.Code != http.StatusNotFound {
		t.Fatalf("RED: ambiguous B-leg owners: got %d %s, want 404", w.Code, w.Body)
	}
	if ownAttempt.cancels.Load() != 0 || foreignAttempt.cancels.Load() != 0 {
		t.Fatal("RED: ambiguous B-leg withdrawal canceled an attempt")
	}
}

// Department grant narrows withdrawal to its own department: same-tenant
// other-department, tenant-known/department-unknown, and conflicting facts
// survive while the authorized observation is withdrawn with its exact IDs.
func TestDelegatedWithdraw_DepartmentGrantNarrowsToItsDepartment(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	base := time.Unix(2000, 0)
	own := coord.StartObservedALeg("dept", false, trustedFacts(base, "alice", "key-a", "t1", "d1", true, true))
	otherDept := coord.StartObservedALeg("dept", false, trustedFacts(base, "alice", "key-a", "t1", "d2", true, true))
	unknownDept := coord.StartObservedALeg("dept", false, trustedFacts(base, "alice", "key-a", "t1", "", true, false))
	conflict := coord.StartObservedALeg("dept", false, trustedFacts(base, "alice", "key-a", "t1", "d1", false, false))
	if own == nil || otherDept == nil || unknownDept == nil || conflict == nil {
		t.Fatal("blocked seeds")
	}
	defer own.End()
	defer otherDept.End()
	defer unknownDept.End()
	defer conflict.End()
	h, err := NewHandler(Options{
		Address:     "127.0.0.1:0",
		AuthMode:    AuthModeBearer,
		BearerToken: bulkTestBearer,
		Authorizer:  delegatedWithdrawAuthorizer{grant: departmentGrant("t1", "d1")},
	}, terminationTestCoordinator{Coordinator: coord})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/calls/dept/terminate", strings.NewReader(`{}`))
	r.Header.Set("Authorization", "Bearer "+delegatedWithdrawToken)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var result leglifecycle.TerminationResult
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil {
		t.Fatalf("department withdraw: %d %s", w.Code, w.Body)
	}
	if result.Scopes != 1 || len(result.ALegIDs) != 1 || result.ALegIDs[0] != "dept" {
		t.Fatalf("accepted identities not exactly the authorized scope: %+v", result)
	}
	if own.Err() == nil {
		t.Fatal("authorized department observation was not withdrawn")
	}
	for name, scope := range map[string]*leglifecycle.ALeg{"other-dept": otherDept, "unknown-dept": unknownDept, "conflict": conflict} {
		if scope.Err() != nil {
			t.Fatalf("%s observation canceled outside the grant: %v", name, scope.Err())
		}
	}
}

// A tenant-wide grant authorizes both of its departments but still cannot
// touch foreign or unknown observations sharing the A-leg.
func TestDelegatedWithdraw_TenantGrantCoversItsDepartmentsOnly(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	base := time.Unix(2000, 0)
	d1 := coord.StartObservedALeg("wide", false, trustedFacts(base, "alice", "key-a", "t1", "d1", true, true))
	d2 := coord.StartObservedALeg("wide", false, trustedFacts(base, "alice", "key-a", "t1", "d2", true, true))
	foreign := coord.StartObservedALeg("wide", false, trustedFacts(base, "bob", "key-b", "t2", "", true, false))
	if d1 == nil || d2 == nil || foreign == nil {
		t.Fatal("blocked seeds")
	}
	defer d1.End()
	defer d2.End()
	defer foreign.End()
	h := delegatedWithdrawHandler(t, coord)
	w := delegatedWithdrawRequest(h, http.MethodPost, "/calls/wide/terminate", `{}`)
	var result leglifecycle.TerminationResult
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Scopes != 2 {
		t.Fatalf("tenant withdraw: %d %+v %s", w.Code, result, w.Body)
	}
	if d1.Err() == nil || d2.Err() == nil {
		t.Fatal("tenant grant did not withdraw both departments")
	}
	if foreign.Err() != nil {
		t.Fatalf("foreign observation canceled: %v", foreign.Err())
	}
}

// Forged caller filters cannot widen delegated withdrawal: tenant, principal,
// credential, and cross-B-leg conjunctions outside authority are misses.
func TestDelegatedWithdraw_ForgedFiltersCannotWidenWithdrawal(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	defer seedDelegatedCalls(t, coord)()
	h := delegatedWithdrawHandler(t, coord)
	for _, query := range []string{
		"principal=bob",
		"tenant=t2",
		"principal=alice&tenant=t2",
		"department=d2&principal=bob",
		"principal=bob&backend=other&model=m2",
		"backend=target&model=m2",
		"backend=other&model=m1",
	} {
		w := delegatedWithdrawRequest(h, http.MethodPost, "/calls/terminate?"+query, `{}`)
		if w.Code != http.StatusNotFound {
			t.Fatalf("forged withdraw %s: got %d %s, want 404", query, w.Code, w.Body)
		}
	}
	// The authorized same-B-leg conjunction still withdraws exactly itself.
	w := delegatedWithdrawRequest(h, http.MethodPost, "/calls/terminate?backend=target&model=m1", `{}`)
	var result leglifecycle.TerminationResult
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Scopes != 1 {
		t.Fatalf("authorized same-B-leg withdraw: %d %+v %s", w.Code, result, w.Body)
	}
	if len(result.ALegIDs) != 1 || result.ALegIDs[0] != "multi" {
		t.Fatalf("accepted IDs not exactly the authorized observation: %+v", result)
	}
}

// A decoded session block is a second operation: delegates stay denied with
// 403 before any mutation, and the authorized work keeps running.
func TestDelegatedWithdraw_BlockSessionRequiresManageSessions(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	h := delegatedWithdrawHandler(t, coord)
	own, foreign := seedSharedALeg(t, coord)
	defer own.End()
	defer foreign.End()
	w := delegatedWithdrawRequest(h, http.MethodPost, "/calls/shared/terminate", `{"block_session":true}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("delegated block_session: got %d %s, want 403", w.Code, w.Body)
	}
	if own.Err() != nil || foreign.Err() != nil {
		t.Fatalf("denied block_session mutated own=%v foreign=%v", own.Err(), foreign.Err())
	}
}

// Delegated mutation audit attributes the frozen safe actor/scope, never the
// hardcoded global identity or credential material.
func TestDelegatedWithdraw_AuditUsesFrozenGrantActor(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	h := delegatedWithdrawHandler(t, coord)
	var audit bytes.Buffer
	h.log = slog.New(slog.NewJSONHandler(&audit, nil))
	own, foreign := seedSharedALeg(t, coord)
	defer own.End()
	defer foreign.End()
	if w := delegatedWithdrawRequest(h, http.MethodPost, "/calls/shared/terminate", `{"reason":"operator-note"}`); w.Code != http.StatusOK {
		t.Fatalf("withdraw: %d %s", w.Code, w.Body)
	}
	log := audit.String()
	for _, want := range []string{`"actor":"tenant-a-ops"`, `"tenant":"t1"`, `"outcome":"accepted"`} {
		if !strings.Contains(log, want) {
			t.Fatalf("missing audit %s: %s", want, log)
		}
	}
	for _, secret := range []string{delegatedWithdrawToken, bulkTestBearer, "operator-note"} {
		if strings.Contains(log, secret) {
			t.Fatalf("audit leaked %s", secret)
		}
	}
}

// A pending launch is canceled by delegated withdrawal of its own
// observation (partial), while the foreign sibling keeps running; a bridged
// selected B-leg withdraws exactly its own attempt and leaves the observation
// usable.
func TestDelegatedWithdraw_LaunchAndBridgeAcceptance(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	h := delegatedWithdrawHandler(t, coord)
	own, foreign := seedSharedALeg(t, coord)
	defer own.End()
	defer foreign.End()
	_, permit, err := own.BeginBLegLaunch(t.Context(), "pending", leglifecycle.LiveCandidate{Backend: "target", Model: "m1"})
	if err != nil {
		t.Fatal(err)
	}
	defer permit.Abort()
	w := delegatedWithdrawRequest(h, http.MethodPost, "/calls/shared/terminate", `{}`)
	var result leglifecycle.TerminationResult
	if w.Code != http.StatusAccepted || json.Unmarshal(w.Body.Bytes(), &result) != nil || !result.Partial || result.Scopes != 1 {
		t.Fatalf("pending withdraw: %d %+v %s", w.Code, result, w.Body)
	}
	if own.Err() == nil || foreign.Err() != nil {
		t.Fatalf("launch acceptance wrong own=%v foreign=%v", own.Err(), foreign.Err())
	}

	coord2 := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	h2 := delegatedWithdrawHandler(t, coord2)
	own2, foreign2 := seedSharedALeg(t, coord2)
	defer own2.End()
	defer foreign2.End()
	bridged, other := new(bulkTestAttempt), new(bulkTestAttempt)
	if err := own2.RegisterBLeg(t.Context(), leglifecycle.BLegHandle{ID: "bridged", Attempt: bridged}); err != nil {
		t.Fatal(err)
	}
	if err := foreign2.RegisterBLeg(t.Context(), leglifecycle.BLegHandle{ID: "other", Attempt: other}); err != nil {
		t.Fatal(err)
	}
	own2.MarkBridged("bridged")
	w = delegatedWithdrawRequest(h2, http.MethodPost, "/calls/shared/b-legs/bridged/terminate", `{}`)
	var bleg leglifecycle.BLegTerminationResult
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &bleg) != nil || !bleg.Accepted {
		t.Fatalf("bridged withdraw: %d %+v %s", w.Code, bleg, w.Body)
	}
	if bridged.cancels.Load() != 1 || other.cancels.Load() != 0 || own2.Err() != nil || foreign2.Err() != nil {
		t.Fatal("bridged withdrawal leaked beyond its own attempt")
	}
}

// Global callers keep the exact lineage compatibility wrapper: one A-leg
// target still withdraws every sibling execution on that lineage.
func TestDelegatedWithdraw_GlobalLineageCompatibilityPreserved(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	h, _ := bulkTestHandler(t, coord)
	own, foreign := seedSharedALeg(t, coord)
	defer own.End()
	defer foreign.End()
	w := bulkTestRequest(h, http.MethodPost, "/calls/shared/terminate", `{}`)
	var result leglifecycle.TerminationResult
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Scopes != 1 {
		t.Fatalf("global lineage: %d %+v %s", w.Code, result, w.Body)
	}
	// The shared ordinary A-leg lineage counts once and ends together.
	if len(result.ALegIDs) != 1 || result.ALegIDs[0] != "shared" {
		t.Fatalf("global lineage IDs: %+v", result)
	}
	if own.Err() == nil || foreign.Err() == nil {
		t.Fatal("global lineage wrapper stopped withdrawing the whole lineage")
	}
}
