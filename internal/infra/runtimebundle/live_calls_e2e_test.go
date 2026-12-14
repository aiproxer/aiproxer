package runtimebundle_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/stdhttp"
	management "github.com/aiproxer/aiproxer/internal/stdhttp/admin/configreload"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	reload "github.com/aiproxer/aiproxer/pkg/aipsdk/configreload"
)

func TestLiveCalls_StockHostAcrossReload(t *testing.T) {
	t.Parallel()
	testLiveCallsStockHost(t, "list")
}

func TestCallSessions_StockHostRecentIdle(t *testing.T) {
	t.Parallel()
	testLiveCallsStockHost(t, "sessions")
}

func TestOperatorTerminate_StockHostAcrossReload(t *testing.T) {
	t.Parallel()
	testLiveCallsStockHost(t, "committed")
}

func TestOperatorTerminate_StockHostBeforeCommit(t *testing.T) {
	t.Parallel()
	testLiveCallsStockHost(t, "opening")
}

func TestBulkTerminate_StockHostAcrossReload(t *testing.T) {
	t.Parallel()
	testLiveCallsStockHost(t, "bulk")
}

func testLiveCallsStockHost(t *testing.T, mode string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	const prompt = "secret-prompt-canary"
	key := "test-key-canary-" + strings.Repeat("x", 16)
	const bearer = "management-test-key-12345"
	release := make(chan struct{})
	opening, upstreamCanceled := make(chan struct{}), make(chan struct{})
	models := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"live-model"}]}`)
	})
	provider := testkit.PausedChatProvider("live-model", map[string]<-chan struct{}{prompt: release}, models)
	if mode == "opening" {
		provider = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				models.ServeHTTP(w, r)
				return
			}
			_, _ = io.Copy(io.Discard, r.Body)
			close(opening)
			<-r.Context().Done()
			close(upstreamCanceled)
		})
	}
	up := httptest.NewServer(provider)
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
	var sessionHTTP *httptest.Server
	if mode == "sessions" {
		sessionHTTP = httptest.NewServer(mgmt.Mux())
		defer sessionHTTP.Close()
	}
	get := func(path, token, origin string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		rec := httptest.NewRecorder()
		if sessionHTTP != nil {
			networkReq, err := http.NewRequestWithContext(ctx, http.MethodGet, sessionHTTP.URL+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			networkReq.Header = req.Header
			response, err := sessionHTTP.Client().Do(networkReq)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = response.Body.Close() }()
			for k, v := range response.Header {
				rec.Header()[k] = v
			}
			rec.WriteHeader(response.StatusCode)
			if _, err := io.Copy(rec, response.Body); err != nil {
				t.Fatal(err)
			}
		} else {
			mgmt.Mux().ServeHTTP(rec, req)
		}
		return rec
	}
	if mode == "sessions" {
		if r := get("/calls/sessions", "", ""); r.Code != 401 {
			t.Fatalf("session auth: %d %s", r.Code, r.Body)
		}
		if r := get("/calls/sessions", bearer, "https://untrusted.example"); r.Code != 403 {
			t.Fatalf("session browser guard: %d", r.Code)
		}
		r := httptest.NewRequest(http.MethodGet, "/calls/sessions", nil)
		r.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		host.HTTPHandler().ServeHTTP(w, r)
		if w.Code != 404 {
			t.Fatalf("sessions exposed on data plane: %d", w.Code)
		}
	}
	if r := get("/calls", "", ""); r.Code != 401 {
		t.Fatalf("unauthenticated management status %d", r.Code)
	}
	if r := get("/calls", bearer, "https://untrusted.example"); r.Code != 403 {
		t.Fatalf("browser management status %d", r.Code)
	}
	req := httptest.NewRequest(http.MethodGet, "/calls", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	host.HTTPHandler().ServeHTTP(rec, req)
	if rec.Code != 404 {
		t.Fatalf("data plane /calls status %d", rec.Code)
	}
	if r := get("/calls", bearer, ""); r.Code != 200 || strings.TrimSpace(r.Body.String()) != "[]" {
		t.Fatalf("initial list: %d %s", r.Code, r.Body.String())
	}

	if mode == "opening" {
		checkOperatorBeforeCommit(ctx, t, data, mgmt, prompt, key, bearer, opening, upstreamCanceled)
		return
	}
	var paused testkit.PausedChat
	if mode == "committed" || mode == "bulk" {
		paused = openTerminatedChat(ctx, t, data, prompt, key)
	} else {
		paused = testkit.OpenPausedChat(ctx, t, data.Client(), data.URL, "upstream:live-model", prompt, key)
	}
	checkLive := func() {
		t.Helper()
		r := get("/calls?tenant=tenant-a&principal=alice&department=dept-a&backend=upstream&model=live-model&state=bridged&client_ip=127.0.0.1&limit=1", bearer, "")
		if r.Code != 200 || r.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("list: %d %s", r.Code, r.Body.String())
		}
		var rows []struct {
			ALegID string `json:"a_leg_id"`
			Turns  []struct {
				Agent      string `json:"agent"`
				Frontend   string `json:"frontend"`
				Credential string `json:"credential_id"`
				BLegs      []struct {
					State string `json:"state"`
				} `json:"b_legs"`
			} `json:"turns"`
		}
		if err := json.Unmarshal(r.Body.Bytes(), &rows); err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].ALegID != paused.ALegID || len(rows[0].Turns) != 1 || rows[0].Turns[0].Frontend != "openai-legacy" || rows[0].Turns[0].Credential != "live-key" || len(rows[0].Turns[0].BLegs) != 1 || rows[0].Turns[0].BLegs[0].State != "bridged" {
			t.Fatalf("missing call: %s", r.Body.String())
		}
		wantAgent := "unknown"
		if mode == "committed" || mode == "bulk" {
			wantAgent = "codex"
		}
		if rows[0].Turns[0].Agent != wantAgent {
			t.Fatalf("safe captured agent=%q, want %q: %s", rows[0].Turns[0].Agent, wantAgent, r.Body)
		}
		if filtered := get("/calls?agent="+wantAgent+"&credential=live-key&frontend=openai-legacy", bearer, ""); filtered.Code != 200 || !strings.Contains(filtered.Body.String(), paused.ALegID) {
			t.Fatalf("captured read attribution: %d %s", filtered.Code, filtered.Body)
		}
		for _, secret := range []string{prompt, key, bearer, "private-ua-canary", "codex_cli_rs/0.42.0"} {
			if strings.Contains(r.Body.String(), secret) {
				t.Fatal("live metadata contained secret or content")
			}
		}
		if r := get("/calls?tenant=other", bearer, ""); r.Code != 200 || strings.TrimSpace(r.Body.String()) != "[]" {
			t.Fatalf("other tenant: %d %s", r.Code, r.Body.String())
		}
	}
	checkLive()
	if mode == "sessions" {
		r := get("/calls/sessions?view=active&credential=live-key&frontend=openai-legacy", bearer, "")
		if r.Code != 200 || !strings.Contains(r.Body.String(), `"activity":"active"`) || !strings.Contains(r.Body.String(), paused.ALegID) {
			t.Fatalf("stock session active: %d %s", r.Code, r.Body)
		}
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
	checkLive()
	if mode == "committed" || mode == "bulk" {
		post := func(token, origin, body string) *httptest.ResponseRecorder {
			path := "/calls/" + paused.ALegID + "/terminate"
			if mode == "bulk" {
				path = "/calls/terminate?tenant=tenant-a&backend=upstream&model=live-model&state=bridged"
			}
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+token)
			if origin != "" {
				req.Header.Set("Origin", origin)
			}
			r := httptest.NewRecorder()
			mgmt.Mux().ServeHTTP(r, req)
			return r
		}
		if r := post("wrong", "", `{}`); r.Code != 401 {
			t.Fatalf("unauthorized: %d", r.Code)
		}
		if r := post(bearer, "https://untrusted.example", `{}`); r.Code != 403 {
			t.Fatalf("browser: %d", r.Code)
		}
		if r := post(bearer, "", `{"unexpected":true}`); r.Code != 400 {
			t.Fatalf("invalid body: %d", r.Code)
		}
		checkLive()
		if r := post(bearer, "", `{"reason":"secret-operator-note"}`); r.Code != 200 {
			t.Fatalf("terminate: %d %s", r.Code, r.Body.String())
		}
		paused.Finish()
		if r := post(bearer, "", `{}`); r.Code != 404 {
			t.Fatalf("ended terminate: %d %s", r.Code, r.Body.String())
		}
	} else {
		close(release)
		paused.Finish()
	}
	if r := get("/calls", bearer, ""); r.Code != 200 || strings.TrimSpace(r.Body.String()) != "[]" {
		t.Fatalf("ended list: %d %s", r.Code, r.Body.String())
	}
	if mode == "sessions" {
		for _, view := range []string{"recent", "idle"} {
			r := get("/calls/sessions?view="+view+"&backend=upstream&model=live-model&credential=live-key", bearer, "")
			if r.Code != 200 || r.Header().Get("Cache-Control") != "no-store" || !strings.Contains(r.Body.String(), paused.ALegID) || !strings.Contains(r.Body.String(), `"activity":"idle"`) || !strings.Contains(r.Body.String(), `"ended_at"`) {
				t.Fatalf("stock ended %s lost released metadata: %d %s", view, r.Code, r.Body)
			}
			for _, secret := range []string{prompt, key, bearer, "private-ua-canary"} {
				if strings.Contains(r.Body.String(), secret) {
					t.Fatal("session leaked secret/content")
				}
			}
		}
		if r := get("/calls/sessions?view=active", bearer, ""); r.Code != 200 || !strings.Contains(r.Body.String(), `"sessions":[]`) {
			t.Fatalf("history became active: %d %s", r.Code, r.Body)
		}
	}
}

func checkOperatorBeforeCommit(ctx context.Context, t *testing.T, data *httptest.Server, mgmt *management.Handler, prompt, key, bearer string, opening, upstreamCanceled <-chan struct{}) {
	t.Helper()
	body := fmt.Sprintf(`{"model":"upstream:live-model","stream":true,"messages":[{"role":"user","content":%q}]}`, prompt)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, data.URL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	type outcome struct {
		resp *http.Response
		err  error
	}
	done := make(chan outcome, 1)
	go func() { resp, err := data.Client().Do(req); done <- outcome{resp, err} }()
	select {
	case <-opening:
	case <-ctx.Done():
		t.Fatal("upstream Open did not start")
	}
	listReq := httptest.NewRequest(http.MethodGet, "/calls", nil)
	listReq.Header.Set("Authorization", "Bearer "+bearer)
	list := httptest.NewRecorder()
	mgmt.Mux().ServeHTTP(list, listReq)
	var rows []struct {
		ALegID string `json:"a_leg_id"`
		Turns  []struct {
			BLegs []struct {
				State string `json:"state"`
			} `json:"b_legs"`
		} `json:"turns"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &rows); err != nil {
		t.Fatal(err)
	}
	if list.Code != 200 || len(rows) != 1 || len(rows[0].Turns) != 1 || len(rows[0].Turns[0].BLegs) != 1 || rows[0].Turns[0].BLegs[0].State != "launching" {
		t.Fatalf("opening inventory: %d %s", list.Code, list.Body.String())
	}
	terminate := httptest.NewRequest(http.MethodPost, "/calls/"+rows[0].ALegID+"/terminate", strings.NewReader(`{"reason":"secret-operator-note"}`))
	terminate.Header.Set("Authorization", "Bearer "+bearer)
	accepted := httptest.NewRecorder()
	mgmt.Mux().ServeHTTP(accepted, terminate)
	if accepted.Code != 202 {
		t.Fatalf("terminate: %d %s", accepted.Code, accepted.Body.String())
	}
	select {
	case <-upstreamCanceled:
	case <-ctx.Done():
		t.Fatal("upstream transport was not canceled")
	}
	select {
	case out := <-done:
		if out.err != nil {
			t.Fatal(out.err)
		}
		defer func() { _ = out.resp.Body.Close() }()
		body, err := io.ReadAll(out.resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if out.resp.StatusCode != 500 || !strings.Contains(string(body), "call terminated by operator") || strings.Contains(string(body), "secret-operator-note") || !strings.Contains(out.resp.Header.Get("Content-Type"), "application/json") {
			t.Fatalf("pre-commit response: %d %s", out.resp.StatusCode, body)
		}
	case <-ctx.Done():
		t.Fatal("HTTP request did not finish")
	}
}

func openTerminatedChat(ctx context.Context, t *testing.T, data *httptest.Server, prompt, key string) testkit.PausedChat {
	t.Helper()
	body := fmt.Sprintf(`{"model":"upstream:live-model","stream":true,"messages":[{"role":"user","content":%q}]}`, prompt)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, data.URL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("User-Agent", "codex_cli_rs/0.42.0 private-ua-canary")
	resp, err := data.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.StatusCode != 200 {
		t.Fatalf("chat status %d", resp.StatusCode)
	}
	reader := bufio.NewReader(resp.Body)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(line, prompt+"-before") {
			break
		}
	}
	return testkit.PausedChat{ALegID: resp.Header.Get(aipsdk.HeaderALegID), Finish: func() {
		t.Helper()
		tail, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		text := string(tail)
		if strings.Count(text, `"error"`) != 1 || !strings.Contains(text, "call terminated by operator") || strings.Contains(text, "[DONE]") || strings.Contains(text, "secret-operator-note") || strings.Contains(text, prompt+"-after") {
			t.Fatalf("terminal: %s", text)
		}
	}}
}
