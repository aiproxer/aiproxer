package runtimebundle

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	coregeoip "github.com/aiproxer/aiproxer/internal/core/geoip"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	configreload "github.com/aiproxer/aiproxer/internal/stdhttp/admin/configreload"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
)

type auditOperatorAuthorizer struct{}

func (auditOperatorAuthorizer) Authorize(*http.Request, management.Operation) (management.Grant, error) {
	return management.Grant{Actor: "global-operator"}, nil
}

func TestManagementMutationAudit_AuthenticatedActor(t *testing.T) {
	for _, tc := range []struct {
		method, path, body, event string
		status                    int
	}{
		{http.MethodPut, "/backends/a/disable", `{}`, "admin_backend_state", http.StatusOK},
		{http.MethodPut, "/backends/exclusions", `{"backend":"a","model":"logical","disabled":true}`, "admin_backend_exclusion", http.StatusOK},
		{http.MethodPut, "/blocks/ips/192.0.2.1", `{}`, "admin IP block mutation", http.StatusOK},
		{http.MethodDelete, "/blocks/sessions/blocked", "", "action=session-delete outcome=removed", http.StatusNoContent},
	} {
		t.Run(tc.path, func(t *testing.T) {
			f := newScopedBackendFixture(t)
			f.publish(t, scopedBackend("a", "factory"))
			previous := slog.Default()
			slog.SetDefault(f.host.logger)
			t.Cleanup(func() { slog.SetDefault(previous) })
			f.host.process.IPBlocks = coregeoip.NewIPBlocks(time.Now)
			f.host.process.ALegLifecycle = leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
			if err := f.host.process.ALegLifecycle.ApplySessionSnapshot(1, []leglifecycle.SessionBlock{{ALegID: "blocked"}}); err != nil {
				t.Fatal(err)
			}
			handler, err := configreload.NewHandler(configreload.Options{
				Address: "127.0.0.1:0", AuthMode: configreload.AuthModeBearer,
				BearerToken: "global-audit-bearer-0123456789", Authorizer: auditOperatorAuthorizer{},
			}, f.host)
			if err != nil {
				t.Fatal(err)
			}
			f.audit.Reset()
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("mutation: %d %s", rec.Code, rec.Body)
			}
			log := f.audit.String()
			if !strings.Contains(log, tc.event) || !strings.Contains(log, "actor=global-operator") || strings.Contains(log, "management-api") {
				t.Fatalf("mutation lost authenticated audit actor: %s", log)
			}
		})
	}
}
