package runtimebundle_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/pluginreg"
	"github.com/aiproxer/aiproxer/internal/stdhttp"
	mgmt "github.com/aiproxer/aiproxer/internal/stdhttp/admin/configreload"
	"github.com/aiproxer/aiproxer/internal/testkit/localstubreg"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	reload "github.com/aiproxer/aiproxer/pkg/aipsdk/configreload"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/execview"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

func TestPolicyWindows_StockHostCombinedReloadInventoryAndRestart(t *testing.T) {
	// Actual Host construction: this selector is exclusively parent-run.
	synctest.Test(t, func(t *testing.T) {
		transport := policyFeedTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("198.51.100.1\n"))}, nil
		})
		cfg := strings.Replace(policyStockConfig, "routing:\n", `    - key_id: sibling
      principal_id: p1
      key: sk-policy-data-key-canary-54321
routing:
`, 1)
		path := filepath.Join(t.TempDir(), "task9.yaml")
		if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		host, err := runtimebundle.BuildPolicyAutomationHostForTest(t.Context(), runtimebundle.BuildHostInput{ConfigPath: path, LogWriter: io.Discard, HandlerComposer: stdhttp.ComposeStandardHTTP, RegistrySetup: func(reg *pluginreg.Registry) error { return localstubreg.RegisterInProcess(reg) }}, &http.Client{Transport: &transport})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := host.Close(t.Context()); err != nil {
				t.Error(err)
			}
		}()
		admin, err := mgmt.New(mgmt.Options{AuthMode: mgmt.AuthModeBearer, BearerToken: "management-policy-global"}, host)
		if err != nil {
			t.Fatal(err)
		}
		call := func(method, path, body string, want int) string {
			return policyManagementCall(t, admin.Handler(), method, path, body, want).Body.String()
		}
		route := mgmt.PolicyAutomationPath + "/windows/combined"
		idle := runtimebundle.HostProcess(host).ALegLifecycle.StartObservedALeg("idle", true, leglifecycle.LiveFacts{Tenant: "tenant", TenantKnown: true, Department: "dept", DepartmentKnown: true})
		if idle == nil {
			t.Fatal("idle session fixture did not register")
		}
		idle.End()
		base := time.Now().UTC()
		raw, err := json.Marshal(map[string]any{"start": base, "end": base.Add(time.Hour), "identities": []map[string]string{{"kind": "credential", "id": "k1"}}, "sessions": []map[string]string{{"id": "idle", "tenant": "tenant", "department": "dept"}, {"id": "absent", "tenant": "tenant", "department": "dept"}}, "backends": []string{"local", "missing"}})
		if err != nil {
			t.Fatal(err)
		}
		// Hold a real accepted executor stream before installing maintenance.
		ctx := execview.WithPrincipal(t.Context(), execview.PrincipalView{ID: "p1"})
		held, err := host.ExecutorView().Execute(ctx, &aipapi.Call{Route: aipapi.RouteIntent{Selector: "local:stub-default"}, Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}}}}})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = held.Close() }()
		text := call(http.MethodPut, route, string(raw), 200)
		for _, part := range []string{`"applied":true`, `"id":"local","status":"active"`, `"id":"missing","status":"missing"`} {
			if !strings.Contains(text, part) {
				t.Fatal("wrong accepted inventory", text)
			}
		}
		view := scope.PrincipalScopeView{CredentialID: scope.Known("k1")}
		if !host.IdentityBlocks().Refused(view) {
			t.Fatal("protected API did not restrict real identity owner")
		}
		view.CredentialID = scope.Known("sibling")
		if host.IdentityBlocks().Refused(view) {
			t.Fatal("credential maintenance restricted sibling")
		}
		ps := runtimebundle.HostProcess(host)
		qualified := scope.PrincipalScopeView{TenantID: scope.Known("tenant"), DepartmentID: scope.Known("dept")}
		if !ps.ALegLifecycle.SessionBlockedFor("idle", qualified) || !ps.ALegLifecycle.SessionBlockedFor("absent", qualified) {
			t.Fatal("protected API did not preblock idle/absent namespace")
		}
		qualified.TenantID = scope.Known("foreign")
		if ps.ALegLifecycle.SessionBlockedFor("absent", qualified) {
			t.Fatal("session namespace widened")
		}
		denied, err := host.ExecutorView().Execute(ctx, &aipapi.Call{Route: aipapi.RouteIntent{Selector: "local:stub-default"}, Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}}}}})
		if denied != nil {
			_ = denied.Close()
		}
		if err == nil {
			t.Fatal("real backend admission ignored maintenance")
		}
		got, err := aipapi.Collect(t.Context(), held)
		if err != nil || !got.FinishReceived || got.Text.String() != "ok" {
			t.Fatal("maintenance interrupted accepted stream", got, err)
		}
		call(http.MethodPut, mgmt.PolicyAutomationPath+"/sources/feed", `{"url":"https://feed.invalid/list","mode":"reputation","refresh_interval":"1m","max_stale":"2m"}`, 202)
		synctest.Wait()
		if !host.IPBlocks().Denied(netip.MustParseAddr("198.51.100.1")) {
			t.Fatal("combined source not enforced")
		}
		replace := func(next string) {
			t.Helper()
			tmp := path + ".next"
			if err := os.WriteFile(tmp, []byte(next), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := replaceTestFile(tmp, path); err != nil {
				t.Fatal(err)
			}
		}
		replacement := strings.Replace(strings.Replace(cfg, "id: local\n", "id: replacement\n", 1), `default_route: "local:stub-default"`, `default_route: "replacement:stub-default"`, 1)
		replace(replacement)
		if result := host.Reload(t.Context(), reload.Trigger{Kind: reload.TriggerAPI, SafeActor: "management-api"}); result.Category != reload.ResultPublished {
			t.Fatal(result)
		}
		text = call(http.MethodGet, route, "", 200)
		if !strings.Contains(text, `"id":"local","status":"missing"`) || runtimebundle.HostProcess(host) != ps || !host.IPBlocks().Denied(netip.MustParseAddr("198.51.100.1")) {
			t.Fatal("reload lost policy or invented current inventory", text)
		}
		replace("invalid: [")
		if result := host.Reload(t.Context(), reload.Trigger{Kind: reload.TriggerAPI, SafeActor: "management-api"}); result.Category == reload.ResultPublished {
			t.Fatal(result)
		}
		if !strings.Contains(call(http.MethodGet, route, "", 200), `"id":"local","status":"missing"`) {
			t.Fatal("rejected reload changed accepted inventory")
		}
		replace(cfg)
		if result := host.Reload(t.Context(), reload.Trigger{Kind: reload.TriggerAPI, SafeActor: "management-api"}); result.Category != reload.ResultPublished {
			t.Fatal(result)
		}
		if !strings.Contains(call(http.MethodGet, route, "", 200), `"id":"local","status":"active"`) {
			t.Fatal("reintroduced ID not selected")
		}
		call(http.MethodDelete, route, "", 204)
		if !host.IPBlocks().Denied(netip.MustParseAddr("198.51.100.1")) {
			t.Fatal("window deletion erased independent source")
		}
		fresh, _ := policyStockHost(t, &http.Client{Transport: &transport}, io.Discard)
		if fresh.IdentityBlocks().Refused(scope.PrincipalScopeView{CredentialID: scope.Known("k1")}) || fresh.IPBlocks().Denied(netip.MustParseAddr("198.51.100.1")) {
			t.Fatal("restart retained automation")
		}
	})
}
