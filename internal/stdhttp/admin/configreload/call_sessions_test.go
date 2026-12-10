package configreload

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
)

func (c terminationTestCoordinator) CallVisibility(ctx context.Context, cluster bool) (leglifecycle.VisibilityView, error) {
	if cluster {
		return leglifecycle.VisibilityView{}, leglifecycle.ErrVisibilityClusterNotConfigured
	}
	return c.Visibility(ctx)
}

func TestCallSessions_TrustedActivityPrecedesPredicates(t *testing.T) {
	c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	h, _ := bulkTestHandler(t, c)
	facts := leglifecycle.LiveFacts{StartedAt: time.Unix(100, 0), Frontend: "http", Principal: "alice", Credential: "key", Tenant: "tenant", Agent: "pi"}
	ended := c.StartObservedALeg("shared", false, facts)
	_, p, err := ended.BeginBLegLaunch(t.Context(), "b", leglifecycle.LiveCandidate{Backend: "target", Model: "m1"})
	if err != nil {
		t.Fatal(err)
	}
	p.Abort()
	_, other, err := ended.BeginBLegLaunch(t.Context(), "second", leglifecycle.LiveCandidate{Backend: "other", Model: "m2"})
	if err != nil {
		t.Fatal(err)
	}
	other.Abort()
	ended.End()
	facts.Agent = "codex"
	active := c.StartObservedALeg("shared", false, facts)
	defer active.End()
	_, p, err = active.BeginBLegLaunch(t.Context(), "other", leglifecycle.LiveCandidate{Backend: "other", Model: "m2"})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Abort()
	read := func(query string, count int, activity string) {
		t.Helper()
		w := bulkTestRequest(h, http.MethodGet, "/calls/sessions?"+query, "")
		var page struct {
			Scope, Coverage, Status string
			Sessions                []struct {
				Activity string
				Turns    []struct{ Agent string }
			}
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Sessions) != count || page.Scope != "local" || page.Coverage != "local" {
			t.Fatalf("%s: %d %s", query, w.Code, w.Body)
		}
		if count > 0 && (page.Sessions[0].Activity != activity || len(page.Sessions[0].Turns) != 1 || page.Sessions[0].Turns[0].Agent != "pi") {
			t.Fatalf("sibling metadata/activity widened: %s", w.Body)
		}
	}
	read("view=recent&agent=pi&backend=target&model=m1", 1, "active")
	read("view=idle&agent=pi&backend=target", 0, "")
	read("view=recent&backend=target&model=m2", 0, "")
	read("view=recent&agent=pi&state=unbridged", 0, "")
	active.End()
	read("view=idle&agent=pi&backend=target&model=m1", 1, "idle")
	for _, query := range []string{"view=other", "view=", "view=idle&view=recent", "scope=other", "a_leg_id=", "a_leg_id=a&a_leg_id=b", "limit=501", "wat=x", "scope=local&credential=%0a"} {
		if w := bulkTestRequest(h, http.MethodGet, "/calls/sessions?"+query, ""); w.Code != 400 {
			t.Fatalf("bad selector %s accepted: %d", query, w.Code)
		}
	}
	if w := bulkTestRequest(h, http.MethodGet, "/calls/sessions?scope=cluster", ""); w.Code != 503 || !strings.Contains(w.Body.String(), "cluster-not-configured") {
		t.Fatalf("unconfigured cluster silently local: %d %s", w.Code, w.Body)
	}
}

func TestCallSessions_SharedLineageAcrossSources(t *testing.T) {
	now := time.Now()
	facts := leglifecycle.LiveFacts{StartedAt: now.Add(-time.Minute), Frontend: "http", Principal: "alice", Credential: "key", Agent: "pi"}
	ended := leglifecycle.ObservationValue{ID: 1, Call: leglifecycle.LiveCall{ALegID: "same-lineage", LiveFacts: facts}, State: "ended", EndedAt: now.Add(-time.Second), ExpiresAt: now.Add(time.Minute)}
	active := leglifecycle.ObservationValue{ID: 1, Call: leglifecycle.LiveCall{ALegID: "same-lineage", LiveFacts: facts}, State: "unbridged"}
	active.Call.Agent = "codex"
	values := leglifecycle.VisibilityView{Scope: "cluster", Coverage: "observed-instances", Status: "ok", Sources: []leglifecycle.VisibilitySource{
		{ID: "a", Status: "fresh", Observations: []leglifecycle.ObservationValue{ended}},
		{ID: "b", Status: "fresh", Observations: []leglifecycle.ObservationValue{active}},
	}}
	recent := listCallSessions(values, nil, 100, "recent", now)
	if len(recent.Sessions) != 1 || recent.Sessions[0].Activity != "active" || len(recent.Sessions[0].Turns) != 2 {
		t.Fatalf("known lineage split across sources: %+v", recent.Sessions)
	}
	if row := recent.Sessions[0]; row.EndedAt != nil || !row.LastActivityAt.Equal(ended.EndedAt) {
		t.Errorf("active lineage has incorrect activity timestamps: %+v", row)
	}
	q, _, _, _, ok := parseSessionFilters("agent=pi")
	if !ok {
		t.Fatal("valid filter rejected")
	}
	filtered := listCallSessions(values, q, 100, "recent", now)
	if len(filtered.Sessions) != 1 || filtered.Sessions[0].Activity != "active" || len(filtered.Sessions[0].Turns) != 1 {
		t.Fatal("filter hid active sibling")
	}
	if row := filtered.Sessions[0]; row.EndedAt != nil || !row.LastActivityAt.Equal(ended.EndedAt) {
		t.Errorf("filtered active lineage has incorrect activity timestamps: %+v", row)
	}
	if page := listCallSessions(values, q, 100, "idle", now); len(page.Sessions) != 0 {
		t.Fatal("known lineage active on another source became idle")
	}

	for _, status := range []string{"stale", "expired", "invalid"} {
		values.Sources[1].Status = status
		if page := listCallSessions(values, q, 100, "idle", now); len(page.Sessions) != 0 || !page.ActivityUnknown {
			t.Fatalf("incomplete %s coverage proved idle", status)
		}
	}
	values.Sources[1].Status = "fresh"
	values.Sources[1].Observations = nil
	values.Status = "partial"
	if page := listCallSessions(values, q, 100, "idle", now); len(page.Sessions) != 0 {
		t.Fatal("degraded coverage proved idle")
	}
	values.Status = "ok"
	if page := listCallSessions(values, q, 100, "idle", now); len(page.Sessions) != 1 || page.Sessions[0].EndedAt == nil || !page.Sessions[0].EndedAt.Equal(ended.EndedAt) {
		t.Fatal("complete coverage did not prove idle")
	}

	ended.Call.Credential = ""
	active.Call.Credential = ""
	values.Sources[0].Observations = []leglifecycle.ObservationValue{ended}
	values.Sources[1].Observations = []leglifecycle.ObservationValue{active}
	if page := listCallSessions(values, nil, 100, "recent", now); len(page.Sessions) != 2 || page.Sessions[0].Activity != "unknown" || page.Sessions[1].Activity != "unknown" {
		t.Fatal("unknown attribution merged cross-source observation IDs")
	}
}

func TestCallSessions_UnknownAndDistinctScopeNeverIdleJoin(t *testing.T) {
	c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	h, _ := bulkTestHandler(t, c)
	for _, facts := range []leglifecycle.LiveFacts{{Principal: "alice", Credential: "key"}, {Principal: "alice", Frontend: "http"}, {Credential: "key", Frontend: "http"}, {Principal: "alice", Credential: "key", Frontend: "http"}, {Principal: "alice", Credential: "key", Frontend: "other"}, {Principal: "alice", Credential: "key", Frontend: "http", Tenant: "other"}} {
		c.ObserveLocalCall("same", facts).End()
	}
	w := bulkTestRequest(h, http.MethodGet, "/calls/sessions?view=recent", "")
	var page struct {
		Sessions []struct{ Activity, Attribution string }
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Sessions) != 6 {
		t.Fatalf("unknown/scoped observations coalesced: %d %s", w.Code, w.Body)
	}
	unknown := 0
	for _, s := range page.Sessions {
		if s.Attribution == "unknown" {
			unknown++
			if s.Activity != "unknown" {
				t.Fatal("unknown attribution proved idle")
			}
		}
	}
	if unknown != 3 {
		t.Fatalf("unknown count=%d", unknown)
	}
	w = bulkTestRequest(h, http.MethodGet, "/calls/sessions?view=idle", "")
	if json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Sessions) != 3 {
		t.Fatalf("unknown leaked into idle: %s", w.Body)
	}
}

func TestCallSessions_FirstPageAndOverflowCoverage(t *testing.T) {
	base := time.Now().UTC()
	var tick atomic.Int64
	c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{Now: func() time.Time {
		return base.Add(time.Duration(tick.Add(1)) * time.Millisecond)
	}})
	h, _ := bulkTestHandler(t, c)
	for i := range 502 {
		principal := "selected"
		if i == 0 {
			principal = "other"
		}
		c.ObserveLocalCall(fmt.Sprintf("call-%03d", i), leglifecycle.LiveFacts{Principal: principal, Credential: "key", Frontend: "http"}).End()
	}
	for _, tc := range []struct {
		query string
		count int
	}{{"principal=selected", 100}, {"principal=selected&limit=500", 500}, {"principal=selected&limit=1", 1}} {
		w := bulkTestRequest(h, http.MethodGet, "/calls/sessions?view=idle&"+tc.query, "")
		var page struct {
			Truncated bool
			Sessions  []struct {
				ALegID string `json:"a_leg_id"`
			}
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Sessions) != tc.count || page.Sessions[0].ALegID != "call-501" || !page.Truncated {
			t.Fatalf("bad first page: %d %s", w.Code, w.Body)
		}
	}
	for i := range 1025 {
		c.ObserveLocalCall(fmt.Sprintf("active-%04d", i), leglifecycle.LiveFacts{})
	}
	w := bulkTestRequest(h, http.MethodGet, "/calls/sessions?view=idle", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"sessions":[]`) || !strings.Contains(w.Body.String(), `"activity_unknown":true`) || !strings.Contains(w.Body.String(), `"status":"partial"`) {
		t.Fatalf("incomplete active coverage proved idle: %d %s", w.Code, w.Body)
	}
}

func TestCallSessions_CapturedHistoryAndProtectedRouteExpireAtOriginalDeadline(t *testing.T) {
	now := time.Now().UTC()
	c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{Now: func() time.Time { return now }})
	h, _ := bulkTestHandler(t, c)
	c.ObserveLocalCall("session", leglifecycle.LiveFacts{Principal: "alice", Credential: "key", Frontend: "http"}).End()
	captured, err := c.Visibility(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	bytes, err := json.Marshal(captured)
	if err != nil {
		t.Fatal(err)
	}
	var replay leglifecycle.VisibilityView
	if err := json.Unmarshal(bytes, &replay); err != nil {
		t.Fatal(err)
	}
	q, limit, view, _, ok := parseSessionFilters("view=idle&a_leg_id=session")
	if !ok {
		t.Fatal("valid session selector rejected")
	}
	now = now.Add(10*time.Minute - time.Nanosecond)
	if page := listCallSessions(replay, q, limit, view, now); len(page.Sessions) != 1 {
		t.Fatal("captured history expired early")
	}
	now = now.Add(time.Nanosecond)
	if page := listCallSessions(replay, q, limit, view, now); len(page.Sessions) != 0 {
		t.Fatal("reserialization extended captured history retention")
	}
	w := bulkTestRequest(h, http.MethodGet, "/calls/sessions?view=recent", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"sessions":[]`) {
		t.Fatalf("route retained expired history: %d %s", w.Code, w.Body)
	}
}

func TestCallSessions_RedactedOptionalScopeCannotAliasTrustedGroup(t *testing.T) {
	for _, dimension := range []string{"tenant", "department"} {
		for _, omission := range []string{"oversize", "control", "value-budget"} {
			t.Run(dimension+"/"+omission, func(t *testing.T) {
				c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
				h, _ := bulkTestHandler(t, c)
				trusted := leglifecycle.LiveFacts{Frontend: "http", Principal: "alice", Credential: "key"}
				unknown := c.ObserveLocalCall("same", trusted)
				defer unknown.End()
				trusted.TenantKnown = dimension == "tenant"
				trusted.DepartmentKnown = dimension == "department"
				empty := c.ObserveLocalCall("same", trusted)
				defer empty.End()
				value := strings.Repeat("v", 513)
				if omission == "control" {
					value = "unsafe\nvalue"
				}
				if omission == "value-budget" {
					trusted.ClientIP = strings.Repeat("x", 512)
					value = strings.Repeat("v", 80)
				}
				if dimension == "tenant" {
					trusted.Tenant = value
				} else {
					trusted.Department = value
				}
				for range 2 {
					c.ObserveLocalCall("same", trusted).End()
				}
				captured, err := c.Visibility(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				body, err := json.Marshal(captured)
				if err != nil {
					t.Fatal(err)
				}
				var replay leglifecycle.VisibilityView
				if err := json.Unmarshal(body, &replay); err != nil {
					t.Fatal(err)
				}
				for _, v := range []leglifecycle.VisibilityView{captured, replay} {
					page := listCallSessions(v, nil, 100, "recent", time.Now())
					if len(page.Sessions) != 4 {
						t.Fatalf("redacted scope aliased trusted/other redacted identity: %+v", page.Sessions)
					}
					redacted := 0
					for _, row := range page.Sessions {
						if len(row.Turns) != 1 {
							t.Fatalf("unrelated metadata joined: %+v", row)
						}
						turn := row.Turns[0]
						if turn.Redacted {
							redacted++
							if row.Attribution != "unknown" || row.Activity != "unknown" || turn.TenantKnown || turn.DepartmentKnown {
								t.Fatalf("omitted optional value became trusted empty: %+v", row)
							}
						}
					}
					if redacted != 2 {
						t.Fatalf("missing redaction evidence: %+v", page)
					}
					if idle := listCallSessions(v, nil, 100, "idle", time.Now()); len(idle.Sessions) != 0 {
						t.Fatalf("redaction proved idle: %+v", idle)
					}
				}
				w := bulkTestRequest(h, http.MethodGet, "/calls/sessions?view=recent", "")
				var page sessionPage
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Sessions) != 4 {
					t.Fatalf("protected projection lost isolation: %d %s", w.Code, w.Body)
				}
				unknown.End()
				empty.End()
				unsafeActive := c.ObserveLocalCall("same", trusted)
				defer unsafeActive.End()
				w = bulkTestRequest(h, http.MethodGet, "/calls/sessions?view=idle", "")
				wantIdle := 2
				if omission == "value-budget" {
					wantIdle = 0 // Source truncation conservatively makes all idle activity unknown.
				}
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Sessions) != wantIdle {
					t.Fatalf("redacted active scope suppressed trusted idle: %d %s", w.Code, w.Body)
				}
			})
		}
	}
}

func BenchmarkCallSessions64SourceWholeGroupPage(b *testing.B) {
	now := time.Now()
	values := leglifecycle.VisibilityView{Scope: "cluster", Coverage: "observed-instances", Status: "ok", AsOf: now}
	for source := range 64 {
		s := leglifecycle.VisibilitySource{ID: fmt.Sprint(source), Status: "fresh"}
		for i := range 260 {
			s.Observations = append(s.Observations, leglifecycle.ObservationValue{ID: uint64(i + 1), State: "unbridged", Call: leglifecycle.LiveCall{ALegID: s.ID, LiveFacts: leglifecycle.LiveFacts{StartedAt: now, Frontend: "openai", Principal: strings.Repeat("<", 512), Credential: "stable-key", Agent: "pi"}}})
		}
		values.Sources = append(values.Sources, s)
	}
	b.ReportAllocs()
	for b.Loop() {
		page := listCallSessions(values, nil, 500, "active", now)
		body, err := encodeSessionPage(page)
		if err != nil || len(body) > sessionPageBytes {
			b.Fatal("bounded page encoding failed")
		}
		var decoded sessionPage
		if err = json.Unmarshal(body, &decoded); err != nil || !decoded.Truncated || len(decoded.Sessions) == 0 || len(decoded.Sessions) >= 64 {
			b.Fatal("whole-group first-page omission not reported")
		}
		b.ReportMetric(float64(len(body)), "frame-B")
		b.ReportMetric(float64(len(decoded.Sessions)), "groups")
	}
}

func TestCallSessions_EncodingOmitsWholeGroupsWithinFrameBound(t *testing.T) {
	large := sessionRow{ALegID: "large", Turns: make([]sessionTurn, 750)}
	for i := range large.Turns {
		large.Turns[i] = sessionTurn{callTurn: callTurn{Principal: strings.Repeat("<", 512)}, ObservationID: uint64(i + 1)}
	}
	page := sessionPage{Status: "ok", Sessions: []sessionRow{{ALegID: "small", Turns: []sessionTurn{}}, large}}
	body, err := encodeSessionPage(page)
	if err != nil {
		t.Fatal(err)
	}
	var got sessionPage
	if len(body) > sessionPageBytes || json.Unmarshal(body, &got) != nil || len(got.Sessions) != 1 || got.Sessions[0].ALegID != "small" || !got.Truncated || got.Status != "partial" {
		t.Fatalf("unbounded or split JSON: bytes=%d", len(body))
	}
}
