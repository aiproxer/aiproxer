//go:build integration

// Parent-owned external runs only. Both commands require prepared continuity
// and live-inventory schema through the direct ADMIN endpoint. The worker
// writes but never runs this file; the parent executes it against real PG.
package configreload_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/internal/testkit/visibilityfixture"
)

func TestCallsWatch_TwoHostsPostgresDirect(t *testing.T) {
	runtime := testkit.SkipUnlessPostgres(t)
	admin, ok := testkit.PostgresAdminDSN()
	if !ok {
		t.Fatal("direct ADMIN endpoint required")
	}
	testClusterWatchTwoHosts(t, admin, runtime, "direct")
}

func TestCallsWatch_TwoHostsPostgresTransactionPool(t *testing.T) {
	admin, runtime := testkit.SkipUnlessPostgresPooled(t)
	testClusterWatchTwoHosts(t, admin, runtime, "transaction_pool")
}

func testClusterWatchTwoHosts(t *testing.T, admin, runtimeDSN, connectionMode string) {
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	scope := fmt.Sprintf("watch-%d", time.Now().UnixNano())
	const key = "watch-local-api-key-canary-1234567"
	const bearer = "watch-management-token-canary-12345"
	releaseA, releaseB := make(chan struct{}), make(chan struct{})
	up := httptest.NewServer(testkit.PausedChatProvider("live-model", map[string]<-chan struct{}{"watch-prompt-a": releaseA, "watch-prompt-b": releaseB}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"live-model"}]}`)
	})))
	defer up.Close()
	defer func() {
		for _, release := range []chan struct{}{releaseA, releaseB} {
			select {
			case <-release:
			default:
				close(release)
			}
		}
	}()
	configuration := visibilityfixture.Config(key, runtimeDSN, connectionMode, scope, up.URL+"/v1")
	_ = admin
	a, b := visibilityfixture.Build(ctx, t, configuration, bearer), visibilityfixture.Build(ctx, t, configuration, bearer)
	chatA := testkit.OpenPausedChat(ctx, t, a.Data.Client(), a.Data.URL, "upstream:live-model", "watch-prompt-a", key)
	chatB := testkit.OpenPausedChat(ctx, t, b.Data.Client(), b.Data.URL, "upstream:live-model", "watch-prompt-b", key)

	checkFrame := func(data string) {
		visibilityfixture.CheckFrame(t, data, key, bearer, "watch-prompt-a", "watch-prompt-b", runtimeDSN)
	}
	sources := func(data string) map[string]string {
		t.Helper()
		var page struct {
			Scope    string `json:"scope"`
			Coverage string `json:"coverage"`
			Status   string `json:"status"`
			Sessions []struct {
				ALegID   string `json:"a_leg_id"`
				Activity string `json:"activity"`
				Turns    []struct {
					Source string `json:"source"`
				} `json:"turns"`
			} `json:"sessions"`
			Instances []struct {
				ID     string `json:"id"`
				Status string `json:"status"`
			} `json:"instances"`
		}
		if err := json.Unmarshal([]byte(data), &page); err != nil {
			t.Fatal(err)
		}
		if page.Scope != "cluster" || page.Coverage != "observed-instances" {
			t.Fatalf("watch scope/coverage: %+v", page)
		}
		out := map[string]string{}
		for _, row := range page.Sessions {
			if len(row.Turns) != 1 {
				t.Fatalf("watch session shape: %s", data)
			}
			out[row.ALegID] = row.Turns[0].Source + "/" + row.Activity
		}
		return out
	}

	response, br := a.Watch(ctx, t, bearer, "?view=recent")
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("watch status=%d %s", response.StatusCode, body)
	}
	if ct := response.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type=%q", ct)
	}
	first := visibilityfixture.ReadEvent(t, br)
	if first.Type != "snapshot" || first.ID != "1" || !first.Reset {
		t.Fatalf("initial cluster snapshot=%+v", first)
	}
	checkFrame(first.Data)
	seen := sources(first.Data)
	for i := 0; i < 30 && (seen[chatA.ALegID] == "" || seen[chatB.ALegID] == ""); i++ {
		ev := visibilityfixture.ReadEvent(t, br)
		if ev.Type != "snapshot" {
			continue
		}
		checkFrame(ev.Data)
		seen = sources(ev.Data)
		if ev.Reset {
			t.Fatal("steady-state replacement must not reset")
		}
	}
	if seen[chatA.ALegID] == "" || seen[chatB.ALegID] == "" {
		t.Fatalf("both incarnations not present in the same snapshot: %v", seen)
	}

	sourceA, _, _ := strings.Cut(seen[chatA.ALegID], "/")
	sourceB, _, _ := strings.Cut(seen[chatB.ALegID], "/")
	if sourceA == "" || sourceB == "" || sourceA == sourceB {
		t.Fatalf("expected distinct source incarnations: %q %q", sourceA, sourceB)
	}
	close(releaseA)
	chatA.Finish()
	replaced := false
	for i := 0; i < 40 && !replaced; i++ {
		ev := visibilityfixture.ReadEvent(t, br)
		if ev.Type != "snapshot" || ev.Reset {
			continue
		}
		checkFrame(ev.Data)
		for aleg, where := range sources(ev.Data) {
			if aleg == chatA.ALegID && strings.HasSuffix(where, "/idle") {
				replaced = true
			}
		}
	}
	if !replaced {
		t.Fatal("ended execution never replaced the watch projection")
	}
	_ = response.Body.Close()

	reconnect, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+a.Management.Addr()+"/calls/watch?view=recent", nil)
	if err != nil {
		t.Fatal(err)
	}
	reconnect.Header.Set("Authorization", "Bearer "+bearer)
	reconnect.Header.Set("Last-Event-ID", "41")
	client := &http.Client{Timeout: 60 * time.Second}
	resumed, err := client.Do(reconnect)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resumed.Body.Close() }()
	if resumed.StatusCode != http.StatusOK {
		t.Fatalf("reconnect status=%d", resumed.StatusCode)
	}
	again := visibilityfixture.ReadEvent(t, bufio.NewReader(resumed.Body))
	if again.Type != "snapshot" || again.ID != "1" || !again.Reset {
		t.Fatalf("reconnect must reset from 1: %+v", again)
	}

	_, slowBR := b.Watch(ctx, t, bearer, "?view=active")
	slowEv := visibilityfixture.ReadEvent(t, slowBR)
	if slowEv.Type != "snapshot" || !slowEv.Reset {
		t.Fatalf("second watcher initial=%+v", slowEv)
	}
	close(releaseB)
	chatB.Finish()
}

// Task 6 source-loss proof (parent-run external PG only): with two held
// executions on two Hosts sharing one PG namespace, a protected watch on
// the survivor first shows BOTH incarnations, then the survivor's watch
// emits a status-change replacement with the stopped source's sessions
// GONE while the survivor's identical rows stay — no stale active/idle
// claim, no local fallback, no replay. The natural-aging stale window
// (rows present as unknown) is pinned hermetically by
// TestWatchLifecycle_StaleSourceRowsStayVisibleAsUnknown; a graceful Host
// close expires its slot explicitly, so this topology proves the
// stop→expired wire path end to end.
func TestCallsWatch_ClusterSourceLossPostgresDirect(t *testing.T) {
	runtime := testkit.SkipUnlessPostgres(t)
	admin, ok := testkit.PostgresAdminDSN()
	if !ok {
		t.Fatal("direct ADMIN endpoint required")
	}
	testClusterWatchSourceLoss(t, admin, runtime, "direct")
}

func TestCallsWatch_ClusterSourceLossPostgresTransactionPool(t *testing.T) {
	admin, runtime := testkit.SkipUnlessPostgresPooled(t)
	testClusterWatchSourceLoss(t, admin, runtime, "transaction_pool")
}

func testClusterWatchSourceLoss(t *testing.T, admin, runtimeDSN, connectionMode string) {
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	scope := fmt.Sprintf("sourceloss-%d", time.Now().UnixNano())
	const key = "watch-loss-local-api-key-canary-1234567"
	const bearer = "watch-loss-management-token-canary-12345"
	releaseA, releaseB := make(chan struct{}), make(chan struct{})
	up := httptest.NewServer(testkit.PausedChatProvider("live-model", map[string]<-chan struct{}{"loss-prompt-a": releaseA, "loss-prompt-b": releaseB}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"live-model"}]}`)
	})))
	defer up.Close()
	defer func() {
		for _, release := range []chan struct{}{releaseA, releaseB} {
			select {
			case <-release:
			default:
				close(release)
			}
		}
	}()
	configuration := visibilityfixture.Config(key, runtimeDSN, connectionMode, scope, up.URL+"/v1")
	_ = admin
	a, b := visibilityfixture.Build(ctx, t, configuration, bearer), visibilityfixture.Build(ctx, t, configuration, bearer)

	chatA := testkit.OpenPausedChat(ctx, t, a.Data.Client(), a.Data.URL, "upstream:live-model", "loss-prompt-a", key)
	chatB := testkit.OpenPausedChat(ctx, t, b.Data.Client(), b.Data.URL, "upstream:live-model", "loss-prompt-b", key)

	checkFrame := func(data string) {
		visibilityfixture.CheckFrame(t, data, key, bearer, "loss-prompt-a", "loss-prompt-b", runtimeDSN)
	}
	type lossPage struct {
		Scope    string `json:"scope"`
		Coverage string `json:"coverage"`
		Status   string `json:"status"`
		Sessions []struct {
			ALegID   string `json:"a_leg_id"`
			Activity string `json:"activity"`
			Turns    []struct {
				Source string `json:"source"`
			} `json:"turns"`
		} `json:"sessions"`
	}
	parseLoss := func(data string) lossPage {
		t.Helper()
		var page lossPage
		if err := json.Unmarshal([]byte(data), &page); err != nil {
			t.Fatal(err)
		}
		if page.Scope != "cluster" || page.Coverage != "observed-instances" {
			t.Fatalf("source loss must never fall back from cluster scope: %+v", page)
		}
		return page
	}

	response, br := a.Watch(ctx, t, bearer, "?view=recent")
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("watch status=%d %s", response.StatusCode, body)
	}
	first := visibilityfixture.ReadEvent(t, br)
	if first.Type != "snapshot" || first.ID != "1" || !first.Reset {
		t.Fatalf("initial cluster snapshot=%+v", first)
	}
	checkFrame(first.Data)
	seenA, seenB := false, false
	var sourceB string
	for i := 0; i < 30 && (!seenA || !seenB); i++ {
		if i > 0 {
			ev := visibilityfixture.ReadEvent(t, br)
			if ev.Type != "snapshot" {
				continue
			}
			checkFrame(ev.Data)
			first = ev
		}
		seenA, seenB = false, false
		for _, row := range parseLoss(first.Data).Sessions {
			if len(row.Turns) != 1 {
				t.Fatalf("watch session shape: %s", first.Data)
			}
			if row.ALegID == chatA.ALegID {
				seenA = true
			}
			if row.ALegID == chatB.ALegID {
				seenB = true
				sourceB = row.Turns[0].Source
			}
		}
	}
	if !seenA || !seenB {
		t.Fatal("both incarnations never present in the same snapshot")
	}
	if sourceB == "" {
		t.Fatal("stopped source incarnation unrecorded")
	}

	// Release B's held execution and let its completion land: the watch
	// must first show the idle row while B still publishes.
	close(releaseB)
	idle := false
	for i := 0; i < 20 && !idle; i++ {
		ev := visibilityfixture.ReadEvent(t, br)
		if ev.Type != "snapshot" || ev.Reset {
			continue
		}
		checkFrame(ev.Data)
		for _, row := range parseLoss(ev.Data).Sessions {
			if row.ALegID == chatB.ALegID && row.Activity == "idle" {
				idle = true
			}
		}
	}
	if !idle {
		t.Fatal("released execution never idled on the watch")
	}
	chatB.Finish()

	// Stop B's publisher with a graceful Host close (explicit slot expiry).
	// The survivor's watch must replace the projection: B's sessions gone,
	// A's identical rows staying, scope/coverage unchanged.
	b.Close()
	lost := false
	for i := 0; i < 40 && !lost; i++ {
		ev := visibilityfixture.ReadEvent(t, br)
		if ev.Type != "snapshot" || ev.Reset {
			continue
		}
		checkFrame(ev.Data)
		page := parseLoss(ev.Data)
		presentA, presentB := false, false
		for _, row := range page.Sessions {
			if row.ALegID == chatA.ALegID {
				presentA = true
				if row.Activity != "active" {
					t.Fatalf("survivor held execution mislabeled: %+v", row)
				}
			}
			if row.ALegID == chatB.ALegID {
				presentB = true
			}
			for _, turn := range row.Turns {
				if turn.Source == sourceB {
					t.Fatalf("expired source still projected: %s", ev.Data)
				}
			}
		}
		if presentA && !presentB {
			if page.Status != "partial" {
				t.Fatalf("single-source loss must report partial, got %q", page.Status)
			}
			lost = true
		}
	}
	if !lost {
		t.Fatal("stopped source never left the watch projection")
	}

	_ = response.Body.Close()
	close(releaseA)
	chatA.Finish()
}
