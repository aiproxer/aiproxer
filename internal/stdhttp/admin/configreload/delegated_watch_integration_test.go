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

	cfgreload "github.com/aiproxer/aiproxer/internal/stdhttp/admin/configreload"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/internal/testkit/visibilityfixture"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

func TestDelegatedWatch_TwoHostsPostgresDirect(t *testing.T) {
	runtime := testkit.SkipUnlessPostgres(t)
	admin, ok := testkit.PostgresAdminDSN()
	if !ok {
		t.Fatal("direct ADMIN endpoint required")
	}
	testDelegatedWatchTwoHosts(t, admin, runtime, "direct")
}

func TestDelegatedWatch_TwoHostsPostgresTransactionPool(t *testing.T) {
	admin, runtime := testkit.SkipUnlessPostgresPooled(t)
	testDelegatedWatchTwoHosts(t, admin, runtime, "transaction_pool")
}

// delegatedScopedAuthorizer is a minimal test-only mapping for the OSS
// wire-composition proof: one delegate bearer gets a fixed tenant-a grant for
// reads, everything else is unauthenticated or forbidden. It is NOT an
// Enterprise policy copy; the real startup file policy through the real
// runtime listener is proven hermetically in enterprise/internal/management.
type delegatedScopedAuthorizer struct {
	globalBearer   string
	delegateBearer string
	grant          management.Grant
}

func (a delegatedScopedAuthorizer) Authorize(r *http.Request, op management.Operation) (management.Grant, error) {
	raw := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer"))
	raw = strings.TrimSpace(raw)
	if raw == a.globalBearer && raw != "" {
		return management.Grant{Actor: "global-operator"}, nil
	}
	if raw == "" || raw != a.delegateBearer {
		return management.Grant{}, management.ErrNotAuthenticated
	}
	if op == management.OpReadCalls {
		return a.grant, nil
	}
	return a.grant, management.ErrForbidden
}

// delegatedScopeConfig is a narrowly local variation of
// visibilityfixture.Config with two trusted data-plane keys so one Host can
// hold a mixed own+foreign source. No new fixture framework.
func delegatedScopeConfig(keyA, keyB, runtimeDSN, connectionMode, scope, upstreamBaseURL string) string {
	return fmt.Sprintf(`server:
  address: "127.0.0.1:0"
  auth_mode: external
access:
  mode: multi_user
  self_defense: {enabled: false}
  geoip: {enabled: false}
auth:
  handler: local_api_key
  required_level: api_key
  local_api_keys:
    - {key_id: visible-key-a, principal_id: alice, key: %q, attribution: {tenant_id: tenant-a}}
    - {key_id: visible-key-b, principal_id: bob, key: %q, attribution: {tenant_id: tenant-b}}
routing:
  max_attempts: 1
  default_route: "upstream:live-model"
continuity:
  store: postgres
  postgres_dsn: %q
database:
  connection_mode: %s
  schema_mode: verify_only
  max_open_conns: 1
  max_idle_conns: 1
live_visibility: {cluster_scope: %q}
logging: {level: error, format: text}
diagnostics: {enabled: false}
plugins:
  frontends:
    - {id: openai-legacy, enabled: true, config: {}}
  backends:
    - kind: custom-openai-legacy-compatible
      id: upstream
      enabled: true
      config: {backend_prefix: upstream, base_url: %q}
`, keyA, keyB, runtimeDSN, connectionMode, scope, upstreamBaseURL)
}

type delegatedWatchPage struct {
	Scope    string `json:"scope"`
	Coverage string `json:"coverage"`
	Status   string `json:"status"`
	Sessions []struct {
		ALegID   string `json:"a_leg_id"`
		Activity string `json:"activity"`
		Turns    []struct {
			Source string `json:"source"`
			Tenant string `json:"tenant"`
		} `json:"turns"`
	} `json:"sessions"`
	Instances []struct {
		ID       string `json:"id"`
		Revision uint64 `json:"revision"`
		Status   string `json:"status"`
	} `json:"instances"`
}

func getDelegatedSessions(ctx context.Context, t *testing.T, addr, bearer, query string) delegatedWatchPage {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/calls/sessions"+query, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("sessions status=%d %s", resp.StatusCode, body)
	}
	var page delegatedWatchPage
	if err := json.Unmarshal(body, &page); err != nil {
		t.Fatal(err)
	}
	return page
}

func openWatchStream(ctx context.Context, t *testing.T, addr, bearer, query string) (*http.Response, *bufio.Reader) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/calls/watch"+query, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal("protected watch open failed")
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp, bufio.NewReader(resp.Body)
}

func testDelegatedWatchTwoHosts(t *testing.T, admin, runtimeDSN, connectionMode string) {
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	scopeName := fmt.Sprintf("deleg-watch-%d", time.Now().UnixNano())
	const keyA = "deleg-data-key-tenant-a-canary-1234567"
	const keyB = "deleg-data-key-tenant-b-canary-1234567"
	const globalBearer = "deleg-mgmt-global-canary-1234567890"
	const delegateBearer = "deleg-mgmt-delegate-canary-abcdef12"
	_ = admin

	releaseOwnA := make(chan struct{})
	releaseForeignA := make(chan struct{})
	releaseForeignB := make(chan struct{})
	releaseForeignA2 := make(chan struct{})
	releaseOwnA2 := make(chan struct{})
	up := httptest.NewServer(testkit.PausedChatProvider("live-model", map[string]<-chan struct{}{
		"deleg-own-a": releaseOwnA, "deleg-foreign-a": releaseForeignA, "deleg-foreign-b": releaseForeignB,
		"deleg-foreign-a2": releaseForeignA2, "deleg-own-a2": releaseOwnA2,
	}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"live-model"}]}`)
	})))
	defer up.Close()
	defer func() {
		for _, release := range []chan struct{}{releaseOwnA, releaseForeignA, releaseForeignB, releaseForeignA2, releaseOwnA2} {
			select {
			case <-release:
			default:
				close(release)
			}
		}
	}()

	configuration := delegatedScopeConfig(keyA, keyB, runtimeDSN, connectionMode, scopeName, up.URL+"/v1")
	a, b := visibilityfixture.Build(ctx, t, configuration, globalBearer), visibilityfixture.Build(ctx, t, configuration, globalBearer)

	shutCtx, shutCancel := context.WithTimeout(ctx, 5*time.Second)
	err := a.Management.Shutdown(shutCtx)
	shutCancel()
	if err != nil {
		t.Fatal("original management shutdown failed")
	}
	scopedAuth := delegatedScopedAuthorizer{
		globalBearer:   globalBearer,
		delegateBearer: delegateBearer,
		grant:          management.Grant{Actor: "tenant-a-ops", Scope: scope.Qualifier{Tenant: scope.Known("tenant-a")}},
	}
	scopedMgmt, err := cfgreload.New(cfgreload.Options{Address: "127.0.0.1:0", AuthMode: cfgreload.AuthModeBearer, BearerToken: globalBearer, Authorizer: scopedAuth}, a.Host)
	if err != nil {
		t.Fatal(err)
	}
	a.Management = scopedMgmt
	if err := scopedMgmt.Start(ctx); err != nil {
		t.Fatal(err)
	}

	chatOwnA := testkit.OpenPausedChat(ctx, t, a.Data.Client(), a.Data.URL, "upstream:live-model", "deleg-own-a", keyA)
	chatForeignA := testkit.OpenPausedChat(ctx, t, a.Data.Client(), a.Data.URL, "upstream:live-model", "deleg-foreign-a", keyB)
	chatForeignB := testkit.OpenPausedChat(ctx, t, b.Data.Client(), b.Data.URL, "upstream:live-model", "deleg-foreign-b", keyB)

	checkSecrets := func(data string) {
		visibilityfixture.CheckFrame(t, data, keyA, keyB, globalBearer, delegateBearer, "deleg-own-a", "deleg-foreign-a", "deleg-foreign-b", runtimeDSN)
	}

	globalResp, globalBR := openWatchStream(ctx, t, a.Management.Addr(), globalBearer, "?view=recent&scope=cluster")
	if globalResp.StatusCode != http.StatusOK {
		t.Fatalf("global watch status=%d", globalResp.StatusCode)
	}
	firstGlobal := visibilityfixture.ReadEvent(t, globalBR)
	if firstGlobal.Type != "snapshot" || !firstGlobal.Reset {
		t.Fatal("global watch must begin with reset snapshot")
	}
	var global delegatedWatchPage
	for {
		checkSecrets(firstGlobal.Data)
		if err := json.Unmarshal([]byte(firstGlobal.Data), &global); err != nil {
			t.Fatal(err)
		}
		if global.Status == "ok" && len(global.Instances) == 2 &&
			strings.Contains(firstGlobal.Data, chatOwnA.ALegID) &&
			strings.Contains(firstGlobal.Data, chatForeignA.ALegID) &&
			strings.Contains(firstGlobal.Data, chatForeignB.ALegID) {
			break
		}
		firstGlobal = visibilityfixture.ReadEvent(t, globalBR)
	}
	scoped := getDelegatedSessions(ctx, t, scopedMgmt.Addr(), delegateBearer, "?view=recent&scope=cluster")
	if global.Scope != "cluster" || global.Coverage != "observed-instances" {
		t.Fatalf("global scope/coverage: %+v", global)
	}
	if scoped.Scope != "cluster" || scoped.Coverage != "observed-instances" {
		t.Fatalf("scoped scope/coverage: %+v", scoped)
	}
	seenGlobal := map[string]string{}
	for _, row := range global.Sessions {
		for _, turn := range row.Turns {
			seenGlobal[row.ALegID] = turn.Tenant
		}
	}
	if seenGlobal[chatOwnA.ALegID] != "tenant-a" || seenGlobal[chatForeignA.ALegID] != "tenant-b" || seenGlobal[chatForeignB.ALegID] != "tenant-b" {
		t.Fatalf("global must see all tenants in same snapshot: %v own=%q foreignA=%q foreignB=%q", seenGlobal, chatOwnA.ALegID, chatForeignA.ALegID, chatForeignB.ALegID)
	}
	if len(global.Instances) != 2 {
		t.Fatalf("global must see both source incarnations: %+v", global.Instances)
	}
	for _, inst := range global.Instances {
		if inst.Revision == 0 {
			t.Fatalf("global must preserve raw revisions: %+v", global.Instances)
		}
	}
	seenScoped := map[string]string{}
	for _, row := range scoped.Sessions {
		for _, turn := range row.Turns {
			if turn.Tenant != "tenant-a" {
				t.Fatalf("scoped leaked foreign tenant %q in %+v", turn.Tenant, scoped)
			}
			seenScoped[row.ALegID] = turn.Tenant
		}
	}
	if len(seenScoped) != 1 || seenScoped[chatOwnA.ALegID] != "tenant-a" {
		t.Fatalf("scoped must see exactly its own row: %v own=%q", seenScoped, chatOwnA.ALegID)
	}
	if len(scoped.Instances) != 1 {
		t.Fatalf("scoped must retain exactly the mixed source: %+v", scoped.Instances)
	}
	if scoped.Instances[0].Revision != 0 {
		t.Fatalf("scoped mixed-source Revision must be redacted, got %d", scoped.Instances[0].Revision)
	}
	mixedID := scoped.Instances[0].ID
	foundMixed := false
	for _, inst := range global.Instances {
		if inst.ID == mixedID {
			foundMixed = true
		}
	}
	if !foundMixed {
		t.Fatalf("scoped retained source %q must stay usable against global: %+v", mixedID, global.Instances)
	}

	scopedResp, scopedBR := openWatchStream(ctx, t, scopedMgmt.Addr(), delegateBearer, "?view=recent&scope=cluster")
	if scopedResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(scopedResp.Body)
		t.Fatalf("scoped watch status=%d %s", scopedResp.StatusCode, body)
	}
	firstScoped := visibilityfixture.ReadEvent(t, scopedBR)
	if firstScoped.Type != "snapshot" || !firstScoped.Reset {
		t.Fatalf("both watches must start with reset snapshot: %+v %+v", firstGlobal, firstScoped)
	}
	checkSecrets(firstGlobal.Data)
	checkSecrets(firstScoped.Data)
	if strings.Contains(firstScoped.Data, `"tenant-b"`) || strings.Contains(firstScoped.Data, chatForeignA.ALegID) || strings.Contains(firstScoped.Data, chatForeignB.ALegID) {
		t.Fatalf("scoped first frame leaked foreign work: %s", firstScoped.Data)
	}

	chatForeignA2 := testkit.OpenPausedChat(ctx, t, a.Data.Client(), a.Data.URL, "upstream:live-model", "deleg-foreign-a2", keyB)
	foreignSeenGlobal := false
	for i := 0; i < 40 && !foreignSeenGlobal; i++ {
		ev := visibilityfixture.ReadEvent(t, globalBR)
		if ev.Type != "snapshot" || ev.Reset {
			continue
		}
		checkSecrets(ev.Data)
		if strings.Contains(ev.Data, chatForeignA2.ALegID) {
			foreignSeenGlobal = true
		}
	}
	if !foreignSeenGlobal {
		t.Fatal("foreign-only mixed-source change never reached the global watch")
	}
	if ev := visibilityfixture.ReadEventOrHeartbeat(t, scopedBR); ev.Type != "heartbeat" {
		t.Fatalf("foreign-only mixed-source change must not generate a scoped replacement: %s", ev.Data)
	}
	_ = chatForeignA2

	chatOwnA2 := testkit.OpenPausedChat(ctx, t, a.Data.Client(), a.Data.URL, "upstream:live-model", "deleg-own-a2", keyA)
	ownSeenGlobal, ownSeenScoped := false, false
	for i := 0; i < 40 && (!ownSeenGlobal || !ownSeenScoped); i++ {
		if !ownSeenGlobal {
			ev := visibilityfixture.ReadEvent(t, globalBR)
			if ev.Type == "snapshot" && !ev.Reset {
				checkSecrets(ev.Data)
				if strings.Contains(ev.Data, chatOwnA2.ALegID) {
					ownSeenGlobal = true
				}
			}
		}
		if !ownSeenScoped {
			ev := visibilityfixture.ReadEvent(t, scopedBR)
			if ev.Type == "snapshot" && !ev.Reset {
				checkSecrets(ev.Data)
				if !strings.Contains(ev.Data, chatOwnA2.ALegID) {
					t.Fatalf("scoped authorized replacement lost its own row: %s", ev.Data)
				}
				if strings.Contains(ev.Data, `"tenant-b"`) {
					t.Fatalf("scoped authorized replacement leaked foreign work: %s", ev.Data)
				}
				ownSeenScoped = true
			}
		}
	}
	if !ownSeenGlobal || !ownSeenScoped {
		t.Fatal("authorized own change must replace both global and scoped watches")
	}
	_ = chatOwnA

	close(releaseForeignB)
	chatForeignB.Finish()
	b.Close()
	lostScoped, lostGlobal := false, false
	for i := 0; i < 40 && (!lostScoped || !lostGlobal); i++ {
		if !lostGlobal {
			ev := visibilityfixture.ReadEvent(t, globalBR)
			if ev.Type == "snapshot" && !ev.Reset {
				checkSecrets(ev.Data)
				var page delegatedWatchPage
				if err := json.Unmarshal([]byte(ev.Data), &page); err != nil {
					t.Fatal(err)
				}
				if page.Status == "partial" {
					lostGlobal = true
				}
			}
		}
		if !lostScoped {
			ev := visibilityfixture.ReadEvent(t, scopedBR)
			if ev.Type == "snapshot" && !ev.Reset {
				checkSecrets(ev.Data)
				var page delegatedWatchPage
				if err := json.Unmarshal([]byte(ev.Data), &page); err != nil {
					t.Fatal(err)
				}
				if page.Status != "partial" {
					continue
				}
				presentOwn := false
				for _, row := range page.Sessions {
					if row.ALegID == chatOwnA.ALegID || row.ALegID == chatOwnA2.ALegID {
						presentOwn = true
					}
					if row.ALegID == chatForeignB.ALegID || row.ALegID == chatForeignA.ALegID {
						t.Fatalf("scoped health replacement leaked foreign work: %s", ev.Data)
					}
				}
				if presentOwn {
					lostScoped = true
				}
			}
		}
	}
	if !lostGlobal || !lostScoped {
		t.Fatal("stopped source must replace both watches with survivor rows staying")
	}

	_ = globalResp.Body.Close()
	_ = scopedResp.Body.Close()
	close(releaseOwnA)
	close(releaseForeignA)
	close(releaseForeignA2)
	close(releaseOwnA2)
	chatOwnA.Finish()
	chatForeignA.Finish()
	chatForeignA2.Finish()
	chatOwnA2.Finish()
}
