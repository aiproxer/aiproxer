package configreload

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

// delegatedReadToken is the bearer recognized by the RED authorizer below.
// It carries no authority by itself; the authorizer maps it to a fixed grant.
const delegatedReadToken = "delegate-read-token-aaaaaaaaaaaaaaaa"

// delegatedReadAuthorizer is the RED/GREEN seam double: it behaves like the
// real Enterprise policy will after Task 2 — a fixed scoped grant allowed
// OpReadCalls and denied everything else. The ONLY variable under test is
// whether readers honor the frozen grant; the authorizer itself is exact.
type delegatedReadAuthorizer struct {
	grant management.Grant
}

func (a delegatedReadAuthorizer) Authorize(r *http.Request, op management.Operation) (management.Grant, error) {
	if bearerFromAuthorization(r.Header.Get("Authorization")) != delegatedReadToken {
		return management.Grant{}, management.ErrNotAuthenticated
	}
	if op == management.OpReadCalls {
		return a.grant, nil
	}
	return a.grant, management.ErrForbidden
}

// globalVisibilityGrant mirrors the unrestricted grant authorizeOp freezes
// for legacy/global callers (zero scope is identity). Existing tests pass it
// where a frozen grant is required; delegated tests use scoped grants.
var globalVisibilityGrant = management.Grant{Actor: "management-api"}

func tenantGrant(tenant string) management.Grant {
	return management.Grant{Actor: "tenant-a-ops", Scope: scope.Qualifier{Tenant: scope.Known(tenant)}}
}

func departmentGrant(tenant, department string) management.Grant {
	return management.Grant{Actor: "tenant-a-d1-ops", Scope: scope.Qualifier{Tenant: scope.Known(tenant), Department: scope.Known(department)}}
}

func delegatedHandler(t *testing.T, coord ReloadCoordinator, grant management.Grant) *Handler {
	t.Helper()
	h, err := NewHandler(Options{
		Address:     "127.0.0.1:0",
		AuthMode:    AuthModeBearer,
		BearerToken: bulkTestBearer,
		Authorizer:  delegatedReadAuthorizer{grant: grant},
	}, coord)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func delegatedGet(h *Handler, path string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.Header.Set("Authorization", "Bearer "+delegatedReadToken)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// trustedFacts builds production-shaped attribution: knownness travels with
// the strings exactly as runtime.liveFacts emits them.
func trustedFacts(start time.Time, principal, credential, tenant, department string, tenantKnown, departmentKnown bool) leglifecycle.LiveFacts {
	return leglifecycle.LiveFacts{
		StartedAt: start, Frontend: "http", Agent: "pi",
		Principal: principal, Credential: credential,
		Tenant: tenant, Department: department,
		TenantKnown: tenantKnown, DepartmentKnown: departmentKnown,
	}
}

func seedDelegatedCalls(t *testing.T, coord *leglifecycle.Coordinator) func() {
	t.Helper()
	base := time.Unix(1000, 0)
	// Tenant t1, two departments; tenant t2; unknown; known-empty tenant;
	// conflicting/redacted tenant string without knownness.
	seeds := []struct {
		id                                        string
		principal, credential, tenant, department string
		tenantKnown, departmentKnown              bool
	}{
		{"a-one", "alice", "key-a", "t1", "d1", true, true},
		{"a-two", "alice", "key-a", "t1", "d2", true, true},
		{"b-one", "bob", "key-b", "t2", "d1", true, true},
		{"unknown-one", "mallory", "key-m", "", "", false, false},
		{"empty-one", "erin", "key-e", "", "d1", true, true},
		{"conflict-one", "trudy", "key-t", "t1", "d1", false, false},
		{"shared-a", "alice", "key-a", "t1", "d1", true, true},
		{"shared-b", "bob", "key-b", "t2", "", true, false},
	}
	var cleanups []func()
	for i, s := range seeds {
		facts := trustedFacts(base.Add(time.Duration(i)*time.Second), s.principal, s.credential, s.tenant, s.department, s.tenantKnown, s.departmentKnown)
		obs := coord.StartObservedALeg(s.id, false, facts)
		if obs == nil {
			t.Fatalf("blocked seed %s", s.id)
		}
		cleanups = append(cleanups, obs.End)
	}
	// Same-B-leg counterexample: one observation owns (target,m1)+(other,m2).
	multi := coord.StartObservedALeg("multi", false, trustedFacts(base.Add(time.Hour), "alice", "key-a", "t1", "d1", true, true))
	if multi == nil {
		t.Fatal("blocked multi seed")
	}
	cleanups = append(cleanups, multi.End)
	for _, b := range []struct{ id, backend, model string }{{"first", "target", "m1"}, {"second", "other", "m2"}} {
		_, permit, err := multi.BeginBLegLaunch(t.Context(), b.id, leglifecycle.LiveCandidate{Backend: b.backend, Model: b.model})
		if err != nil {
			t.Fatal(err)
		}
		if result, err := permit.Commit(new(bulkTestAttempt)); err != nil || result.Canceled {
			t.Fatalf("commit: %+v", err)
		}
	}
	return func() {
		for _, fn := range cleanups {
			fn()
		}
	}
}

// staticVisibilityCoord serves a fixed cluster view with two sources so
// source-identity and coverage behavior is deterministic.
type staticVisibilityCoord struct {
	terminationTestCoordinator
	calls []leglifecycle.LiveCall
	view  leglifecycle.VisibilityView
}

func (c staticVisibilityCoord) LiveCalls() []leglifecycle.LiveCall { return c.calls }
func (c staticVisibilityCoord) CallVisibility(ctx context.Context, cluster bool) (leglifecycle.VisibilityView, error) {
	return c.view, nil
}

func delegatedView(now time.Time) leglifecycle.VisibilityView {
	activeA := leglifecycle.ObservationValue{ID: 11, Call: leglifecycle.LiveCall{ALegID: "a-leg", LiveFacts: trustedFacts(now.Add(-time.Minute), "alice", "key-a", "t1", "d1", true, true)}, State: "unbridged"}
	endedA := leglifecycle.ObservationValue{ID: 12, Call: leglifecycle.LiveCall{ALegID: "a-gone", LiveFacts: trustedFacts(now.Add(-time.Hour), "alice", "key-a", "t1", "d1", true, true)}, State: "ended", EndedAt: now.Add(-time.Minute), ExpiresAt: now.Add(9 * time.Minute)}
	foreignActive := leglifecycle.ObservationValue{ID: 21, Call: leglifecycle.LiveCall{ALegID: "b-leg", LiveFacts: trustedFacts(now.Add(-time.Minute), "bob", "key-b", "t2", "d1", true, true)}, State: "unbridged"}
	foreignEnded := leglifecycle.ObservationValue{ID: 22, Call: leglifecycle.LiveCall{ALegID: "b-gone", LiveFacts: trustedFacts(now.Add(-time.Hour), "bob", "key-b", "t2", "", true, false)}, State: "ended", EndedAt: now.Add(-time.Minute), ExpiresAt: now.Add(9 * time.Minute)}
	return leglifecycle.VisibilityView{
		Scope: "cluster", Coverage: "observed-instances", Status: "ok", AsOf: now,
		Sources: []leglifecycle.VisibilitySource{
			{ID: "a", Revision: 7, Status: "fresh", Observations: []leglifecycle.ObservationValue{activeA, endedA}},
			{ID: "b", Revision: 9, Status: "fresh", Observations: []leglifecycle.ObservationValue{foreignActive, foreignEnded}},
		},
	}
}

func decodeDelegatedCalls(t *testing.T, w *httptest.ResponseRecorder) []callRow {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("delegated read status=%d, want 200: %s", w.Code, w.Body)
	}
	var rows []callRow
	if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil {
		t.Fatal(err)
	}
	return rows
}

func tenantsOf(rows []callRow) map[string]bool {
	out := map[string]bool{}
	for _, row := range rows {
		for _, turn := range row.Turns {
			out[turn.Tenant] = true
		}
	}
	return out
}

func TestDelegatedCalls_TenantGrantSeesOnlyItsTenant(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	defer seedDelegatedCalls(t, coord)()
	h := delegatedHandler(t, terminationTestCoordinator{Coordinator: coord}, tenantGrant("t1"))

	rows := decodeDelegatedCalls(t, delegatedGet(h, "/calls"))
	if got := tenantsOf(rows); len(got) != 1 || !got["t1"] {
		t.Fatalf("tenant grant exposed foreign/unknown tenants: %v", got)
	}
	for _, row := range rows {
		for _, id := range []string{"b-one", "unknown-one", "empty-one", "conflict-one", "shared-b"} {
			if row.ALegID == id {
				t.Fatalf("leaked unauthorized observation %s", id)
			}
		}
	}
	// Department grant narrows further to d1.
	dept := delegatedHandler(t, terminationTestCoordinator{Coordinator: coord}, departmentGrant("t1", "d1"))
	got := tenantsOf(decodeDelegatedCalls(t, delegatedGet(dept, "/calls")))
	if len(got) != 1 || !got["t1"] {
		t.Fatalf("department grant leaked tenants: %v", got)
	}
	for _, row := range decodeDelegatedCalls(t, delegatedGet(dept, "/calls")) {
		for _, turn := range row.Turns {
			if turn.Department != "d1" {
				t.Fatalf("department grant exposed department %q", turn.Department)
			}
		}
	}
}

func firstBody(rows []callRow) string {
	raw, _ := json.Marshal(rows)
	return string(raw)
}

func TestDelegatedCalls_ForgedFiltersCannotWidenAuthority(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	defer seedDelegatedCalls(t, coord)()
	h := delegatedHandler(t, terminationTestCoordinator{Coordinator: coord}, tenantGrant("t1"))

	for _, query := range []string{
		"/calls?tenant=t2",
		"/calls?tenant=t2&department=d1",
		"/calls?principal=bob",
		"/calls?credential=key-b",
		"/calls?tenant=t1&credential=key-b",
		"/calls?principal=alice&credential=key-b",
		"/calls?backend=target&model=m2",
		"/calls?backend=other&model=m1",
	} {
		rows := decodeDelegatedCalls(t, delegatedGet(h, query))
		if len(rows) != 0 {
			t.Fatalf("forged selector %s widened authority: %s", query, firstBody(rows))
		}
	}
	// Same-B-leg conjunction still works inside authority.
	rows := decodeDelegatedCalls(t, delegatedGet(h, "/calls?backend=target&model=m1"))
	if len(rows) != 1 || rows[0].ALegID != "multi" {
		t.Fatalf("authorized same-B-leg match lost: %s", firstBody(rows))
	}
}

func TestDelegatedCalls_SharedALegKeepsOnlyAuthorizedTurn(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	defer seedDelegatedCalls(t, coord)()
	h := delegatedHandler(t, terminationTestCoordinator{Coordinator: coord}, tenantGrant("t1"))

	rows := decodeDelegatedCalls(t, delegatedGet(h, "/calls"))
	for _, row := range rows {
		if row.ALegID != "shared-a" && row.ALegID != "shared-b" {
			continue
		}
		if row.ALegID == "shared-b" {
			t.Fatalf("foreign A-leg sibling listed: %s", firstBody(rows))
		}
		if len(row.Turns) != 1 || row.Turns[0].Principal != "alice" {
			t.Fatalf("shared A-leg leaked foreign sibling turn: %s", firstBody(rows))
		}
	}
}

func decodeDelegatedPage(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("delegated sessions status=%d, want 200: %s", w.Code, w.Body)
	}
	var page map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	return page
}

func pageTenants(page map[string]any) map[string]bool {
	out := map[string]bool{}
	sessions, _ := page["sessions"].([]any)
	for _, s := range sessions {
		row, _ := s.(map[string]any)
		turns, _ := row["turns"].([]any)
		for _, tr := range turns {
			turn, _ := tr.(map[string]any)
			tenant, _ := turn["tenant"].(string)
			out[tenant] = true
		}
	}
	return out
}

func TestDelegatedSessions_ActiveRecentIdleStayScoped(t *testing.T) {
	now := time.Now().UTC()
	h := delegatedHandler(t, staticVisibilityCoord{view: delegatedView(now)}, tenantGrant("t1"))

	for _, view := range []string{"active", "recent", "idle"} {
		page := decodeDelegatedPage(t, delegatedGet(h, "/calls/sessions?view="+view+"&scope=cluster"))
		if got := pageTenants(page); len(got) != 1 || !got["t1"] {
			t.Fatalf("view=%s exposed tenants %v in %s", view, got, wBody(page))
		}
	}
	active := decodeDelegatedPage(t, delegatedGet(h, "/calls/sessions?view=active&scope=cluster"))
	if sessions, _ := active["sessions"].([]any); len(sessions) != 1 {
		t.Fatalf("active must hold exactly the authorized live group: %s", wBody(active))
	}
	// Foreign-only source identity and counts must not leak via metadata.
	instances, _ := active["instances"].([]any)
	for _, in := range instances {
		inst, _ := in.(map[string]any)
		if id, _ := inst["id"].(string); id == "b" {
			t.Fatalf("foreign-only source identity leaked: %s", wBody(active))
		}
	}
	if coverage, _ := active["coverage"].(string); coverage != "observed-instances" {
		t.Fatalf("coarse coverage dishonest: %v", coverage)
	}
	idle := decodeDelegatedPage(t, delegatedGet(h, "/calls/sessions?view=idle&scope=cluster"))
	if sessions, _ := idle["sessions"].([]any); len(sessions) != 1 {
		t.Fatalf("idle must hold exactly the authorized ended group: %s", wBody(idle))
	}
}

func wBody(page map[string]any) string {
	raw, _ := json.Marshal(page)
	return string(raw)
}

func TestDelegatedSessions_ForgedSelectorsAndLimitsStayScoped(t *testing.T) {
	now := time.Now().UTC()
	h := delegatedHandler(t, staticVisibilityCoord{view: delegatedView(now)}, tenantGrant("t1"))

	for _, query := range []string{
		"/calls/sessions?view=recent&scope=cluster&tenant=t2",
		"/calls/sessions?view=recent&scope=cluster&a_leg_id=b-leg",
		"/calls/sessions?view=recent&scope=cluster&principal=bob",
		"/calls/sessions?view=recent&scope=cluster&backend=target&model=m2",
	} {
		page := decodeDelegatedPage(t, delegatedGet(h, query))
		if sessions, _ := page["sessions"].([]any); len(sessions) != 0 {
			t.Fatalf("forged selector %s widened authority: %s", query, wBody(page))
		}
	}
	// Page budgets apply to authorized rows only: limit=1 over two authorized
	// groups truncates honestly without foreign content.
	page := decodeDelegatedPage(t, delegatedGet(h, "/calls/sessions?view=recent&scope=cluster&limit=1"))
	sessions, _ := page["sessions"].([]any)
	if len(sessions) != 1 {
		t.Fatalf("page budget must keep one authorized group: %s", wBody(page))
	}
	if truncated, _ := page["truncated"].(bool); !truncated {
		t.Fatalf("omitted authorized group must report truncation: %s", wBody(page))
	}
	if got := pageTenants(page); len(got) != 1 || !got["t1"] {
		t.Fatalf("truncated page leaked tenants %v", got)
	}
}

func TestDelegatedSessions_GlobalCompatibilityUnchanged(t *testing.T) {
	now := time.Now().UTC()
	coord := staticVisibilityCoord{view: delegatedView(now)}
	global, err := NewHandler(Options{Address: "127.0.0.1:0", AuthMode: AuthModeBearer, BearerToken: bulkTestBearer}, coord)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodGet, "/calls/sessions?view=recent&scope=cluster", nil)
	r.Header.Set("Authorization", "Bearer "+bulkTestBearer)
	w := httptest.NewRecorder()
	global.ServeHTTP(w, r)
	page := decodeDelegatedPage(t, w)
	if got := pageTenants(page); len(got) != 2 || !got["t1"] || !got["t2"] {
		t.Fatalf("global path must keep complete visibility: %v", got)
	}
	instances, _ := page["instances"].([]any)
	if len(instances) != 2 {
		t.Fatalf("global path must keep both sources: %s", wBody(page))
	}
}

func openDelegatedWatch(t *testing.T, addr, query string) (*http.Response, *bufio.Reader) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/calls/watch"+query, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+delegatedReadToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp, bufio.NewReader(resp.Body)
}

func TestDelegatedWatch_FirstFrameHidesForeignWork(t *testing.T) {
	now := time.Now().UTC()
	coord := staticVisibilityCoord{view: delegatedView(now)}
	srv, err := New(Options{
		Address: "127.0.0.1:0", AuthMode: AuthModeBearer, BearerToken: bulkTestBearer,
		Authorizer: delegatedReadAuthorizer{grant: tenantGrant("t1")},
	}, coord)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()
	resp, br := openDelegatedWatch(t, srv.Addr(), "?scope=cluster")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delegated watch status=%d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("watch content type=%s", ct)
	}
	ev := readWatchEvent(t, br)
	if ev.typ != "snapshot" {
		t.Fatalf("first watch event=%q, want snapshot", ev.typ)
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(ev.data), &data); err != nil {
		t.Fatal(err)
	}
	if reset, _ := data["reset"].(bool); !reset {
		t.Fatal("first delegated frame must carry reset")
	}
	if got := pageTenants(data); len(got) != 1 || !got["t1"] {
		t.Fatalf("delegated watch frame exposed tenants %v in %s", got, ev.data)
	}
	if strings.Contains(ev.data, `"id":"b"`) {
		t.Fatalf("delegated watch frame leaked foreign source identity")
	}
}
