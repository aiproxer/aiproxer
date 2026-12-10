package featurehost

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	coreauth "github.com/aiproxer/aiproxer/internal/core/auth"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	mgmt "github.com/aiproxer/aiproxer/internal/stdhttp/admin/configreload"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

// The actual protected JSON projection drives the existing composition and
// admission owners. Host inventory/socket/persistence evidence is parent-owned.
func TestMaintenance_HTTPConsumerKeepsSourcesQualifiedTargetsAndDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newMaintenance(t, time.Now, maintenanceTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("198.51.100.1\n"))}, nil
		}))
		serve := mgmt.NewPolicyAutomationHandler(f.r.policyAutomation)
		call := func(method, path, body string, want int) string {
			t.Helper()
			r := httptest.NewRequest(method, "/policy/automation/"+path, strings.NewReader(body))
			w := httptest.NewRecorder()
			serve(w, r, maintenanceActor)
			if w.Code != want {
				t.Fatalf("%s %s: %d want %d %s", method, path, w.Code, want, w.Body)
			}
			return w.Body.String()
		}
		body := func(start, end time.Time) string {
			t.Helper()
			raw, err := json.Marshal(map[string]any{"start": start.UTC(), "end": end.UTC(), "identities": []map[string]string{{"kind": "credential", "id": "key", "tenant": "tenant", "department": "dept"}}, "sessions": []map[string]string{{"id": "idle", "tenant": "tenant", "department": "dept"}, {"id": "absent", "tenant": "tenant", "department": "dept"}}, "backends": []string{"present", "missing"}})
			if err != nil {
				t.Fatal(err)
			}
			return string(raw)
		}
		facts := leglifecycle.LiveFacts{Tenant: "tenant", TenantKnown: true, Department: "dept", DepartmentKnown: true}
		idle := f.sessions.StartObservedALeg("idle", true, facts)
		idle.End()
		live := f.sessions.StartObservedALeg("idle", true, facts)
		defer live.End()
		b, permit, err := live.BeginBLegLaunch(t.Context(), "accepted")
		if err != nil {
			t.Fatal(err)
		}
		defer permit.Abort()
		stream := &maintenanceStream{}
		if _, err := permit.Commit(stream); err != nil {
			t.Fatal(err)
		}
		manual := coreauth.BlockKey{Kind: coreauth.CredentialBlock, ID: "key", Qualifier: maintenanceQualifier}
		if _, err := f.identities.Put(manual, "manual", 0); err != nil {
			t.Fatal(err)
		}
		base := time.Now().UTC()
		current := body(base, base.Add(2*time.Second))
		text := call(http.MethodPut, "windows/combined", current, 200)
		if !strings.Contains(text, `"applied":true`) || !f.blocked(credentialView()) || len(f.backend.Deadlines()) != 2 {
			t.Fatal("HTTP window did not install real owners", text)
		}
		if !f.identities.Delete(manual) || !f.blocked(credentialView()) {
			t.Fatal("manual delete erased HTTP policy")
		}
		view := credentialView()
		view.CredentialID = scope.Known("sibling")
		if f.blocked(view) {
			t.Fatal("credential HTTP rule widened to sibling")
		}
		for _, view := range []scope.PrincipalScopeView{{CredentialID: scope.Known("key"), TenantID: scope.Known("foreign"), DepartmentID: scope.Known("dept")}, {CredentialID: scope.Known("key"), TenantID: scope.Known("tenant")}, {CredentialID: scope.Known("key"), TenantID: scope.Known("tenant"), DepartmentID: scope.Known("")}} {
			if f.blocked(view) {
				t.Fatal("HTTP rule fabricated qualification", view)
			}
		}
		for _, id := range []string{"idle", "absent"} {
			if got := f.sessions.StartObservedALeg(id, true, facts); got != nil {
				got.End()
				t.Fatal("HTTP preblock allowed later registration", id)
			}
		}
		if live.Err() != nil || b.Err() != nil || stream.withdrawn.Load() != 0 {
			t.Fatal("HTTP maintenance canceled accepted stream")
		}
		call(http.MethodPut, "sources/reputation", `{"url":"https://feed.invalid/list","mode":"reputation","refresh_interval":"1m","max_stale":"2m"}`, 202)
		synctest.Wait()
		if !f.ip.Denied(netip.MustParseAddr("198.51.100.1")) || !f.blocked(credentialView()) {
			t.Fatal("HTTP source publication erased window")
		}
		if err := f.identities.ApplySnapshot(10, nil); err != nil {
			t.Fatal(err)
		}
		if err := f.sessions.ApplySessionSnapshot(10, nil); err != nil {
			t.Fatal(err)
		}
		if !f.blocked(credentialView()) || !f.sessions.SessionBlockedFor("absent", credentialView()) {
			t.Fatal("manual refresh erased HTTP policy")
		}
		overlap := body(base, base.Add(4*time.Second))
		call(http.MethodPut, "windows/overlap", overlap, 200)
		call(http.MethodDelete, "windows/combined", "", 204)
		if !f.blocked(credentialView()) || len(f.backend.Deadlines()) != 2 {
			t.Fatal("delete erased independent overlap")
		}
		if _, err := f.identities.Put(manual, "manual", 0); err != nil {
			t.Fatal(err)
		}
		<-time.NewTimer(4 * time.Second).C
		synctest.Wait()
		if !f.blocked(credentialView()) || f.sessions.SessionBlockedFor("absent", credentialView()) || len(f.backend.Deadlines()) != 0 || !f.ip.Denied(netip.MustParseAddr("198.51.100.1")) {
			t.Fatal("window end changed independent owners or failed absolute expiry")
		}
		if !strings.Contains(call(http.MethodGet, "windows/overlap", "", 200), `"status":"expired"`) {
			t.Fatal("HTTP expiry hidden")
		}
		call(http.MethodPut, "windows/overlap", body(base.Add(10*time.Second), base.Add(20*time.Second)), 200)
		if f.sessions.SessionBlockedFor("absent", credentialView()) {
			t.Fatal("future replacement applied")
		}
		call(http.MethodDelete, "sources/reputation", "", 204)
		if f.ip.Denied(netip.MustParseAddr("198.51.100.1")) || !f.blocked(credentialView()) {
			t.Fatal("source removal changed manual identity")
		}
		if live.Err() != nil || b.Err() != nil || stream.withdrawn.Load() != 0 {
			t.Fatal("end/replacement canceled accepted stream")
		}
	})
}
