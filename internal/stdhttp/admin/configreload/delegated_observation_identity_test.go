package configreload

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
)

func observationIDs(page sessionPage) map[string]uint64 {
	ids := make(map[string]uint64)
	for _, row := range page.Sessions {
		for _, turn := range row.Turns {
			ids[row.ALegID] = turn.ObservationID
		}
	}
	return ids
}

func readIdentityPage(t *testing.T, h *Handler, query string) sessionPage {
	t.Helper()
	w := delegatedGet(h, "/calls/sessions?"+query)
	if w.Code != http.StatusOK {
		t.Fatalf("sessions: %d %s", w.Code, w.Body)
	}
	var page sessionPage
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	return page
}

func TestDelegatedObservationIdentity_CounterGapsHiddenHTTPAndWatch(t *testing.T) {
	for _, grant := range []management.Grant{tenantGrant("t1"), departmentGrant("t1", "d1")} {
		for _, gaps := range []int{0, 7} {
			for _, inventoryScope := range []string{"local", "cluster"} {
				t.Run(fmt.Sprintf("%s-%d-%s", grant.Actor, gaps, inventoryScope), func(t *testing.T) {
					c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
					now := time.Now().UTC()
					facts := trustedFacts(now.Add(-2*time.Minute), "alice", "key-a", "t1", "d1", true, true)
					first := c.StartObservedALeg("own-first", false, facts)
					defer first.End()
					_, permit, err := first.BeginBLegLaunch(t.Context(), "usable-b", leglifecycle.LiveCandidate{Backend: "target", Model: "m1"})
					if err != nil {
						t.Fatal(err)
					}
					if result, err := permit.Commit(new(bulkTestAttempt)); err != nil || result.Canceled {
						t.Fatalf("commit: %+v %v", result, err)
					}
					for i := 0; i < gaps; i++ {
						tenant := "t2"
						if !grant.Scope.Department.IsUnknown() && i%2 == 0 {
							tenant = "t1"
						}
						foreign := c.ObserveLocalCall(fmt.Sprintf("foreign-%d", i), trustedFacts(now, "bob", "key-b", tenant, "d2", true, true))
						foreign.End()
					}
					facts.StartedAt = now.Add(-time.Minute)
					second := c.StartObservedALeg("own-second", false, facts)
					second.End()
					raw, err := c.Visibility(t.Context())
					if err != nil {
						t.Fatal(err)
					}
					before, _ := json.Marshal(raw)
					var coord ReloadCoordinator = terminationTestCoordinator{Coordinator: c}
					if inventoryScope == "cluster" {
						raw.Scope, raw.Coverage = "cluster", "observed-instances"
						raw.Sources[0].Revision = 42
						before, _ = json.Marshal(raw)
						coord = staticVisibilityCoord{view: raw}
					}
					h := delegatedHandler(t, coord, grant)
					for _, tc := range []struct {
						query string
						want  map[string]uint64
					}{
						{"view=recent", map[string]uint64{"own-first": 1, "own-second": 2}},
						{"view=active", map[string]uint64{"own-first": 1}},
						{"view=idle", map[string]uint64{"own-second": 2}},
						{"view=recent&a_leg_id=own-second", map[string]uint64{"own-second": 2}},
						{"view=recent&limit=1", map[string]uint64{"own-second": 2}},
					} {
						page := readIdentityPage(t, h, tc.query+"&scope="+inventoryScope)
						if got := observationIDs(page); !reflect.DeepEqual(got, tc.want) {
							t.Errorf("%s observation_id=%v, want qualified IDs %v (foreign counter gaps must be hidden)", tc.query, got, tc.want)
						}
					}
					page := readIdentityPage(t, h, "view=active&scope="+inventoryScope)
					if len(page.Sessions) != 1 || len(page.Sessions[0].Turns[0].BLegs) != 1 || page.Sessions[0].Turns[0].BLegs[0].ID != "usable-b" || page.Sessions[0].Turns[0].Source != raw.Sources[0].ID {
						t.Fatalf("usable A-leg/B-leg/source identity lost: %+v", page)
					}
					global := readIdentityPage(t, delegatedHandler(t, coord, globalVisibilityGrant), "view=recent&scope="+inventoryScope)
					if got := observationIDs(global); got["own-first"] != 1 || got["own-second"] != uint64(gaps+2) || len(got) != gaps+2 || global.Instances[0].Revision != raw.Sources[0].Revision {
						t.Fatalf("global raw counter/revision compatibility lost: %+v", global)
					}
					frame, _, _, _, _, err := fetchWatchFrame(t.Context(), staticVisibilityCoord{view: raw}, globalVisibilityGrant, nil, 100, "recent", inventoryScope, now, true, 1)
					if err != nil {
						t.Fatal(err)
					}
					var globalWatch watchDataPage
					if err := json.Unmarshal([]byte(strings.SplitN(string(frame), "\ndata: ", 2)[1]), &globalWatch); err != nil {
						t.Fatal(err)
					}
					if !reflect.DeepEqual(observationIDs(globalWatch.sessionPage), observationIDs(global)) {
						t.Fatal("global watch changed raw observation IDs")
					}
					srv, err := New(Options{Address: "127.0.0.1:0", AuthMode: AuthModeBearer, BearerToken: bulkTestBearer, Authorizer: delegatedReadAuthorizer{grant: grant}}, coord)
					if err != nil {
						t.Fatal(err)
					}
					if err := srv.Start(t.Context()); err != nil {
						t.Fatal(err)
					}
					defer func() {
						ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
						defer cancel()
						_ = srv.Shutdown(ctx)
					}()
					resp, br := openDelegatedWatch(t, srv.Addr(), "?view=recent&scope="+inventoryScope)
					defer func() { _ = resp.Body.Close() }()
					if resp.StatusCode != http.StatusOK {
						t.Fatalf("watch status: %d", resp.StatusCode)
					}
					ev := readWatchEvent(t, br)
					var data watchDataPage
					if err := json.Unmarshal([]byte(ev.data), &data); err != nil {
						t.Fatal(err)
					}
					if got := observationIDs(data.sessionPage); ev.typ != "snapshot" || !data.Reset || !reflect.DeepEqual(got, map[string]uint64{"own-first": 1, "own-second": 2}) {
						t.Errorf("watch exposes raw counter instead of qualified identity: %s", ev.data)
					}
					after, _ := json.Marshal(raw)
					if string(before) != string(after) {
						t.Fatal("projection mutated the raw shared view")
					}
					_, sig, _, _, _, err := fetchWatchFrame(t.Context(), staticVisibilityCoord{view: raw}, grant, nil, 100, "recent", inventoryScope, now, false, 1)
					if err != nil {
						t.Fatal(err)
					}
					foreign := c.ObserveLocalCall("foreign-later", trustedFacts(now, "bob", "key-b", "t2", "d2", true, true))
					foreign.End()
					next, err := c.Visibility(t.Context())
					if err != nil {
						t.Fatal(err)
					}
					next.Scope, next.Coverage = raw.Scope, raw.Coverage
					next.Sources[0].Revision = raw.Sources[0].Revision + 1
					_, unchanged, _, _, _, err := fetchWatchFrame(t.Context(), staticVisibilityCoord{view: next}, grant, nil, 100, "recent", inventoryScope, now, false, 2)
					if err != nil || unchanged != sig {
						t.Fatalf("foreign-only producer change triggered delegated replacement: %v", err)
					}
				})
			}
		}
	}
}

func TestDelegatedObservationIdentity_GroupingAndSnapshotLifetime(t *testing.T) {
	c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	now := time.Now().UTC()
	facts := trustedFacts(now.Add(-time.Minute), "alice", "key-a", "t1", "d1", true, true)
	known := c.ObserveLocalCall("shared", facts)
	known.End()
	facts.Agent = "codex"
	live := c.ObserveLocalCall("shared", facts)
	defer live.End()
	facts.Principal = ""
	unknown := c.ObserveLocalCall("shared", facts)
	unknown.End()
	unknownLive := c.ObserveLocalCall("shared", facts)
	defer unknownLive.End()
	view, err := c.Visibility(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	view.Scope, view.Coverage = "cluster", "observed-instances"
	view.Sources[0].ID = "source-a"
	other := view.Sources[0]
	other.ID = "source-b"
	view.Sources = append(view.Sources, other)
	before, _ := json.Marshal(view)
	h := delegatedHandler(t, staticVisibilityCoord{view: view}, tenantGrant("t1"))
	page := readIdentityPage(t, h, "view=recent&scope=cluster")
	if len(page.Sessions) != 5 {
		t.Fatalf("known source siblings should group, four unknown observations must remain isolated: %+v", page.Sessions)
	}
	seen := make(map[string]bool)
	for _, row := range page.Sessions {
		if row.Attribution == "known" && (len(row.Turns) != 4 || row.Activity != "active") {
			t.Fatalf("known group/activity changed: %+v", row)
		}
		if row.Attribution == "unknown" && (len(row.Turns) != 1 || row.Activity != "unknown") {
			t.Fatalf("unknown observations collapsed or became idle: %+v", row)
		}
		for _, turn := range row.Turns {
			key := fmt.Sprintf("%s/%d", turn.Source, turn.ObservationID)
			if turn.ObservationID == 0 || seen[key] {
				t.Fatalf("source-local row identity not unique: %s", key)
			}
			seen[key] = true
		}
	}
	if idle := readIdentityPage(t, h, "view=idle&scope=cluster&agent=pi"); len(idle.Sessions) != 0 {
		t.Fatal("ordinary predicate hid active known sibling or made unknown observation idle")
	}
	_, sig, _, _, _, err := fetchWatchFrame(t.Context(), staticVisibilityCoord{view: view}, tenantGrant("t1"), url.Values{}, 100, "recent", "cluster", now, false, 1)
	if err != nil {
		t.Fatal(err)
	}
	after, _ := json.Marshal(view)
	if string(before) != string(after) {
		t.Fatal("qualification mutated the shared generation")
	}
	for i := range view.Sources {
		view.Sources[i].Observations = slices.Clone(view.Sources[i].Observations)
		for j := range view.Sources[i].Observations {
			view.Sources[i].Observations[j].ID += 700
		}
		slices.Reverse(view.Sources[i].Observations)
		view.Sources[i].Revision++
	}
	_, shifted, _, _, _, err := fetchWatchFrame(t.Context(), staticVisibilityCoord{view: view}, tenantGrant("t1"), nil, 100, "recent", "cluster", now, true, 2)
	if err != nil || shifted != sig {
		t.Errorf("raw counter offsets/order/publication must not change delegated replacement signature: %v", err)
	}
	for i := range view.Sources {
		view.Sources[i].Observations = slices.DeleteFunc(view.Sources[i].Observations, func(v leglifecycle.ObservationValue) bool { return v.ID == 701 })
	}
	changed := readIdentityPage(t, delegatedHandler(t, staticVisibilityCoord{view: view}, tenantGrant("t1")), "view=recent&scope=cluster&principal=alice")
	if len(changed.Sessions) != 1 || len(changed.Sessions[0].Turns) != 2 {
		t.Fatalf("surviving known group lost after authorized membership change: %+v", changed)
	}
	for _, turn := range changed.Sessions[0].Turns {
		if turn.ObservationID != 1 {
			t.Fatalf("snapshot-relative identity did not renumber after authorized membership change: %+v", turn)
		}
	}
}
