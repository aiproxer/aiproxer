package config_test

import (
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
)

func TestServerSpill_DefaultsAndEffectiveValues(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{Server: config.ServerConfig{}, Plugins: validServerLimitsPlugins()}
	if err := config.Validate(cfg); err != nil {
		t.Fatal(err)
	}
	spill := cfg.Server.Spill
	if spill.ThresholdBytes != 0 || spill.BudgetBytes != 0 {
		t.Fatalf("omitted spill config was rewritten: %+v", spill)
	}
	if got := spill.EffectiveThresholdBytes(); got != 64<<10 {
		t.Fatalf("effective threshold = %d, want 65536", got)
	}
	if got := spill.EffectiveBudgetBytes(); got != 256<<20 {
		t.Fatalf("effective budget = %d, want 268435456", got)
	}
}

func TestServerSpill_CustomValuesPreserved(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Server: config.ServerConfig{Spill: config.SpillConfig{
			ThresholdBytes: 128 << 10,
			BudgetBytes:    512 << 20,
		}},
		Plugins: validServerLimitsPlugins(),
	}
	if err := config.Validate(cfg); err != nil {
		t.Fatal(err)
	}
	got := cfg.Server.Spill
	if got.ThresholdBytes != 128<<10 || got.BudgetBytes != 512<<20 {
		t.Fatalf("custom spill config mutated: %+v", got)
	}
	if got.EffectiveThresholdBytes() != 128<<10 || got.EffectiveBudgetBytes() != 512<<20 {
		t.Fatalf("effective spill values = %d/%d, want 131072/536870912", got.EffectiveThresholdBytes(), got.EffectiveBudgetBytes())
	}
}

func TestServerSpill_InvalidValuesRejected(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		spill config.SpillConfig
	}{
		{name: "negative_threshold", spill: config.SpillConfig{ThresholdBytes: -1}},
		{name: "negative_budget", spill: config.SpillConfig{BudgetBytes: -1}},
		{name: "budget_below_one_slab", spill: config.SpillConfig{BudgetBytes: 32 << 10}},
		{name: "threshold_above_budget", spill: config.SpillConfig{ThresholdBytes: 64 << 20, BudgetBytes: 32 << 20}},
		{name: "default_threshold_above_budget", spill: config.SpillConfig{BudgetBytes: 32 << 10}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := &config.Config{Server: config.ServerConfig{Spill: tc.spill}, Plugins: validServerLimitsPlugins()}
			if err := config.Validate(cfg); err == nil {
				t.Fatalf("expected validation error for %+v", tc.spill)
			}
		})
	}
}

func TestServerSpill_LoadEffectiveDecodesKeys(t *testing.T) {
	t.Parallel()
	raw := "server:\n  spill:\n    threshold_bytes: 131072\n    budget_bytes: 536870912\n"
	eff, err := config.LoadEffective(t.Context(), []byte(raw), config.LoadEffectiveOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got := eff.Config.Server.Spill
	if got.ThresholdBytes != 131072 || got.BudgetBytes != 536870912 {
		t.Fatalf("decoded spill config = %+v", got)
	}
}

func TestServerSpill_RetiredFileKeysFailClosed(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		"server:\n  spill:\n    directory: /var/lib/aiproxer/spill\n",
		"server:\n  spill:\n    encryption: false\n",
		"server:\n  spill:\n    encryption: true\n",
	} {
		eff, err := config.LoadEffective(t.Context(), []byte(raw), config.LoadEffectiveOptions{})
		if eff != nil || err == nil {
			t.Fatalf("retired spill key in %q produced candidate=%v err=%v", raw, eff, err)
		}
		if !strings.Contains(err.Error(), "decode_unknown_core_field") || !strings.Contains(err.Error(), "not found in type config.SpillConfig") {
			t.Fatalf("retired spill key did not fail closed as an unknown core field: %v", err)
		}
	}
}

func TestServerSpill_LoadEffectiveRejectsInvalidCandidate(t *testing.T) {
	t.Parallel()
	eff, err := config.LoadEffective(t.Context(), []byte("server:\n  spill:\n    threshold_bytes: -1\n"), config.LoadEffectiveOptions{})
	if eff != nil || err == nil || !strings.Contains(err.Error(), "server.spill.threshold_bytes") {
		t.Fatalf("invalid candidate produced candidate=%v err=%v", eff, err)
	}
}
