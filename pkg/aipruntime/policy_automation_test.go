package aipruntime

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mgmt "github.com/aiproxer/aiproxer/internal/stdhttp/admin/configreload"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

type automationAuthorizer struct{}

func (automationAuthorizer) Authorize(r *http.Request, op management.Operation) (management.Grant, error) {
	if op != management.OpGlobalControl {
		return management.Grant{}, management.ErrForbidden
	}
	switch r.Header.Get("Authorization") {
	case "Bearer authorized-global":
		return management.Grant{Actor: "runtime-operator"}, nil
	case "Bearer delegate":
		return management.Grant{Actor: "delegate", Scope: scope.Qualifier{Tenant: scope.Known("t1")}}, nil
	default:
		return management.Grant{}, management.ErrNotAuthenticated
	}
}

// Build and the serving projection are real. No Serve, listening socket,
// backend/source acquisition, database or public test-injection option is used.
func TestPolicyAutomation_PublicRuntimeProtectedComposition(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "examples", "custom-compatible-no-auth.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "runtime.yaml")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	rt, err := Build(t.Context(), Options{ConfigPath: path, LogWriter: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := rt.Close(t.Context()); err != nil {
			t.Error(err)
		}
	}()
	coord, ok := rt.serveHost.(mgmt.ReloadCoordinator)
	if !ok {
		t.Fatal("public Runtime dropped actual management Host")
	}
	controller, err := mgmt.New(mgmt.Options{AuthMode: mgmt.AuthModeBearer, BearerToken: "legacy-global-overridden", Authorizer: automationAuthorizer{}}, coord)
	if err != nil {
		t.Fatal(err)
	}
	for _, route := range []string{mgmt.PolicyAutomationPath, mgmt.PolicyAutomationPath + "/sources", mgmt.PolicyAutomationPath + "/sources/missing", mgmt.PolicyAutomationPath + "/windows", mgmt.PolicyAutomationPath + "/windows/missing"} {
		for _, tc := range []struct {
			token string
			want  int
		}{{"", 401}, {"data-plane-key", 401}, {"legacy-global-overridden", 401}, {"delegate", 403}, {"authorized-global", 200}} {
			want := tc.want
			if strings.HasSuffix(route, "/missing") && want == 200 {
				want = 404
			}
			r := httptest.NewRequest(http.MethodGet, route, nil)
			r.Header.Set("Authorization", "Bearer "+tc.token)
			w := httptest.NewRecorder()
			controller.Handler().ServeHTTP(w, r)
			if w.Code != want || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("actual Runtime management route=%s: %d want %d: %s", route, w.Code, want, w.Body)
			}
			if route == mgmt.PolicyAutomationPath && want == 200 && !strings.Contains(w.Body.String(), `"lifetime":"process_local"`) {
				t.Fatal("actual process projection missing")
			}
		}
	}
	body, err := json.Marshal(map[string]any{"start": time.Now().UTC().Add(-time.Minute), "end": time.Now().UTC().Add(time.Hour), "backends": []string{"absent-task9-target"}, "identities": []map[string]string{{"kind": "credential", "id": "task9-key"}}, "sessions": []map[string]string{{"id": "task9-absent"}}})
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPut, mgmt.PolicyAutomationPath+"/windows/combined", strings.NewReader(string(body)))
	request.Header.Set("Authorization", "Bearer authorized-global")
	response := httptest.NewRecorder()
	controller.Handler().ServeHTTP(response, request)
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"applied":true`) || !strings.Contains(response.Body.String(), `"id":"absent-task9-target","status":"missing"`) || !strings.Contains(response.Body.String(), `"actor":"runtime-operator"`) {
		t.Fatalf("public Runtime combined publication: %d %s", response.Code, response.Body)
	}
	request = httptest.NewRequest(http.MethodDelete, mgmt.PolicyAutomationPath+"/windows/combined", nil)
	request.Header.Set("Authorization", "Bearer authorized-global")
	response = httptest.NewRecorder()
	controller.Handler().ServeHTTP(response, request)
	if response.Code != 204 {
		t.Fatalf("public Runtime window delete: %d %s", response.Code, response.Body)
	}
	r := httptest.NewRequest(http.MethodGet, mgmt.PolicyAutomationPath, nil)
	w := httptest.NewRecorder()
	rt.serveHost.HTTPHandler().ServeHTTP(w, r)
	if w.Code != 404 {
		t.Fatalf("Runtime exposed policy on data plane: %d", w.Code)
	}
	if err := rt.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	r = httptest.NewRequest(http.MethodPut, mgmt.PolicyAutomationPath+"/sources/late", strings.NewReader("{}"))
	r.Header.Set("Authorization", "Bearer authorized-global")
	w = httptest.NewRecorder()
	controller.Handler().ServeHTTP(w, r)
	if w.Code != 503 {
		t.Fatalf("closed Runtime retained mutable capability: %d", w.Code)
	}
}
