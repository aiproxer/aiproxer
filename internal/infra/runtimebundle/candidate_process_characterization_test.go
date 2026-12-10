package runtimebundle

import (
	"context"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/pluginreg"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/transport/httpauth"
)

func TestCandidateProcessCharacterization_ProcessFieldsAndAliases(t *testing.T) {
	process := &BuildOptions{
		PluginRegistry:          pluginreg.NewRegistry(),
		Startup:                 StartupOptions{StartupContext: context.Background()},
		Infra:                   InfraOptions{HTTPClient: &http.Client{}, OutboundTracing: true},
		Auth:                    AuthOptions{AuthErrorRenderersByFrontend: make(map[string]httpauth.AuthErrorRenderer)},
		Policy:                  PolicyOptions{PolicyDiagnosticsEnabled: true},
		Testing:                 TestingOptions{Clock: func() time.Time { return time.Unix(123, 0) }},
		Production:              ProductionOptions{RequestRegistrations: []authority.RequestRegistration{{Descriptor: authority.ProviderDescriptor{ID: "process"}}}},
		ReplaceCandidateSurface: true,
	}
	for _, overlay := range []*BuildOptions{nil, {}, {PluginRegistry: pluginreg.NewRegistry(), Startup: StartupOptions{StartupContext: context.TODO()}, ReplaceCandidateSurface: true}} {
		got := mergeCandidateBuildOptions(process, overlay)
		for _, field := range []string{"PluginRegistry", "Startup", "Infra", "Auth", "Policy", "Diagnostics", "Production"} {
			a, b := reflect.ValueOf(got).Elem().FieldByName(field).Interface(), reflect.ValueOf(process).Elem().FieldByName(field).Interface()
			if !reflect.DeepEqual(a, b) {
				t.Fatalf("field %s changed", field)
			}
		}
		if got == process || got.ReplaceCandidateSurface || got.Testing.Clock() != process.Testing.Clock() {
			t.Fatal("copy/reset/clock changed")
		}
		got.Production.RequestRegistrations[0].Descriptor.ID = "shared"
		if process.Production.RequestRegistrations[0].Descriptor.ID != "shared" {
			t.Fatal("process-only slices must remain aliased")
		}
	}
}
