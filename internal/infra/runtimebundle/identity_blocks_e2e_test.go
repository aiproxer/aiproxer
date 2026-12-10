package runtimebundle_test

import (
	"context"
	"errors"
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

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/stdhttp"
	management "github.com/aiproxer/aiproxer/internal/stdhttp/admin/configreload"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	reload "github.com/aiproxer/aiproxer/pkg/aipsdk/configreload"
)

func TestIdentityBlocks_StockHostAcrossReload(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	const prompt = "secret-prompt-canary"
	key := "test-key-canary-" + strings.Repeat("x", 16)
	const bearer = "management-test-key-12345"
	release := make(chan struct{})
	close(release)
	var calls atomic.Int64
	provider := testkit.PausedChatProvider("live-model", map[string]<-chan struct{}{prompt: release}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"live-model"}]}`)
	}))
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			calls.Add(1)
		}
		provider.ServeHTTP(w, r)
	}))
	defer up.Close()
	defer cancel()
	cfg := fmt.Sprintf(`server:
  address: "127.0.0.1:0"
  auth_mode: external
access:
  mode: multi_user
  self_defense:
    enabled: false
  geoip:
    enabled: false
auth:
  handler: local_api_key
  required_level: api_key
  local_api_keys:
    - key_id: live-key
      principal_id: alice
      key: %q
      attribution: {tenant_id: tenant-a, department_id: dept-a}
routing:
  max_attempts: 1
  default_route: "upstream:live-model"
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
    - kind: custom-openai-legacy-compatible
      id: upstream
      enabled: true
      config:
        backend_prefix: upstream
        base_url: %q
`, key, up.URL+"/v1")
	path := filepath.Join(t.TempDir(), "calls.yaml")
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	host, err := runtimebundle.BuildHost(ctx, runtimebundle.BuildHostInput{
		ConfigPath: path, Mandatory: aipsdk.StandardDistributionRequirements(),
		LogWriter: io.Discard, HandlerComposer: stdhttp.ComposeStandardHTTP,
	})
	if err != nil {
		t.Fatal(err)
	}
	hostServeCleanup(t, host)
	data := httptest.NewServer(host.HTTPHandler())
	defer data.Close()
	defer cancel()
	mgmt, err := management.NewHandler(management.Options{Address: "127.0.0.1:0", AuthMode: management.AuthModeBearer, BearerToken: bearer}, host)
	if err != nil {
		t.Fatal(err)
	}

	mutate := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+bearer)
		rec := httptest.NewRecorder()
		mgmt.Mux().ServeHTTP(rec, req)
		return rec
	}
	call := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"upstream:live-model","messages":[{"role":"user","content":"secret-prompt-canary"}],"stream":true}`))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		host.HTTPHandler().ServeHTTP(rec, req)
		return rec
	}
	const blockPath = "/blocks/principals/live-key"
	for _, tc := range []struct {
		token, origin string
		want          int
	}{{"", "", 401}, {bearer, "https://untrusted.example", 403}} {
		req := httptest.NewRequest(http.MethodPut, blockPath, strings.NewReader(`{}`))
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		rec := httptest.NewRecorder()
		mgmt.Mux().ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Fatalf("management guard got %d want %d", rec.Code, tc.want)
		}
	}
	if r := mutate(http.MethodGet, "/blocks/principals", ""); r.Code != 200 || strings.TrimSpace(r.Body.String()) != "[]" {
		t.Fatalf("unexpected initial rules: %d %s", r.Code, r.Body.String())
	}
	for _, body := range []string{`null`, `{"ttl":"0s"}`, `{"ttl":null}`, `{"ttl":"721h"}`, `{"unexpected":true}`, `{"reason":"` + strings.Repeat("x", 4096) + `"}`} {
		if r := mutate(http.MethodPut, blockPath, body); r.Code != 400 {
			t.Fatalf("invalid body accepted: %d", r.Code)
		}
	}

	blocks := []struct{ kind, id string }{{"credential", "live-key"}, {"principal", "alice"}, {"tenant", "tenant-a"}, {"department", "dept-a"}}
	for _, block := range blocks {
		if r := mutate(http.MethodPut, "/blocks/principals/"+block.id, `{"kind":"`+block.kind+`","reason":"compromised"}`); r.Code != 200 {
			t.Fatalf("put %s: %d %s", block.kind, r.Code, r.Body.String())
		}
		if r := call(); r.Code != 403 {
			t.Fatalf("%s admission: %d %s", block.kind, r.Code, r.Body.String())
		}
		if r := mutate(http.MethodDelete, "/blocks/principals/"+block.id+"?kind="+block.kind, ""); r.Code != 204 {
			t.Fatalf("delete %s: %d %s", block.kind, r.Code, r.Body.String())
		}
	}
	for _, block := range blocks {
		if r := mutate(http.MethodPut, "/blocks/principals/"+block.id, `{"kind":"`+block.kind+`"}`); r.Code != 200 {
			t.Fatalf("reinstall %s: %d %s", block.kind, r.Code, r.Body.String())
		}
	}
	if r := mutate(http.MethodGet, "/blocks/principals", ""); r.Code != 200 || !strings.Contains(r.Body.String(), `"id":"live-key"`) || r.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("list: %d %s", r.Code, r.Body.String())
	}
	if r := call(); r.Code != 403 {
		t.Fatalf("blocked: %d %s", r.Code, r.Body.String())
	}
	replacement := filepath.Join(filepath.Dir(path), "replacement.yaml")
	if err := os.WriteFile(replacement, []byte(strings.Replace(cfg, "max_attempts: 1", "max_attempts: 2", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := replaceTestFile(replacement, path); err != nil {
		t.Fatal(err)
	}
	if result := host.Reload(ctx, reload.Trigger{Kind: reload.TriggerAPI}); result.Category != reload.ResultPublished {
		t.Fatalf("reload: %+v", result)
	}
	if r := call(); r.Code != 403 {
		t.Fatalf("reload lost block: %d %s", r.Code, r.Body.String())
	}
	if calls.Load() != 0 {
		t.Fatalf("blocked requests opened %d calls", calls.Load())
	}
	for i, block := range blocks {
		if r := mutate(http.MethodDelete, "/blocks/principals/"+block.id+"?kind="+block.kind, ""); r.Code != 204 || r.Body.Len() != 0 {
			t.Fatalf("delete %s: %d %q", block.kind, r.Code, r.Body.String())
		}
		if i < len(blocks)-1 {
			if r := call(); r.Code != 403 {
				t.Fatalf("remaining %s block lost on reload: %d %s", blocks[i+1].kind, r.Code, r.Body.String())
			}
		}
	}
	if r := call(); r.Code != 200 {
		t.Fatalf("unblocked: %d %s", r.Code, r.Body.String())
	}
	if calls.Load() != 1 {
		t.Fatalf("expected one upstream call, got %d", calls.Load())
	}
	coord := runtimebundle.HostProcess(host).ALegLifecycle
	target := coord.StartObservedALeg("shared-lineage", false, leglifecycle.LiveFacts{Principal: "alice", Credential: "live-key"})
	sibling := coord.StartObservedALeg("shared-lineage", false, leglifecycle.LiveFacts{Principal: "alice", Credential: "sibling-key"})
	defer target.End()
	defer sibling.End()
	if r := mutate(http.MethodPut, blockPath, `{"kind":"credential","terminate_live":true}`); r.Code != 200 {
		t.Fatalf("terminate matching: %d %s", r.Code, r.Body.String())
	}
	if !errors.Is(target.Err(), leglifecycle.ErrOperatorTerminated) || sibling.Err() != nil {
		t.Fatalf("credential isolation: target=%v sibling=%v", target.Err(), sibling.Err())
	}
	if r := mutate(http.MethodPost, "/calls/shared-lineage/terminate", `{"block_session":true}`); r.Code != 200 {
		t.Fatalf("session block: %d %s", r.Code, r.Body.String())
	}
	if err := os.WriteFile(replacement, []byte(strings.Replace(cfg, "max_attempts: 1", "max_attempts: 3", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := replaceTestFile(replacement, path); err != nil {
		t.Fatal(err)
	}
	if result := host.Reload(ctx, reload.Trigger{Kind: reload.TriggerAPI}); result.Category != reload.ResultPublished {
		t.Fatalf("second reload: %+v", result)
	}
	if rows := host.SessionBlocks(); len(rows) != 1 || rows[0].ALegID != "shared-lineage" {
		t.Fatalf("reload lost session block: %+v", rows)
	}
	if coord.StartObservedALeg("shared-lineage", true, leglifecycle.LiveFacts{}) != nil {
		t.Fatal("blocked lineage admitted after reload")
	}
}
