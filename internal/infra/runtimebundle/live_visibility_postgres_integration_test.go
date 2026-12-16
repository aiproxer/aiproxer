//go:build integration

package runtimebundle_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/infra/liveinventory"
	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/internal/testkit/visibilityfixture"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	reload "github.com/aiproxer/aiproxer/pkg/aipsdk/configreload"
	"github.com/uptrace/bun"
)

// Parent-owned external runs only. Both commands require prepared continuity and
// live-inventory schema through the direct ADMIN endpoint. No pooler runtime DDL.
func TestLiveVisibilityTwoHosts_PostgresDirect(t *testing.T) {
	runtime := testkit.SkipUnlessPostgres(t)
	admin, ok := testkit.PostgresAdminDSN()
	if !ok {
		t.Fatal("direct ADMIN endpoint required")
	}
	testVisibilityTwoHosts(t, admin, runtime, "direct")
}

func TestLiveVisibilityTwoHosts_PostgresTransactionPool(t *testing.T) {
	admin, runtime := testkit.SkipUnlessPostgresPooled(t)
	testVisibilityTwoHosts(t, admin, runtime, "transaction_pool")
}

func replaceVisibilityConfig(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path+".next", []byte(body), 0o600); err != nil {
		t.Fatal("private replacement write failed")
	}
	if err := os.Rename(path+".next", path); err != nil {
		t.Fatal("private replacement failed")
	}
}

type clusterHTTPPage struct {
	Scope, Coverage, Status string
	Instances               []struct {
		ID       string
		Revision uint64
		Status   string
	}
	Sessions []struct {
		ALegID   string `json:"a_leg_id"`
		Activity string
		Turns    []struct {
			Source  string
			EndedAt *time.Time `json:"ended_at"`
		}
	}
}

// heldExecution releases its paused provider gate and drains the stream exactly
// once, so cleanup never hangs a Host close on a held provider stream and never
// double-drains a finished stream.
type heldExecution struct {
	release     chan struct{}
	onceRelease sync.Once
	chat        testkit.PausedChat
	onceFinish  sync.Once
}

func (h *heldExecution) finish() {
	h.onceRelease.Do(func() { close(h.release) })
	h.onceFinish.Do(func() { h.chat.Finish() })
}

// ownedPoolConn reserves one owned runtime pool connection. The fixture Hosts
// run with max_open_conns: 1, so while the reservation is held every later
// pooled statement on that Host fails with the real 2s WorkBudget acquisition
// timeout. Release is once-guarded so failure paths cannot leak the slot.
type ownedPoolConn struct {
	conn bun.Conn
	once sync.Once
}

func (c *ownedPoolConn) release() {
	if c == nil {
		return
	}
	c.once.Do(func() { _ = c.conn.Close() })
}

// unwrapContinuityDB mirrors the production borrowContinuityDB traversal using
// only existing seams: HostProcess is exported to tests and the concrete store
// exposes DB. No new production test API is introduced.
func unwrapContinuityDB(store any) *bun.DB {
	for store != nil {
		if borrower, ok := store.(interface{ DB() *bun.DB }); ok {
			return borrower.DB()
		}
		unwrapper, ok := store.(interface{ Unwrap() any })
		if !ok {
			return nil
		}
		store = unwrapper.Unwrap()
	}
	return nil
}

func ownedRuntimePoolDB(t *testing.T, h *runtimebundle.Host) *bun.DB {
	t.Helper()
	process := runtimebundle.HostProcess(h)
	if process == nil {
		t.Fatal("owned Host process unavailable")
	}
	database := unwrapContinuityDB(process.Continuity)
	if database == nil {
		t.Fatal("owned runtime pool unavailable (check prepared schema and topology)")
	}
	return database
}

func holdOwnedPoolConn(t *testing.T, database *bun.DB) *ownedPoolConn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := database.Conn(ctx)
	if err != nil {
		t.Fatal("owned pool reservation failed")
	}
	held := &ownedPoolConn{conn: conn}
	t.Cleanup(held.release)
	if _, err := conn.ExecContext(ctx, "SELECT 1"); err != nil {
		held.release()
		t.Fatal("owned pool reservation probe failed")
	}
	return held
}

func testVisibilityTwoHosts(t *testing.T, adminDSN, runtimeDSN, connectionMode string) {
	if os.Getenv("AIP_REQUIRE_LIVE_VISIBILITY_HOSTS") != "1" {
		t.Fatal("set AIP_REQUIRE_LIVE_VISIBILITY_HOSTS=1 for the parent-owned runtime-pool interruption gate")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Second)
	defer cancel()
	admin := testkit.OpenPostgresBunForTest(t, adminDSN, 1)
	t.Cleanup(func() {
		if err := admin.Close(); err != nil {
			t.Error("admin close failed")
		}
	})
	if err := liveinventory.VerifySchema(ctx, admin); err != nil {
		t.Fatal("prepare live-inventory schema through direct ADMIN before this gate")
	}
	scope := "visibility-host-" + strings.ToLower(rand.Text())
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(cleanup, "DELETE FROM live_inventory_slots WHERE scope IN (?,?,?)", scope, scope+"-other", scope+"-failed"); err != nil {
			t.Error("owned namespace cleanup failed")
		}
	})
	const key = "visibility-local-api-key-canary-1234567"
	const bearer = "visibility-management-token-canary-123456"
	releaseA, releaseB := make(chan struct{}), make(chan struct{})
	heldA := &heldExecution{release: releaseA}
	heldB := &heldExecution{release: releaseB}
	up := httptest.NewServer(testkit.PausedChatProvider("live-model", map[string]<-chan struct{}{"private-prompt-a": releaseA, "private-prompt-b": releaseB}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"live-model"}]}`)
	})))
	defer up.Close()
	defer cancel()
	defer func() {
		heldA.onceRelease.Do(func() { close(releaseA) })
		heldB.onceRelease.Do(func() { close(releaseB) })
	}()
	configuration := func(namespace string) string {
		return visibilityfixture.Config(key, runtimeDSN, connectionMode, namespace, up.URL+"/v1")
	}
	build := func(namespace string) *visibilityfixture.Node {
		return visibilityfixture.Build(ctx, t, configuration(namespace), bearer)
	}
	get := func(node *visibilityfixture.Node, query string) (int, clusterHTTPPage, []byte) {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+node.Management.Addr()+"/calls/sessions"+query, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer "+bearer)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal("protected HTTP read failed")
		}
		defer func() { _ = response.Body.Close() }()
		body, err := io.ReadAll(io.LimitReader(response.Body, 2<<20+1))
		if err != nil {
			t.Fatal(err)
		}
		if len(body) > 2<<20 {
			t.Fatal("page bound exceeded")
		}
		for _, secret := range []string{key, bearer, "private-prompt-a", "private-prompt-b", runtimeDSN} {
			if strings.Contains(string(body), secret) {
				t.Fatal("metadata leaked content or credential")
			}
		}
		var page clusterHTTPPage
		if response.StatusCode == 200 || response.StatusCode == 503 {
			if err := json.Unmarshal(body, &page); err != nil {
				t.Fatal(err)
			}
		}
		return response.StatusCode, page, body
	}
	await := func(node *visibilityfixture.Node, timeout time.Duration, query string, predicate func(int, clusterHTTPPage) bool) clusterHTTPPage {
		deadline := time.NewTimer(timeout)
		defer deadline.Stop()
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			status, page, _ := get(node, query)
			if predicate(status, page) {
				return page
			}
			select {
			case <-ctx.Done():
				t.Fatal("fixture deadline")
			case <-deadline.C:
				t.Fatalf("HTTP condition not reached: status=%d scope=%s coverage=%s sources=%d sessions=%d", status, page.Scope, page.Coverage, len(page.Instances), len(page.Sessions))
			case <-ticker.C:
			}
		}
	}
	instanceStatus := func(page clusterHTTPPage, id string) string {
		for _, s := range page.Instances {
			if s.ID == id {
				return s.Status
			}
		}
		return ""
	}
	usesSource := func(page clusterHTTPPage, id string) bool {
		for _, row := range page.Sessions {
			for _, turn := range row.Turns {
				if turn.Source == id {
					return true
				}
			}
		}
		return false
	}
	a, b := build(scope), build(scope)
	heldA.chat = testkit.OpenPausedChat(ctx, t, a.Data.Client(), a.Data.URL, "upstream:live-model", "private-prompt-a", key)
	heldB.chat = testkit.OpenPausedChat(ctx, t, b.Data.Client(), b.Data.URL, "upstream:live-model", "private-prompt-b", key)
	both := func(status int, p clusterHTTPPage) bool {
		if status != 200 || p.Scope != "cluster" || p.Coverage != "observed-instances" || len(p.Instances) != 2 || len(p.Sessions) != 2 {
			return false
		}
		ids := map[string]bool{}
		for _, row := range p.Sessions {
			if row.Activity != "active" || len(row.Turns) != 1 {
				return false
			}
			ids[row.Turns[0].Source] = true
		}
		return len(ids) == 2
	}
	page := await(a, 30*time.Second, "", both)
	await(b, 30*time.Second, "?scope=cluster", both)
	sourceA := ""
	for _, row := range page.Sessions {
		if row.ALegID == heldA.chat.ALegID {
			sourceA = row.Turns[0].Source
		}
	}
	if sourceA == "" {
		t.Fatal("actual A execution missing")
	}
	for _, node := range []*visibilityfixture.Node{a, b} {
		status, p, _ := get(node, "?scope=local")
		if status != 200 || p.Scope != "local" || len(p.Sessions) != 1 {
			t.Fatal("local route borrowed remote executions")
		}
	}
	// Candidate compilation and namespace rejection must not create another member.
	body, err := os.ReadFile(a.Path)
	if err != nil {
		t.Fatal("config read failed")
	}
	accepted := strings.Replace(string(body), "max_attempts: 1", "max_attempts: 2", 1)
	replaceVisibilityConfig(t, a.Path, accepted)
	if result := a.Host.Reload(ctx, reload.Trigger{Kind: reload.TriggerAPI}); result.Category != reload.ResultPublished {
		t.Fatalf("accepted reload: %s", result.Category)
	}
	rejected := strings.Replace(accepted, scope, scope+"-other", 1)
	replaceVisibilityConfig(t, a.Path, rejected)
	if result := a.Host.Reload(ctx, reload.Trigger{Kind: reload.TriggerAPI}); result.Category != reload.ResultRestartRequired {
		t.Fatalf("namespace reload: %s", result.Category)
	}
	await(b, 30*time.Second, "", both)
	var count int
	if err = admin.NewRaw("SELECT count(*) FROM live_inventory_slots WHERE scope=?", scope).Scan(ctx, &count); err != nil || count != 2 {
		t.Fatal("reload changed observed membership")
	}
	// Failed actual initial compilation is not allowed to announce an instance.
	failedPath := filepath.Join(t.TempDir(), "failed.yaml")
	if err = os.WriteFile(failedPath, []byte(configuration(scope+"-failed")), 0o600); err != nil {
		t.Fatal(err)
	}
	failed, buildErr := runtimebundle.BuildHost(ctx, runtimebundle.BuildHostInput{ConfigPath: failedPath, Mandatory: aipsdk.StandardDistributionRequirements(), LogWriter: io.Discard, HandlerComposer: func(context.Context, *config.Config, *slog.Logger, httpcontract.StandardHTTPInput) (http.Handler, error) {
		return nil, fmt.Errorf("injected compile failure")
	}})
	if failed != nil || buildErr == nil {
		t.Fatal("initial failure did not roll back")
	}
	if err = admin.NewRaw("SELECT count(*) FROM live_inventory_slots WHERE scope=?", scope+"-failed").Scan(ctx, &count); err != nil || count != 0 {
		t.Fatal("failed Host announced source")
	}
	// A stopped single publisher ages through the real owner clock: the owned
	// max-open-1 reservation on A blocks its publication while B keeps reading
	// the shared scope. B must observe A stale, then expired with its payload
	// absent, and recover the same incarnation after the owned release.
	stalledA := holdOwnedPoolConn(t, ownedRuntimePoolDB(t, a.Host))
	await(b, 30*time.Second, "?view=recent", func(status int, p clusterHTTPPage) bool {
		return status == 200 && instanceStatus(p, sourceA) == "stale" && usesSource(p, sourceA)
	})
	await(b, 45*time.Second, "?view=recent", func(status int, p clusterHTTPPage) bool {
		return status == 200 && instanceStatus(p, sourceA) == "expired" && !usesSource(p, sourceA)
	})
	stalledA.release()
	await(b, 30*time.Second, "?view=active", both)
	await(a, 30*time.Second, "?view=active", both)
	heldA.finish()
	await(b, 30*time.Second, "?view=idle", func(status int, p clusterHTTPPage) bool {
		return status == 200 && len(p.Sessions) == 1 && p.Sessions[0].ALegID == heldA.chat.ALegID && p.Sessions[0].Activity == "idle" && p.Sessions[0].Turns[0].EndedAt != nil
	})
	// Namespace isolation is tested with another real Host, not just another Store.
	other := build(scope + "-other")
	await(other, 30*time.Second, "?view=recent", func(status int, p clusterHTTPPage) bool {
		return status == 200 && len(p.Instances) == 1 && len(p.Sessions) == 0
	})
	// A real storage interruption holds the owned max-open-1 runtime
	// reservations of both publishers: no global table lock, no new database.
	// HTTP reads must continue aging last-known cache with no SQL, then recover
	// after the owned release. The reservation cleanup guarantees release even
	// when a bounded condition fails.
	jamA := holdOwnedPoolConn(t, ownedRuntimePoolDB(t, a.Host))
	jamB := holdOwnedPoolConn(t, ownedRuntimePoolDB(t, b.Host))
	await(b, 30*time.Second, "?view=recent", func(status int, p clusterHTTPPage) bool {
		if status != 200 || p.Status != "partial" {
			return false
		}
		for _, s := range p.Instances {
			if s.Status != "stale" {
				return false
			}
		}
		for _, row := range p.Sessions {
			if row.Activity != "unknown" {
				return false
			}
		}
		return len(p.Sessions) > 0
	})
	await(b, 45*time.Second, "?view=recent", func(status int, p clusterHTTPPage) bool {
		return status == 503 && p.Status == "unavailable" && len(p.Sessions) == 0
	})
	jamA.release()
	jamB.release()
	await(b, 30*time.Second, "?view=active", func(status int, p clusterHTTPPage) bool {
		return status == 200 && len(p.Sessions) == 1 && p.Sessions[0].ALegID == heldB.chat.ALegID
	})
	// Close's conditional expiry permits a distinct incarnation to reclaim the slot.
	if err = a.Host.Close(ctx); err != nil {
		t.Fatal("A close failed")
	}
	replacement := build(scope)
	await(replacement, 30*time.Second, "?view=recent", func(status int, p clusterHTTPPage) bool {
		if status != 200 {
			return false
		}
		fresh := 0
		for _, s := range p.Instances {
			if s.Status == "fresh" {
				fresh++
				if s.ID == sourceA {
					return false
				}
			}
		}
		return fresh == 2
	})
	// Concurrent repeated Close calls join the single in-flight attempt before
	// the borrowed pool is disposed; a further Close stays idempotent.
	const closers = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	closeErrs := make([]error, closers)
	for i := range closeErrs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			closeErrs[i] = replacement.Host.Close(ctx)
		}(i)
	}
	close(start)
	wg.Wait()
	for _, err := range closeErrs {
		if err != nil {
			t.Fatal("concurrent Close failed")
		}
	}
	if err := replacement.Host.Close(ctx); err != nil {
		t.Fatal("repeated Close failed")
	}
	if process := runtimebundle.HostProcess(replacement.Host); process == nil || !process.Closed() {
		t.Fatal("concurrent Close did not join before borrowed pool disposal")
	}
	heldB.finish()
}

// Task 6 watch-stream stale/outage proof (parent-run external PG only). The
// JSON polling half of this path is already proven by testVisibilityTwoHosts
// above; this test proves the same aging over HELD SSE streams, which is the
// Task 6 contract: a survivor-filtered watch must emit a status-change
// replacement with MATCHED ROWS UNCHANGED, and a full recent watch must keep
// the paused source's rows visible as unknown (never active/idle), then drop
// them at expiry with honest partial status and no local fallback, and
// recover after the owned release. The pause reuses the Task 4 SAFE owned
// max-open-1 reservation on the paused Host only: no table locks, no service
// mutations, no graceful-stop shortcut.
func TestLiveVisibilityWatchStaleOutage_PostgresDirect(t *testing.T) {
	runtime := testkit.SkipUnlessPostgres(t)
	admin, ok := testkit.PostgresAdminDSN()
	if !ok {
		t.Fatal("direct ADMIN endpoint required")
	}
	testVisibilityWatchStaleOutage(t, admin, runtime, "direct")
}

func TestLiveVisibilityWatchStaleOutage_PostgresTransactionPool(t *testing.T) {
	admin, runtime := testkit.SkipUnlessPostgresPooled(t)
	testVisibilityWatchStaleOutage(t, admin, runtime, "transaction_pool")
}

func testVisibilityWatchStaleOutage(t *testing.T, adminDSN, runtimeDSN, connectionMode string) {
	if os.Getenv("AIP_REQUIRE_LIVE_VISIBILITY_HOSTS") != "1" {
		t.Fatal("set AIP_REQUIRE_LIVE_VISIBILITY_HOSTS=1 for the parent-owned runtime-pool interruption gate")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Second)
	defer cancel()
	admin := testkit.OpenPostgresBunForTest(t, adminDSN, 1)
	t.Cleanup(func() {
		if err := admin.Close(); err != nil {
			t.Error("admin close failed")
		}
	})
	if err := liveinventory.VerifySchema(ctx, admin); err != nil {
		t.Fatal("prepare live-inventory schema through direct ADMIN before this gate")
	}
	scope := "watchoutage-" + strings.ToLower(rand.Text())
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(cleanup, "DELETE FROM live_inventory_slots WHERE scope IN (?)", scope); err != nil {
			t.Error("owned namespace cleanup failed")
		}
	})
	const key = "watchoutage-local-api-key-canary-123456789"
	const bearer = "watchoutage-management-token-canary-12345"
	releaseA, releaseB := make(chan struct{}), make(chan struct{})
	heldA := &heldExecution{release: releaseA}
	heldB := &heldExecution{release: releaseB}
	up := httptest.NewServer(testkit.PausedChatProvider("live-model", map[string]<-chan struct{}{"outage-prompt-a": releaseA, "outage-prompt-b": releaseB}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"live-model"}]}`)
	})))
	defer up.Close()
	defer cancel()
	defer func() {
		heldA.onceRelease.Do(func() { close(releaseA) })
		heldB.onceRelease.Do(func() { close(releaseB) })
	}()
	configuration := visibilityfixture.Config(key, runtimeDSN, connectionMode, scope, up.URL+"/v1")
	checkFrame := func(data string) {
		visibilityfixture.CheckFrame(t, data, key, bearer, "outage-prompt-a", "outage-prompt-b", runtimeDSN)
	}
	parseFrame := func(data string) clusterHTTPPage {
		t.Helper()
		checkFrame(data)
		var page clusterHTTPPage
		if err := json.Unmarshal([]byte(data), &page); err != nil {
			t.Fatal(err)
		}
		if page.Scope != "cluster" || page.Coverage != "observed-instances" {
			t.Fatalf("stale/outage must never fall back from cluster scope: %+v", page)
		}
		return page
	}
	// alegSources resets membership from EACH snapshot and requires the
	// aleg to resolve to a single distinct source within that snapshot.
	alegSources := func(page clusterHTTPPage) map[string]string {
		out := map[string]string{}
		for _, row := range page.Sessions {
			if len(row.Turns) != 1 {
				t.Fatalf("watch session shape: %+v", row)
			}
			if prev, dup := out[row.ALegID]; dup && prev != row.Turns[0].Source {
				t.Fatalf("aleg resolves to two sources in one snapshot: %s", row.ALegID)
			}
			out[row.ALegID] = row.Turns[0].Source
		}
		return out
	}

	a, b := visibilityfixture.Build(ctx, t, configuration, bearer), visibilityfixture.Build(ctx, t, configuration, bearer)
	heldA.chat = testkit.OpenPausedChat(ctx, t, a.Data.Client(), a.Data.URL, "upstream:live-model", "outage-prompt-a", key)
	heldB.chat = testkit.OpenPausedChat(ctx, t, b.Data.Client(), b.Data.URL, "upstream:live-model", "outage-prompt-b", key)

	// Full recent watch: both incarnations in the SAME snapshot with
	// distinct sources before any pause.
	full, br := a.Watch(ctx, t, bearer, "?view=recent")
	if full.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(full.Body)
		t.Fatalf("full watch status=%d %s", full.StatusCode, body)
	}
	var sourceA, sourceB string
	for range 30 {
		ev := visibilityfixture.ReadEvent(t, br)
		if ev.Type != "snapshot" {
			continue
		}
		got := alegSources(parseFrame(ev.Data))
		if got[heldA.chat.ALegID] != "" && got[heldB.chat.ALegID] != "" && got[heldA.chat.ALegID] != got[heldB.chat.ALegID] {
			sourceA, sourceB = got[heldA.chat.ALegID], got[heldB.chat.ALegID]
			break
		}
	}
	if sourceA == "" || sourceB == "" || sourceA == sourceB {
		t.Fatal("both distinct source incarnations never present in the same snapshot")
	}

	filtered, fbr := a.Watch(ctx, t, bearer, "?view=active&a_leg_id="+url.QueryEscape(heldA.chat.ALegID))
	if filtered.StatusCode != http.StatusOK {
		t.Fatalf("filtered watch status=%d", filtered.StatusCode)
	}
	firstFiltered := visibilityfixture.ReadEvent(t, fbr)
	filteredBase := parseFrame(firstFiltered.Data)
	if firstFiltered.Type != "snapshot" || !firstFiltered.Reset || filteredBase.Status != "ok" {
		t.Fatal("healthy filtered watch did not start with a reset snapshot")
	}
	matchedBase := alegSources(filteredBase)
	if len(matchedBase) != 1 || matchedBase[heldA.chat.ALegID] != sourceA {
		t.Fatalf("filtered watch must match only the healthy leg: %v", matchedBase)
	}
	matchedRows := func(data string) string {
		var envelope struct {
			Sessions json.RawMessage `json:"sessions"`
		}
		if err := json.Unmarshal([]byte(data), &envelope); err != nil {
			t.Fatal(err)
		}
		return string(envelope.Sessions)
	}
	baselineRows := matchedRows(firstFiltered.Data)
	sourceStatus := func(page clusterHTTPPage, id string) string {
		for _, source := range page.Instances {
			if source.ID == id {
				return source.Status
			}
		}
		return ""
	}

	// Pause ONLY B's publisher with the Task 4 SAFE reservation. Every
	// later pooled statement on B fails with the real acquisition timeout
	// while A keeps publishing and watching.
	stalledB := holdOwnedPoolConn(t, ownedRuntimePoolDB(t, b.Host))

	// Filtered status replacement with matched rows unchanged.
	filteredReplaced := false
	for i := 0; i < 60 && !filteredReplaced; i++ {
		ev := visibilityfixture.ReadEvent(t, fbr)
		if ev.Type != "snapshot" || ev.Reset {
			continue
		}
		page := parseFrame(ev.Data)
		got := alegSources(page)
		if len(got) != len(matchedBase) {
			continue
		}
		same := true
		for aleg := range matchedBase {
			if got[aleg] == "" {
				same = false
			}
		}
		if !same {
			continue
		}
		if page.Status != "ok" {
			if page.Status != "partial" || matchedRows(ev.Data) != baselineRows {
				t.Fatal("status replacement changed the healthy matched rows or hid partial coverage")
			}
			filteredReplaced = true
		}
	}
	if !filteredReplaced {
		t.Fatal("survivor-filtered watch never emitted a status replacement with matched rows unchanged")
	}

	// Stale phase: B's rows stay visible as unknown (never active/idle)
	// beside A's identical active row, same incarnations, same snapshot.
	staleProven := false
	for i := 0; i < 45 && !staleProven; i++ {
		ev := visibilityfixture.ReadEvent(t, br)
		if ev.Type != "snapshot" {
			continue
		}
		page := parseFrame(ev.Data)
		if sourceStatus(page, sourceB) != "stale" {
			continue
		}
		var aAct, bAct string
		for _, row := range page.Sessions {
			switch row.ALegID {
			case heldA.chat.ALegID:
				aAct = row.Activity
			case heldB.chat.ALegID:
				bAct = row.Activity
			}
		}
		if aAct == "" || bAct == "" {
			continue
		}
		got := alegSources(page)
		if got[heldA.chat.ALegID] != sourceA || got[heldB.chat.ALegID] != sourceB {
			continue
		}
		if bAct == "active" || bAct == "idle" {
			t.Fatalf("paused source must never claim active/idle while stale, got %q", bAct)
		}
		if aAct == "active" && bAct == "unknown" {
			staleProven = true
		}
	}
	if !staleProven {
		t.Fatal("paused source never showed stale unknown rows beside the healthy active row")
	}

	// Expiry phase: B's sessions leave the projection while A's identical
	// rows stay, with honest partial status and unchanged scope/coverage.
	expiredProven := false
	for i := 0; i < 75 && !expiredProven; i++ {
		ev := visibilityfixture.ReadEvent(t, br)
		if ev.Type != "snapshot" || ev.Reset {
			continue
		}
		page := parseFrame(ev.Data)
		if sourceStatus(page, sourceB) != "expired" {
			continue
		}
		presentA, presentB := false, false
		for _, row := range page.Sessions {
			if row.ALegID == heldA.chat.ALegID {
				presentA = true
				if row.Activity != "active" {
					t.Fatalf("survivor held execution mislabeled: %+v", row)
				}
			}
			if row.ALegID == heldB.chat.ALegID {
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
			expiredProven = true
		}
	}
	if !expiredProven {
		t.Fatal("paused source never expired out of the watch projection")
	}

	// Recovery: releasing the reservation lets B publish again; its rows
	// return and the cluster status recovers, with no fallback.
	stalledB.release()
	recovered := false
	for i := 0; i < 60 && !recovered; i++ {
		ev := visibilityfixture.ReadEvent(t, br)
		if ev.Type != "snapshot" {
			continue
		}
		page := parseFrame(ev.Data)
		var aAct, bAct string
		for _, row := range page.Sessions {
			switch row.ALegID {
			case heldA.chat.ALegID:
				aAct = row.Activity
			case heldB.chat.ALegID:
				bAct = row.Activity
			}
		}
		if aAct == "active" && bAct == "active" && page.Status == "ok" {
			recovered = true
		}
	}
	if !recovered {
		t.Fatal("paused source never recovered after the reservation release")
	}

	_ = filtered.Body.Close()
	_ = full.Body.Close()
	heldA.finish()
	heldB.finish()
}
