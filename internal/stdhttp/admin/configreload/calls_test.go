package configreload

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
)

func TestCalls_ReadAttributionAndControlVocabulary(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	h, _ := bulkTestHandler(t, coord)
	alice := coord.StartObservedALeg("shared", false, leglifecycle.LiveFacts{StartedAt: time.Unix(100, 0), Principal: "alice", Credential: "key-one", Tenant: "one", Department: "dept", Frontend: "actual", Agent: "pi", ClientIP: "192.0.2.1"})
	defer alice.End()
	bob := coord.StartObservedALeg("shared", false, leglifecycle.LiveFacts{StartedAt: time.Unix(200, 0), Principal: "bob", Credential: "key-two", Tenant: "two", Frontend: "other", Agent: "opencode"})
	defer bob.End()
	for _, b := range []struct{ id, backend, model string }{{"first", "target", "m1"}, {"second", "other", "m2"}} {
		_, permit, err := alice.BeginBLegLaunch(t.Context(), b.id, leglifecycle.LiveCandidate{Backend: b.backend, Model: b.model})
		if err != nil {
			t.Fatal(err)
		}
		if result, err := permit.Commit(new(bulkTestAttempt)); err != nil || result.Canceled {
			t.Fatalf("commit: %+v %v", result, err)
		}
	}
	alice.MarkBridged("second")
	for _, tc := range []struct {
		query string
		want  int
	}{
		{"credential=key-one", 1},
		{"frontend=actual", 1},
		{"agent=pi&credential=key-one&frontend=actual&principal=alice&tenant=one&department=dept&client_ip=::ffff:192.0.2.1&backend=target&model=m1&state=bridged&limit=1", 1},
		{"credential=key-one&frontend=other", 0},
		{"credential=key-one&principal=bob", 0},
		{"credential=key-one&backend=target&model=m2", 0},
		{"agent=pi", 1},
		{"agent=opencode&credential=key-one", 0},
		{"agent=unknown", 0},
	} {
		t.Run(tc.query, func(t *testing.T) {
			w := bulkTestRequest(h, http.MethodGet, "/calls?"+tc.query, "")
			if w.Code != 200 {
				t.Fatalf("read status=%d, want 200: %s", w.Code, w.Body)
			}
			var rows []callRow
			if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil {
				t.Fatal(err)
			}
			if len(rows) != tc.want || tc.want == 1 && (rows[0].ALegID != "shared" || len(rows[0].Turns) != 1 || rows[0].Turns[0].Principal != "alice") {
				t.Fatalf("read widened across observations or candidates: %s", w.Body)
			}
			if w.Header().Get("X-AIProxer-Inventory-Scope") != "local" || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("missing local/no-store coverage: %v", w.Header())
			}
		})
	}
	for _, key := range []string{"credential", "agent", "frontend"} {
		w := bulkTestRequest(h, http.MethodPost, "/calls/terminate?"+key+"=unknown", `{}`)
		if w.Code != 400 || alice.Err() != nil || bob.Err() != nil || len(coord.Snapshot()) != 2 {
			t.Fatalf("read key expanded control vocabulary: %d %s", w.Code, w.Body)
		}
	}
	for _, query := range []string{"agent=made-up", "agent=", "frontend=x&frontend=y", "credential=x&credential=x", "frontend=%0A", "frontend=%ff", "credential=%zz", "unknown=x", "state=opening", "limit=0", "credential=" + strings.Repeat("x", 513), "principal=" + strings.Repeat("x", 4096)} {
		if w := bulkTestRequest(h, http.MethodGet, "/calls?"+query, ""); w.Code != 400 {
			t.Errorf("invalid read query accepted: status=%d", w.Code)
		}
	}
}

func TestCalls_UnknownAttributionAndLegacyTurnOrder(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	h, _ := bulkTestHandler(t, coord)
	unknown := coord.ObserveLocalCall("unknown", leglifecycle.LiveFacts{Agent: "private-raw-ua-canary"})
	defer unknown.End()
	w := bulkTestRequest(h, http.MethodGet, "/calls?agent=unknown&frontend=unknown", "")
	var unknownRows []struct{ Turns []map[string]any }
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &unknownRows) != nil || len(unknownRows) != 1 || len(unknownRows[0].Turns) != 1 || unknownRows[0].Turns[0]["agent"] != "unknown" {
		t.Fatalf("unknown attribution or unsafe agent: %d %s", w.Code, w.Body)
	}
	for _, field := range []string{"principal", "tenant", "department", "frontend", "credential_id"} {
		if _, ok := unknownRows[0].Turns[0][field]; ok {
			t.Errorf("legacy unknown field %s must remain absent", field)
		}
	}
	literal := coord.ObserveLocalCall("literal", leglifecycle.LiveFacts{Credential: "unknown"})
	w = bulkTestRequest(h, http.MethodGet, "/calls?credential=unknown", "")
	var exact []callRow
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &exact) != nil || len(exact) != 1 || exact[0].ALegID != "literal" {
		t.Fatalf("missing credential matched literal identifier: %d %s", w.Code, w.Body)
	}
	literal.End()
	bridged := coord.StartObservedALeg("shared", false, leglifecycle.LiveFacts{Agent: "pi"})
	defer bridged.End()
	_, permit, err := bridged.BeginBLegLaunch(t.Context(), "bridge")
	if err != nil {
		t.Fatal(err)
	}
	if result, err := permit.Commit(new(bulkTestAttempt)); err != nil || result.Canceled {
		t.Fatalf("commit: %+v %v", result, err)
	}
	bridged.MarkBridged("bridge")
	local := coord.ObserveLocalCall("shared", leglifecycle.LiveFacts{Agent: "codex"})
	defer local.End()
	w = bulkTestRequest(h, http.MethodGet, "/calls?limit=1", "")
	var rows []callRow
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &rows) != nil || len(rows) != 1 || rows[0].ALegID != "shared" || len(rows[0].Turns) != 2 || rows[0].Turns[0].State != "bridged" {
		t.Fatalf("agent changed legacy state ordering: %d %s", w.Code, w.Body)
	}
}

func TestCalls_FirstPageFiltersBeforeLimit(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	h, _ := bulkTestHandler(t, coord)
	for i := range 502 {
		credential := "selected"
		if i == 0 {
			credential = "newer-nonmatch"
		}
		observation := coord.ObserveLocalCall(fmt.Sprintf("call-%03d", i), leglifecycle.LiveFacts{StartedAt: time.Unix(100, 0), Credential: credential})
		defer observation.End()
	}
	for _, tc := range []struct {
		query string
		count int
	}{{"credential=selected", 100}, {"credential=selected&limit=500", 500}, {"credential=selected&limit=1", 1}} {
		w := bulkTestRequest(h, http.MethodGet, "/calls?"+tc.query, "")
		var rows []callRow
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &rows) != nil || len(rows) != tc.count || rows[0].ALegID != "call-001" || rows[len(rows)-1].ALegID != fmt.Sprintf("call-%03d", tc.count) {
			t.Fatalf("wrong deterministic first page for %s: status=%d rows=%d", tc.query, w.Code, len(rows))
		}
	}
	if w := bulkTestRequest(h, http.MethodGet, "/calls?limit=501", ""); w.Code != 400 {
		t.Fatalf("limit=501 status=%d", w.Code)
	}
}

func TestCallFilters_RejectInvalidAndMatchOneTurn(t *testing.T) {
	for _, raw := range []string{"limit=0", "limit=501", "limit=abc", "tenant=x&tenant=y", "unknown=x", "state=opening", "state=a_leg_only", "client_ip=not-an-ip", "client_ip=fe80::1%25eth0", "backend="} {
		if _, _, ok := parseCallFilters(raw); ok {
			t.Errorf("accepted invalid filter %q", raw)
		}
	}
	old, recent := time.Unix(100, 0), time.Unix(200, 0)
	calls := []leglifecycle.LiveCall{
		{ALegID: "a", LiveFacts: leglifecycle.LiveFacts{Principal: "alice", ClientIP: "fe80::1", StartedAt: old}, BLegs: []leglifecycle.LiveBLeg{{ID: "1", Backend: "target", Model: "m1", State: "opened"}, {ID: "2", Backend: "other", Model: "m2", State: "bridged"}}},
		{ALegID: "a", LiveFacts: leglifecycle.LiveFacts{Principal: "bob", Tenant: "team", StartedAt: old}, BLegs: []leglifecycle.LiveBLeg{{ID: "3", Backend: "target", Model: "m2", State: "bridged"}}},
		{ALegID: "b", LiveFacts: leglifecycle.LiveFacts{Principal: "bob", Tenant: "team", StartedAt: recent, ClientIP: "192.0.2.1"}, BLegs: []leglifecycle.LiveBLeg{{ID: "4", Backend: "contender", Model: "m1", State: "opened"}}},
	}
	for _, tc := range []struct {
		query string
		want  string
		turns int
	}{
		{"principal=alice&tenant=team", "", 0},
		{"principal=alice&backend=target&model=m2", "", 0},
		{"tenant=team&state=bridged", "a", 1},
		{"state=unbridged", "b", 1},
		{"limit=1", "b", 1},
		{"client_ip=::ffff:192.0.2.1", "b", 1},
		{"client_ip=fe80:0:0:0:0:0:0:1", "a", 1},
	} {
		q, limit, ok := parseCallFilters(tc.query)
		if !ok {
			t.Fatalf("valid query rejected: %s", tc.query)
		}
		rows := listCalls(calls, q, limit)
		if tc.want == "" {
			if len(rows) != 0 {
				t.Errorf("%s matched %v", tc.query, rows)
			}
		} else if len(rows) != 1 || rows[0].ALegID != tc.want || len(rows[0].Turns) != tc.turns {
			t.Errorf("%s returned %v", tc.query, rows)
		} else if state := q.Get("state"); state != "" && (rows[0].State != state || rows[0].Turns[0].State != state) {
			t.Errorf("%s returned wrong group or turn state: %+v", tc.query, rows)
		}
	}
}
