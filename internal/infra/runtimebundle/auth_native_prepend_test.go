package runtimebundle_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/pluginreg"
	"github.com/aiproxer/aiproxer/internal/standardplugins"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/transport/httpauth"
	"gopkg.in/yaml.v3"
)

// inertNativeProvider never authenticates; the test asserts chain position only.
type inertNativeProvider struct{ tag string }

func (p inertNativeProvider) Authenticate(context.Context, http.ResponseWriter, *http.Request) (httpauth.AuthenticationResult, error) {
	return httpauth.AuthenticationResult{Type: httpauth.TypeContinue}, nil
}

// TestCandidateNativeAuthProvidersLeadChain proves a contributed native
// authenticator is mounted ahead of the configured policy provider.
func TestCandidateNativeAuthProvidersLeadChain(t *testing.T) {
	t.Parallel()
	reg := pluginreg.NewRegistry()
	if err := standardplugins.InstallStandardBackendsOn(reg, standardplugins.UpstreamAPIKeys{}); err != nil {
		t.Fatal(err)
	}
	var empty yaml.Node
	if err := yaml.Unmarshal([]byte(testOpenAIBackendYAML()), &empty); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Routing:    config.RoutingConfig{MaxAttempts: 3},
		Continuity: config.ContinuityConfig{InMemory: true},
		Plugins: config.PluginsConfig{
			Backends: []config.PluginConfig{{
				Kind: "openai-responses", ID: "openai-only", Enabled: true, Config: empty,
			}},
		},
	}
	if err := config.Validate(cfg); err != nil {
		t.Fatal(err)
	}
	native := inertNativeProvider{tag: "native"}
	_, b := mustProcessAndCandidate(t, cfg, &runtimebundle.BuildOptions{
		PluginRegistry: reg,
		Production: runtimebundle.ProductionOptions{
			NativeAuthProviders: []httpauth.Provider{native},
		},
	})
	providers := runtimebundle.CandidateHTTPAuthProviders(b)
	if len(providers) < 2 {
		t.Fatalf("providers %d, want native plus policy", len(providers))
	}
	if providers[0] != native {
		t.Fatalf("providers[0] = %T, want the native authenticator first", providers[0])
	}
}

// TestCandidateNativeAuthProviders_EmptyLeavesChain proves an empty list changes nothing.
func TestCandidateNativeAuthProviders_EmptyLeavesChain(t *testing.T) {
	t.Parallel()
	reg := pluginreg.NewRegistry()
	if err := standardplugins.InstallStandardBackendsOn(reg, standardplugins.UpstreamAPIKeys{}); err != nil {
		t.Fatal(err)
	}
	var empty yaml.Node
	if err := yaml.Unmarshal([]byte(testOpenAIBackendYAML()), &empty); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Routing:    config.RoutingConfig{MaxAttempts: 3},
		Continuity: config.ContinuityConfig{InMemory: true},
		Plugins: config.PluginsConfig{
			Backends: []config.PluginConfig{{
				Kind: "openai-responses", ID: "openai-only", Enabled: true, Config: empty,
			}},
		},
	}
	if err := config.Validate(cfg); err != nil {
		t.Fatal(err)
	}
	_, b := mustProcessAndCandidate(t, cfg, &runtimebundle.BuildOptions{PluginRegistry: reg})
	providers := runtimebundle.CandidateHTTPAuthProviders(b)
	if len(providers) != 1 {
		t.Fatalf("providers %d, want only the configured policy", len(providers))
	}
}
