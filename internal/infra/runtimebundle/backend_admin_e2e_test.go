package runtimebundle_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/policy"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/stdhttp"
	management "github.com/aiproxer/aiproxer/internal/stdhttp/admin/configreload"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	reload "github.com/aiproxer/aiproxer/pkg/aipsdk/configreload"
)

func TestBackendAdmin_StockRoutingAndReload(t *testing.T) {
	t.Parallel()
	for _, durable := range []bool{false, true} {
		t.Run(fmt.Sprintf("durable=%t", durable), func(t *testing.T) { testBackendAdminRouting(t, durable) })
	}
}

func testBackendAdminRouting(t *testing.T, durable bool) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	release := make(chan struct{})
	scopedRelease := make(chan struct{})
	var callsA, callsB atomic.Int32
	var hideM1 atomic.Bool
	provider := func(label string, calls *atomic.Int32) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/models" {
				w.Header().Set("Content-Type", "application/json")
				if hideM1.Load() {
					_, _ = fmt.Fprint(w, `{"object":"list","data":[{"id":"m2"}]}`)
				} else {
					_, _ = fmt.Fprint(w, `{"object":"list","data":[{"id":"m1"},{"id":"m2"}]}`)
				}
				return
			}
			calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-test\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":%q},\"finish_reason\":null}]}\n\ndata: [DONE]\n\n", label)
		})
	}
	upA := httptest.NewServer(testkit.PausedChatProvider("m1", map[string]<-chan struct{}{"held": release, "scoped-held": scopedRelease}, provider("backend-a", &callsA)))
	defer upA.Close()
	upB := httptest.NewServer(provider("backend-b", &callsB))
	defer upB.Close()
	defer cancel()
	backend := func(id, url string) string {
		return fmt.Sprintf(`    - kind: custom-openai-legacy-compatible
      id: %s
      enabled: true
      config:
        backend_prefix: %s
        base_url: %q
`, id, id, url+"/v1")
	}
	a, b := backend("a", upA.URL), backend("b", upB.URL)
	prefix := `server:
  address: "127.0.0.1:0"
routing:
  max_attempts: 3
  default_route: "b:m1"
  health:
    circuit_breaker:
      enabled: true
      failure_threshold: 1
      open_for: 1h
continuity:
  in_memory: true
  store: memory
logging:
  level: error
  format: text
diagnostics:
  enabled: false
plugins:
  frontends:
    - id: openai-legacy
      enabled: true
      config: {}
  backends:
`
	if durable {
		prefix = strings.Replace(prefix, "  in_memory: true\n  store: memory", fmt.Sprintf("  store: sqlite\n  sqlite_path: %q", filepath.Join(t.TempDir(), "continuity.db")), 1)
		prefix = "backend_overrides:\n  scope: inference\n  instance_id: stable-slot\n" + prefix
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(prefix+a+b), 0o600); err != nil {
		t.Fatal(err)
	}
	host, err := runtimebundle.BuildHost(ctx, runtimebundle.BuildHostInput{ConfigPath: path, Mandatory: aipsdk.StandardDistributionRequirements(), LogWriter: io.Discard, HandlerComposer: stdhttp.ComposeStandardHTTP})
	if err != nil {
		t.Fatal(err)
	}
	hostServeCleanup(t, host)
	data := httptest.NewServer(host.HTTPHandler())
	defer data.Close()
	defer cancel()
	const token = "management-test-token-12345"
	mgmt, err := management.NewHandler(management.Options{Address: "127.0.0.1:0", AuthMode: management.AuthModeBearer, BearerToken: token}, host)
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		mgmt.Mux().ServeHTTP(rec, r)
		if rec.Code != status {
			t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body.String())
		}
		return rec
	}
	check := func(want string) {
		t.Helper()
		r := request("GET", "/backends", "", 200)
		var rows []management.BackendState
		if err := json.Unmarshal(r.Body.Bytes(), &rows); err != nil {
			t.Fatal(err)
		}
		if want == "absent" {
			if len(rows) != 1 || rows[0].ID != "b" {
				t.Fatalf("rows %+v", rows)
			}
			return
		}
		if len(rows) != 2 || rows[0].ID != "a" || rows[0].AdminState != want || rows[1].AdminState != "enabled" {
			t.Fatalf("rows %+v", rows)
		}
	}
	chat := func(model, want string) {
		t.Helper()
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(fmt.Sprintf(`{"model":%q,"stream":true,"messages":[{"role":"user","content":"hello"}]}`, model)))
		r.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		host.HTTPHandler().ServeHTTP(rec, r)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("chat %s: %d %s", model, rec.Code, rec.Body.String())
		}
	}
	check("enabled")
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		path := "/backends"
		if method == http.MethodPut {
			path += "/a/disable"
		}
		rec := httptest.NewRecorder()
		mgmt.Mux().ServeHTTP(rec, httptest.NewRequest(method, path, nil))
		if rec.Code != 401 {
			t.Fatalf("unprotected management endpoint %s: %d", path, rec.Code)
		}
		rec = httptest.NewRecorder()
		host.HTTPHandler().ServeHTTP(rec, httptest.NewRequest(method, path, nil))
		if rec.Code != 404 {
			t.Fatalf("data plane endpoint %s: %d", path, rec.Code)
		}
	}
	request("PUT", "/backends/a/disable", `{"unknown":true}`, 400)
	request("PUT", "/backends/a/enable", `{"terminate_bridged":true}`, 400)
	lease, ok := runtimebundle.HostManager(host).Acquire()
	if !ok {
		t.Fatal("active generation unavailable")
	}
	gen, ok := lease.RequestPlane().(runtimebundle.GenerationRuntime)
	if !ok {
		lease.Release()
		t.Fatal("active plane is not a generation runtime")
	}
	ex := runtimebundle.GenerationExecutorOf(gen)
	sink, ok := ex.CandidateHealth.(policy.RoutingAttemptOutcomeSink)
	if !ok {
		lease.Release()
		t.Fatal("missing breaker outcome sink")
	}
	sink.OnRoutingAttemptOutcome("a:m2", aipapi.AttemptSurfacedFailure)
	lease.Release()
	paused := testkit.OpenPausedChat(ctx, t, data.Client(), data.URL, "a:m1", "held", "")
	request("PUT", "/backends/a/disable", `{"reason":"maintenance"}`, 200)
	check("disabled")
	chat("a:m1|a:m2|b:m1", "backend-b")
	if callsA.Load() != 0 {
		t.Fatalf("disabled backend called: %d", callsA.Load())
	}
	close(release)
	paused.Finish()
	request("PUT", "/backends/a/enable", "", 200)
	chat("a:m2|b:m1", "backend-b")
	chat("a:m1|b:m1", "backend-a")
	var breakerRows []management.BackendState
	if err := json.Unmarshal(request("GET", "/backends", "", 200).Body.Bytes(), &breakerRows); err != nil {
		t.Fatal(err)
	}
	if len(breakerRows[0].BreakerExcluded) != 1 || breakerRows[0].BreakerExcluded[0] != "a:m2" {
		t.Fatalf("breaker state lost: %+v", breakerRows)
	}
	wantDurability := "process-local"
	if durable {
		wantDurability = "durable"
	}
	setScope := func(rule management.BackendExclusionRule, disabled bool) {
		t.Helper()
		body := map[string]any{"disabled": disabled}
		if rule.FactoryKind != "" {
			body["factory_kind"] = rule.FactoryKind
		} else {
			body["backend"], body["model"] = rule.Backend, rule.Model
		}
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r := request("PUT", "/backends/exclusions", string(raw), 200)
		var list management.BackendExclusionList
		if err := json.Unmarshal(r.Body.Bytes(), &list); err != nil || list.Durability != wantDurability {
			t.Fatalf("scope %+v: list=%+v err=%v", rule, list, err)
		}
	}
	checkScopes := func(count int) {
		t.Helper()
		var list management.BackendExclusionList
		err := json.Unmarshal(request("GET", "/backends/exclusions", "", 200).Body.Bytes(), &list)
		if err != nil || list.Durability != wantDurability || list.Rules == nil || len(list.Rules) != count {
			t.Fatalf("scope count want=%d got=%+v err=%v", count, list, err)
		}
	}
	scopedPaused := testkit.OpenPausedChat(ctx, t, data.Client(), data.URL, "a:m1", "scoped-held", "")
	setScope(management.BackendExclusionRule{Backend: "a", Model: "m1"}, true)
	request("PUT", "/backends/a/disable", "", 200)
	request("PUT", "/backends/a/enable", "", 200)
	beforeA := callsA.Load()
	chat("a:m1?temperature=0.2|b:m1", "backend-b")
	if callsA.Load() != beforeA {
		t.Fatal("model exclusion opened decorated candidate")
	}
	chat("a:other-logical-model|b:m1", "backend-a")
	close(scopedRelease)
	scopedPaused.Finish()
	setScope(management.BackendExclusionRule{FactoryKind: "custom-openai-legacy-compatible"}, true)
	setScope(management.BackendExclusionRule{Backend: "a", Model: "m1"}, false)
	request("PUT", "/backends/a/enable", "", 200)
	allExcluded := func() {
		t.Helper()
		beforeA, beforeB := callsA.Load(), callsB.Load()
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"a:m1!b:m1","stream":true,"messages":[{"role":"user","content":"hello"}]}`))
		r.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		host.HTTPHandler().ServeHTTP(rec, r)
		if rec.Code == 200 || callsA.Load() != beforeA || callsB.Load() != beforeB {
			t.Fatalf("all excluded status=%d opens=%d/%d", rec.Code, callsA.Load()-beforeA, callsB.Load()-beforeB)
		}
	}
	allExcluded()
	setScope(management.BackendExclusionRule{Backend: "a", Model: "m1"}, true)
	registry := runtimebundle.HostModelRegistryRuntime(host)
	if registry == nil || registry.BoundView().ResolveNamedModel("m1") == (routing.NamedModelMatch{}) {
		t.Fatal("expected discovered m1 before withdrawal")
	}
	hideM1.Store(true)
	registry.RunRefresh(ctx)
	if registry.BoundView().ResolveNamedModel("m1") != (routing.NamedModelMatch{}) {
		t.Fatal("m1 did not disappear from inventory")
	}
	checkScopes(2)
	hideM1.Store(false)
	registry.RunRefresh(ctx)
	if registry.BoundView().ResolveNamedModel("m1") == (routing.NamedModelMatch{}) {
		t.Fatal("m1 did not reappear in inventory")
	}
	checkScopes(2)
	request("PUT", "/backends/a/disable", "", 200)
	if durable {
		if err := host.Close(ctx); err != nil {
			t.Fatal(err)
		}
		host, err = runtimebundle.BuildHost(ctx, runtimebundle.BuildHostInput{ConfigPath: path, Mandatory: aipsdk.StandardDistributionRequirements(), LogWriter: io.Discard, HandlerComposer: stdhttp.ComposeStandardHTTP})
		if err != nil {
			t.Fatal(err)
		}
		hostServeCleanup(t, host)
		mgmt, err = management.NewHandler(management.Options{Address: "127.0.0.1:0", AuthMode: management.AuthModeBearer, BearerToken: token}, host)
		if err != nil {
			t.Fatal(err)
		}
		check("disabled")
		checkScopes(2)
		allExcluded()
	}
	replace := func(cfg string, want bool) {
		t.Helper()
		tmp := filepath.Join(filepath.Dir(path), "replacement.yaml")
		if err := os.WriteFile(tmp, []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := replaceTestFile(tmp, path); err != nil {
			t.Fatal(err)
		}
		res := host.Reload(ctx, reload.Trigger{Kind: reload.TriggerAPI})
		if (res.Category == reload.ResultPublished) != want {
			t.Fatalf("reload %+v", res)
		}
	}
	replace("not: [valid", false)
	check("disabled")
	checkScopes(2)
	replace(strings.Replace(prefix, "max_attempts: 3", "max_attempts: 2", 1)+a+b, true)
	check("disabled")
	checkScopes(2)
	replace(prefix+b, true)
	check("absent")
	checkScopes(1)
	request("PUT", "/backends/a/disable", "", 404)
	replace(prefix+a+b, true)
	check("enabled")
	checkScopes(1)
	oldLease, ok := runtimebundle.HostManager(host).Acquire()
	if !ok {
		t.Fatal("old generation unavailable")
	}
	defer oldLease.Release()
	oldGen, ok := oldLease.RequestPlane().(runtimebundle.GenerationRuntime)
	if !ok {
		t.Fatal("old generation runtime unavailable")
	}
	oldExecutor := runtimebundle.GenerationExecutorOf(oldGen)
	reboundA := strings.Replace(a, "kind: custom-openai-legacy-compatible", "kind: custom-openai-responses-compatible", 1)
	replace(prefix+reboundA+b, true)
	newLease, ok := runtimebundle.HostManager(host).Acquire()
	if !ok {
		t.Fatal("new generation unavailable")
	}
	newGen, ok := newLease.RequestPlane().(runtimebundle.GenerationRuntime)
	if !ok {
		newLease.Release()
		t.Fatal("new generation runtime unavailable")
	}
	newExecutor := runtimebundle.GenerationExecutorOf(newGen)
	oldRules, newRules := oldExecutor.AdminExclusions(), newExecutor.AdminExclusions()
	newLease.Release()
	if !oldRules.Excludes("a", "m1") || newRules.Excludes("a", "m1") || !newRules.Excludes("b", "m1") {
		t.Fatalf("generation factory mapping changed: old=%+v new=%+v", oldRules, newRules)
	}
	replace(prefix+a+b, true)
	setScope(management.BackendExclusionRule{FactoryKind: "custom-openai-legacy-compatible"}, false)
	checkScopes(0)
	chat("a:m1|b:m1", "backend-a")
}
