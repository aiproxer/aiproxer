package runtimebundle_test

// BF403P — the typed prepared-send economic profile crosses the production
// build seam exactly once and stays process-owned.
//
// The rows drive the real ProcessServices + candidate compile an operator
// process uses; nothing constructs an executor by hand and nothing writes a
// YAML attachment. They prove the three facts the card requires:
//
//   1. the attachment is scoped to the one backend instance it names, so a
//      second row of the same family (or any other row) stays legacy;
//   2. the attachment reaches the built backend's neutral declaration;
//   3. a reload cannot broaden it, because ProductionOptions is captured once
//      at process build and no candidate overlay may replace it.

import (
	"context"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/pluginreg"
	"github.com/aiproxer/aiproxer/internal/standardplugins"
	"github.com/aiproxer/aiproxer/internal/testkit"
	sdkbilling "github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
	"gopkg.in/yaml.v3"
)

const (
	bf403pInstance   = "openai-legacy"
	bf403pSecondary  = "openai-legacy-secondary"
	bf403pModel      = "gpt-4o-mini"
	bf403pProfileID  = "openai.chat.text.fs1"
	bf403pMaterialID = "2f8c1d0e9b7a64530fedcba98765432100ffeeddccbbaa998877665544332211"
)

// bf403pProfile is the one complete attachment.
func bf403pProfile() *sdkbilling.PreparedSendProfile {
	return &sdkbilling.PreparedSendProfile{
		BackendInstance:           bf403pInstance,
		Model:                     bf403pModel,
		MaterialID:                bf403pMaterialID,
		EconomicProfileID:         bf403pProfileID,
		InputCeilingSource:        "provider_context_ceiling",
		InputCeilingTokens:        4096,
		CatalogOutputTokens:       8000,
		AllowClientOutputFallback: true,
		OutputIncludesReasoning:   true,
		OutputCapEnforced:         true,
	}
}

// bf403pBuildOptions is the minimal production surface this seam needs: a
// registry holding the real essential backend table, and the attachment.
func bf403pBuildOptions(t *testing.T, profile *sdkbilling.PreparedSendProfile) *runtimebundle.BuildOptions {
	t.Helper()
	reg := pluginreg.NewRegistry()
	if err := standardplugins.InstallEssentialBackendsOn(reg, standardplugins.UpstreamAPIKeys{
		OpenAI: []string{testkit.SyntheticOpenAIAPIKey},
	}); err != nil {
		t.Fatalf("install essential backends: %v", err)
	}
	return &runtimebundle.BuildOptions{
		PluginRegistry: reg,
		Production:     runtimebundle.ProductionOptions{BillingPreparedSendProfile: profile},
	}
}

// bf403pBackendRow is one enabled openai-legacy row with a static inventory.
func bf403pBackendRow(t *testing.T, instance string) config.PluginConfig {
	t.Helper()
	raw := "base_url: https://example.invalid/v1\n" +
		"models:\n  source: inline\n  items:\n" +
		"    - canonical_id: openai/" + bf403pModel + "\n      native_id: " + bf403pModel + "\n      display_name: GPT-4o mini\n"
	var node yaml.Node
	if err := yaml.Unmarshal([]byte(raw), &node); err != nil {
		t.Fatalf("backend yaml: %v", err)
	}
	return config.PluginConfig{Kind: bf403pInstance, ID: instance, Enabled: true, Config: node}
}

// bf403pConfig builds one served configuration with the supplied rows.
func bf403pConfig(t *testing.T, rows ...config.PluginConfig) *config.Config {
	t.Helper()
	cfg := &config.Config{
		Server:      config.ServerConfig{Address: "127.0.0.1:0"},
		Routing:     config.RoutingConfig{DefaultRoute: bf403pInstance + ":" + bf403pModel, MaxAttempts: 1},
		Continuity:  config.ContinuityConfig{InMemory: true, Store: "memory"},
		Diagnostics: config.DiagnosticsConfig{SharedSecret: strings.Repeat("s", 12)},
		Plugins:     config.PluginsConfig{Backends: rows},
	}
	if err := config.Validate(cfg); err != nil {
		t.Fatalf("config: %v", err)
	}
	return cfg
}

// bf403pDeclarations reads the neutral prepared-send declaration of every built
// backend in the compiled generation.
func bf403pDeclarations(t *testing.T, cfg *config.Config, opts *runtimebundle.BuildOptions) map[string]uint32 {
	t.Helper()
	_, cand := mustProcessAndCandidate(t, cfg, opts)
	ex := cand.Executor()
	if ex == nil {
		t.Fatal("the candidate compiled no executor")
	}
	out := make(map[string]uint32, len(ex.Backends))
	for id, be := range ex.Backends {
		out[id] = be.PreparedSendAccountingVersion
	}
	return out
}

func TestFinancialSafetyBF403PProductionSeam(t *testing.T) {
	t.Run("attachment_publishes_only_the_named_instance", func(t *testing.T) {
		// Two enabled rows of the same family name different instances. Only the
		// one the attachment names may publish the contract; the other row must
		// stay legacy, so an attachment cannot widen a capability.
		cfg := bf403pConfig(t, bf403pBackendRow(t, bf403pInstance), bf403pBackendRow(t, bf403pSecondary))
		got := bf403pDeclarations(t, cfg, bf403pBuildOptions(t, bf403pProfile()))
		if got[bf403pInstance] != execbackend.PreparedSendAccountingVersionV1 {
			t.Fatalf("%s declaration = %d, want the attached profile published", bf403pInstance, got[bf403pInstance])
		}
		if got[bf403pSecondary] != 0 {
			t.Fatalf("%s declaration = %d, want 0: an attachment names one instance", bf403pSecondary, got[bf403pSecondary])
		}
	})

	t.Run("absent_attachment_leaves_every_row_legacy", func(t *testing.T) {
		cfg := bf403pConfig(t, bf403pBackendRow(t, bf403pInstance))
		got := bf403pDeclarations(t, cfg, bf403pBuildOptions(t, nil))
		if got[bf403pInstance] != 0 {
			t.Fatalf("%s declaration = %d, want the legacy 0 without an attachment", bf403pInstance, got[bf403pInstance])
		}
	})

	t.Run("uncovered_instance_attachment_is_inert", func(t *testing.T) {
		// The attachment names an instance the configuration does not enable.
		cfg := bf403pConfig(t, bf403pBackendRow(t, bf403pInstance))
		profile := bf403pProfile()
		profile.BackendInstance = "unconfigured-native"
		got := bf403pDeclarations(t, cfg, bf403pBuildOptions(t, profile))
		if got[bf403pInstance] != 0 {
			t.Fatalf("%s declaration = %d, want 0 for an attachment naming another instance", bf403pInstance, got[bf403pInstance])
		}
	})

	t.Run("reload_cannot_broaden_the_attachment", func(t *testing.T) {
		// Source-bound reload witness. The same process-owned options compile the
		// first generation and then the reload candidate that adds a second row
		// of the same family. Because ProductionOptions is captured once at
		// process build and the candidate overlay cannot replace it, the new row
		// stays legacy and the attached row keeps its declaration.
		opts := bf403pBuildOptions(t, bf403pProfile())
		first := bf403pDeclarations(t, bf403pConfig(t, bf403pBackendRow(t, bf403pInstance)), opts)
		if first[bf403pInstance] != execbackend.PreparedSendAccountingVersionV1 {
			t.Fatalf("first generation %s declaration = %d, want the attached profile", bf403pInstance, first[bf403pInstance])
		}

		reloaded := bf403pDeclarations(t, bf403pConfig(t,
			bf403pBackendRow(t, bf403pInstance), bf403pBackendRow(t, bf403pSecondary)), opts)
		if reloaded[bf403pInstance] != execbackend.PreparedSendAccountingVersionV1 {
			t.Fatalf("reloaded %s declaration = %d, want the attachment retained", bf403pInstance, reloaded[bf403pInstance])
		}
		if reloaded[bf403pSecondary] != 0 {
			t.Fatalf("reloaded %s declaration = %d, want 0: a reload must not broaden the attachment", bf403pSecondary, reloaded[bf403pSecondary])
		}
	})

	t.Run("candidate_overlay_cannot_inject_an_attachment", func(t *testing.T) {
		// The attachment is process-owned. Build the process without one, then
		// compile a candidate that *does* carry its own BuildOptions.Production
		// attachment. mergeCandidateBuildOptions keeps the process production, so
		// the candidate must not publish the contract.
		cfg := bf403pConfig(t, bf403pBackendRow(t, bf403pInstance))
		opts := bf403pBuildOptions(t, nil)
		ps, err := runtimebundle.NewProcessServices(t.Context(), runtimebundle.ProcessServicesInput{
			Cfg: cfg, Log: testkit.DiscardLogger(), Opts: opts,
			Tracing: runtimebundle.ProcessTracing{Shutdown: func(context.Context) error { return nil }},
		})
		if err != nil {
			t.Fatalf("process services: %v", err)
		}
		t.Cleanup(func() { _ = ps.Close() })
		cand, err := runtimebundle.CompileCandidate(t.Context(), runtimebundle.GenerationCompileInput{
			Process:       ps,
			Candidate:     cfg,
			CandidateOpts: &runtimebundle.BuildOptions{Production: runtimebundle.ProductionOptions{BillingPreparedSendProfile: bf403pProfile()}},
		})
		if err != nil {
			t.Fatalf("candidate compile: %v", err)
		}
		t.Cleanup(func() { _ = cand.Close() })
		ex := cand.Executor()
		if ex == nil {
			t.Fatal("the candidate compiled no executor")
		}
		if got := ex.Backends[bf403pInstance].PreparedSendAccountingVersion; got != 0 {
			t.Fatalf("%s declaration = %d, want 0: a candidate overlay must not install an attachment", bf403pInstance, got)
		}
	})
}
