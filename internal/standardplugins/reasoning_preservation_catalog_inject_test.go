package standardplugins_test

import (
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/plugins/features/reasoningpreservation"
	"github.com/aiproxer/aiproxer/internal/standardplugins"
	"gopkg.in/yaml.v3"
)

func assertCatalogOnlyDefaults(t *testing.T, row config.PluginConfig) {
	t.Helper()
	if !row.Enabled {
		t.Fatalf("injected row must be enabled: %+v", row)
	}
	got, err := reasoningpreservation.DecodeConfig(row.Config)
	if err != nil {
		t.Fatalf("DecodeConfig injected catalog-only defaults: %v", err)
	}
	if got.Action != reasoningpreservation.ActionRestore {
		t.Fatalf("action=%q want %q", got.Action, reasoningpreservation.ActionRestore)
	}
	if !got.UseBuiltinCatalog {
		t.Fatal("use_builtin_catalog must be true")
	}
	if len(got.Rules) != 0 {
		t.Fatalf("catalog-only config must carry no rules, got %+v", got.Rules)
	}
	if got.OnAmbiguous != reasoningpreservation.PolicyLogSkip {
		t.Fatalf("on_ambiguous=%q want log_skip", got.OnAmbiguous)
	}
	if got.OnUnrepresentable != reasoningpreservation.PolicyLogSkip {
		t.Fatalf("on_unrepresentable=%q want log_skip", got.OnUnrepresentable)
	}
	if got.OnStateError != reasoningpreservation.PolicyLogSkip {
		t.Fatalf("on_state_error=%q want log_skip", got.OnStateError)
	}
	if got.State.TTL != 24*time.Hour {
		t.Fatalf("ttl=%v want 24h", got.State.TTL)
	}
	if got.State.MaxTurnsPerSession != 256 {
		t.Fatalf("max_turns_per_session=%d want 256", got.State.MaxTurnsPerSession)
	}
	if got.State.MaxReasoningBytesPerTurn != 1048576 {
		t.Fatalf("max_reasoning_bytes_per_turn=%d want 1048576", got.State.MaxReasoningBytesPerTurn)
	}
	if got.State.MaxSessionBytes != 33554432 {
		t.Fatalf("max_session_bytes=%d want 33554432", got.State.MaxSessionBytes)
	}
	if got.Compression.Enabled {
		t.Fatal("catalog-only defaults must not enable compression")
	}
	// Compression must be absent exactly as NewCompanionConfig renders it:
	// no compression key in the injected mapping at all.
	root := row.Config
	if root.Kind == yaml.DocumentNode {
		root = *root.Content[0]
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == "compression" {
			t.Fatal("catalog-only config must not render a compression key")
		}
	}
}

func TestEnsureReasoningOutputPreservationInConfig_CatalogOnlyWhenNoCodexBackends(t *testing.T) {
	t.Parallel()
	for name, backends := range map[string][]config.PluginConfig{
		"no backends": nil,
		"non-codex backends only": {
			{Kind: "openrouter", ID: "or-1", Enabled: true},
			{Kind: "anthropic", ID: "anth-1", Enabled: true},
		},
		"disabled codex backend only": {
			{Kind: "openai-codex", ID: "codex-off", Enabled: false},
		},
		"codex backend without native context": {
			{Kind: "openai-codex", ID: "codex-nonative", Enabled: true, Config: mustYAMLNode(t, "native_context:\n  enabled: false\n")},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := &config.Config{Plugins: config.PluginsConfig{Backends: backends}}
			if err := standardplugins.EnsureReasoningOutputPreservationInConfig(cfg, standardplugins.ReasoningOutputPreservationInjectOpts{StandardDistribution: true}); err != nil {
				t.Fatal(err)
			}
			if len(cfg.Plugins.Features) != 1 {
				t.Fatalf("want one injected catalog-only row, got %+v", cfg.Plugins.Features)
			}
			assertCatalogOnlyDefaults(t, reasoningFeatureRow(t, cfg))
		})
	}
}

func TestEnsureReasoningOutputPreservationInConfig_CatalogOnlyIdempotent(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{Plugins: config.PluginsConfig{Backends: []config.PluginConfig{
		{Kind: "openrouter", ID: "or-1", Enabled: true},
	}}}
	opts := standardplugins.ReasoningOutputPreservationInjectOpts{StandardDistribution: true}
	if err := standardplugins.EnsureReasoningOutputPreservationInConfig(cfg, opts); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Plugins.Features) != 1 {
		t.Fatalf("want one injected catalog-only row, got %+v", cfg.Plugins.Features)
	}
	before, err := yaml.Marshal(&cfg.Plugins.Features[0].Config)
	if err != nil {
		t.Fatal(err)
	}
	if err := standardplugins.EnsureReasoningOutputPreservationInConfig(cfg, opts); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Plugins.Features) != 1 {
		t.Fatalf("second run must not duplicate the catalog-only row: %+v", cfg.Plugins.Features)
	}
	after, err := yaml.Marshal(&cfg.Plugins.Features[0].Config)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatalf("second run mutated the injected config:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	assertCatalogOnlyDefaults(t, reasoningFeatureRow(t, cfg))
}

func TestEnsureReasoningOutputPreservationInConfig_ExplicitDisabledNoCodexNoInjection(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{Plugins: config.PluginsConfig{
		Backends: []config.PluginConfig{{Kind: "openrouter", ID: "or-1", Enabled: true}},
		Features: []config.PluginConfig{{ID: standardplugins.ReasoningOutputPreservationFeatureID, Enabled: false}},
	}}
	if err := standardplugins.EnsureReasoningOutputPreservationInConfig(cfg, standardplugins.ReasoningOutputPreservationInjectOpts{StandardDistribution: true}); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Plugins.Features) != 1 || cfg.Plugins.Features[0].Enabled {
		t.Fatalf("explicit opt-out must remain untouched without codex backends: %+v", cfg.Plugins.Features)
	}
}

func TestEnsureReasoningOutputPreservationInConfig_EnabledCustomPreservedWithoutCodex(t *testing.T) {
	t.Parallel()
	custom, err := yamlMappingFromString(`
action: observe
use_builtin_catalog: false
on_ambiguous: log_skip
on_unrepresentable: log_skip
on_state_error: log_skip
state:
  ttl: 1h
  max_turns_per_session: 4
  max_reasoning_bytes_per_turn: 1024
  max_session_bytes: 4096
`)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Plugins: config.PluginsConfig{
		Backends: []config.PluginConfig{{Kind: "openrouter", ID: "or-1", Enabled: true}},
		Features: []config.PluginConfig{{ID: standardplugins.ReasoningOutputPreservationFeatureID, Enabled: true, Config: custom}},
	}}
	before, err := yaml.Marshal(&cfg.Plugins.Features[0].Config)
	if err != nil {
		t.Fatal(err)
	}
	if err := standardplugins.EnsureReasoningOutputPreservationInConfig(cfg, standardplugins.ReasoningOutputPreservationInjectOpts{StandardDistribution: true}); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Plugins.Features) != 1 {
		t.Fatalf("must not inject a second row: %+v", cfg.Plugins.Features)
	}
	after, err := yaml.Marshal(&cfg.Plugins.Features[0].Config)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatalf("enabled custom config must be preserved without codex backends:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

func TestEnsureReasoningOutputPreservationInConfig_NonStandardNoCodexNoInjection(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{}
	if err := standardplugins.EnsureReasoningOutputPreservationInConfig(cfg, standardplugins.ReasoningOutputPreservationInjectOpts{StandardDistribution: false}); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Plugins.Features) != 0 {
		t.Fatalf("non-standard distribution must not inject: %+v", cfg.Plugins.Features)
	}
}
