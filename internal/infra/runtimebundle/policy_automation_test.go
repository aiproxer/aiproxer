package runtimebundle_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	coregeoip "github.com/aiproxer/aiproxer/internal/core/geoip"
	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/pluginreg"
	"github.com/aiproxer/aiproxer/internal/stdhttp"
	mgmt "github.com/aiproxer/aiproxer/internal/stdhttp/admin/configreload"
	"github.com/aiproxer/aiproxer/internal/testkit/localstubreg"
	sdkreload "github.com/aiproxer/aiproxer/pkg/aipsdk/configreload"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
)

type policyFeedTransport func(*http.Request) (*http.Response, error)

func (f policyFeedTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

const policyStockConfig = `server:
  address: "127.0.0.1:0"
  auth_mode: external
access:
  mode: multi_user
  self_defense:
    enabled: false
  geoip:
    enabled: false
    client_ip:
      source: x_forwarded_for
      trusted_proxies: ["10.0.0.0/8"]
auth:
  handler: local_api_key
  required_level: api_key
  local_api_keys:
    - key_id: k1
      principal_id: p1
      key: sk-policy-data-key-canary-12345
routing:
  max_attempts: 1
  default_route: "local:stub-default"
continuity:
  in_memory: true
  store: memory
logging:
  level: info
  format: text
diagnostics:
  enabled: false
plugins:
  frontends:
    - id: openai-legacy
      enabled: true
      config: {}
  backends:
    - kind: local-stub
      id: local
      enabled: true
      config: {text: ok}
`

// Only the existing private infrastructure client is supplied. Construction,
// generation compilation, guarded publication, binding, reload and shutdown are
// the stock operations, with the in-process local backend fixture (no listener).
func policyStockHost(t *testing.T, client *http.Client, logs io.Writer) (*runtimebundle.Host, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "policy.yaml")
	if err := os.WriteFile(path, []byte(policyStockConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	host, err := runtimebundle.BuildPolicyAutomationHostForTest(t.Context(), runtimebundle.BuildHostInput{ConfigPath: path, LogWriter: logs, HandlerComposer: stdhttp.ComposeStandardHTTP, RegistrySetup: func(reg *pluginreg.Registry) error { return localstubreg.RegisterInProcess(reg) }}, client)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := host.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return host, path
}

func policyManagementCall(t *testing.T, h http.Handler, method, path, body string, want int) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer management-policy-global")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != want {
		t.Fatalf("management %s %s: %d want %d: %s", method, path, w.Code, want, w.Body)
	}
	return w
}

func TestPolicyAutomation_StockHostSourceReloadManualAndJoin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
		var failFeed atomic.Bool
		transport := policyFeedTransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/blocked" {
				close(started)
				<-r.Context().Done()
				close(canceled)
				<-release
			}
			if failFeed.Load() && r.URL.Path != "/blocked" {
				return nil, errors.New("feed-private-error-canary")
			}
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("::ffff:198.51.100.1\n203.0.113.1\n"))}, nil
		})
		client := &http.Client{Transport: &transport}
		var logs bytes.Buffer
		host, path := policyStockHost(t, client, &logs)
		ps := runtimebundle.HostProcess(host)
		owner := host.IPBlocks()
		if _, err := owner.Put(netip.MustParsePrefix("192.0.2.1/32"), 0, ""); err != nil {
			t.Fatal(err)
		}
		admin, err := mgmt.New(mgmt.Options{AuthMode: mgmt.AuthModeBearer, BearerToken: "management-policy-global"}, host)
		if err != nil {
			t.Fatal(err)
		}
		call := func(method, path, body string, want int) *httptest.ResponseRecorder {
			return policyManagementCall(t, admin.Handler(), method, path, body, want)
		}
		data := func(remote, forwarded, key string, want int) {
			t.Helper()
			r := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
			r.RemoteAddr = remote
			r.Header.Set("X-Forwarded-For", forwarded)
			if key != "" {
				r.Header.Set("Authorization", "Bearer "+key)
			}
			w := httptest.NewRecorder()
			host.HTTPHandler().ServeHTTP(w, r)
			if w.Code != want {
				t.Fatalf("data remote=%s forwarded=%s auth=%t: %d want %d: %s", remote, forwarded, key != "", w.Code, want, w.Body)
			}
		}
		const key = "sk-policy-data-key-canary-12345"
		const route = mgmt.PolicyAutomationPath + "/sources/feed"
		body := `{"url":"https://feed.invalid/list?private=feed-secret","mode":"reputation","refresh_interval":"1m","max_stale":"2m"}`
		call(http.MethodPut, route, body, 202)
		synctest.Wait()
		state := call(http.MethodGet, route, "", 200).Body.String()
		if !strings.Contains(state, `"status":"current"`) || !strings.Contains(state, `"198.51.100.1/32"`) {
			t.Fatalf("no real acquired normalized state: %s", state)
		}
		for _, tc := range []struct {
			remote, forwarded, key string
			want                   int
		}{
			{"198.51.100.1:1234", "", key, 403},
			{"[::ffff:198.51.100.1]:1234", "", key, 403},
			{"10.1.2.3:1234", "198.51.100.1", key, 403},
			{"198.51.100.2:1234", "198.51.100.1", key, 200},
			{"198.51.100.1:1234", "", "", 403},
			{"198.51.100.2:1234", "", "", 401},
			{"unknown", "", key, 403},
			{"192.0.2.1:1234", "", key, 403},
		} {
			data(tc.remote, tc.forwarded, tc.key, tc.want)
		}
		failFeed.Store(true)
		<-time.After(time.Minute)
		synctest.Wait()
		degraded := call(http.MethodGet, route, "", 200).Body.String()
		if !strings.Contains(degraded, `"status":"degraded"`) || !strings.Contains(degraded, `"fresh_until":"2000-01-01T00:02:00Z"`) {
			t.Fatalf("failed refresh hid degradation or renewed freshness: %s", degraded)
		}
		data("198.51.100.1:1234", "", key, 403)
		failFeed.Store(false)
		// The actual data-plane router never mounts automation.
		r := httptest.NewRequest(http.MethodGet, mgmt.PolicyAutomationPath, nil)
		r.RemoteAddr = "198.51.100.2:1234"
		r.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		host.HTTPHandler().ServeHTTP(w, r)
		if w.Code != 404 {
			t.Fatalf("data-plane policy surface: %d", w.Code)
		}
		if err := owner.ApplySnapshot(100, []coregeoip.IPBlockRule{{IPBlock: coregeoip.IPBlock{Prefix: netip.MustParsePrefix("203.0.113.1/32")}}}); err != nil {
			t.Fatal(err)
		}
		if len(owner.List()) != 1 {
			t.Fatal("automatic acquisition fabricated manual state")
		}
		replace := func(body string) {
			t.Helper()
			candidate := path + ".next"
			if err := os.WriteFile(candidate, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := replaceTestFile(candidate, path); err != nil {
				t.Fatal(err)
			}
		}
		replace(strings.Replace(policyStockConfig, "max_attempts: 1", "max_attempts: 2", 1))
		result := host.Reload(t.Context(), sdkreload.Trigger{Kind: sdkreload.TriggerAPI, SafeActor: "management-api"})
		if result.Category != sdkreload.ResultPublished || runtimebundle.HostProcess(host) != ps {
			t.Fatalf("reload lost process: %+v", result)
		}
		data("198.51.100.1:1234", "", key, 403)
		replace("invalid: [")
		result = host.Reload(t.Context(), sdkreload.Trigger{Kind: sdkreload.TriggerAPI, SafeActor: "management-api"})
		if result.Category == sdkreload.ResultPublished || runtimebundle.HostProcess(host) != ps {
			t.Fatalf("invalid reload published: %+v", result)
		}
		data("198.51.100.1:1234", "", key, 403)
		call(http.MethodDelete, route, "", 204)
		data("198.51.100.1:1234", "", key, 200)
		data("203.0.113.1:1234", "", key, 403)
		if err := owner.ApplySnapshot(100, nil); err != nil || len(owner.List()) != 1 {
			t.Fatal("source deletion changed manual snapshot revision")
		}
		call(http.MethodPut, route, body, 202)
		synctest.Wait()
		retained := host.PolicyAutomation()
		call(http.MethodPut, route, strings.Replace(body, "/list?private=feed-secret", "/blocked", 1), 202)
		<-started
		done := make(chan error, 1)
		go func() { done <- host.Close(context.Background()) }()
		<-canceled
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("close failed to join blocked transport: %v", err)
		default:
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		r = httptest.NewRequest(http.MethodPut, route, strings.NewReader(body))
		w = httptest.NewRecorder()
		retained(w, r, management.Grant{Actor: "management-api"})
		if w.Code != 503 {
			t.Fatalf("retained adapter resurrected terminal source: %d", w.Code)
		}
		if owner.Denied(netip.MustParseAddr("198.51.100.1")) {
			t.Fatal("late blocked replacement restored obsolete source")
		}
		text := logs.String()
		if !strings.Contains(text, "policy_automation") || !strings.Contains(text, "management-api") {
			t.Fatal("no real source actor audit")
		}
		for _, secret := range []string{"feed-secret", "private=", "https://feed.invalid", "feed-private-error-canary"} {
			if strings.Contains(text, secret) {
				t.Fatalf("stock audit leaked %s", secret)
			}
		}
		fresh, _ := policyStockHost(t, client, io.Discard)
		empty := fresh.PolicyAutomation()
		r = httptest.NewRequest(http.MethodGet, mgmt.PolicyAutomationPath, nil)
		w = httptest.NewRecorder()
		empty(w, r, management.Grant{Actor: "management-api"})
		if !strings.Contains(w.Body.String(), `"sources":[]`) || fresh.IPBlocks().Denied(netip.MustParseAddr("198.51.100.1")) {
			t.Fatal("restart retained automatic policy")
		}
	})
}

func TestPolicyAutomation_AbsentProjectionAndBundleNil(t *testing.T) {
	var host *runtimebundle.Host
	var bundle *runtimebundle.GenerationBundle
	if host.PolicyAutomation() != nil || bundle.PolicyAutomation() != nil {
		t.Fatal("nil owner projected capability")
	}
	if (&runtimebundle.Host{}).PolicyAutomation() != nil {
		t.Fatal("empty host projected capability")
	}
}
