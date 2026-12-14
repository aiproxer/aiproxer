package config_test

import (
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"gopkg.in/yaml.v3"
)

func TestServerPrefixReuse_ValidatesOptInLimits(t *testing.T) {
	for _, tc := range []struct {
		policy  string
		invalid bool
	}{
		{`{}`, false},
		{`{memory_budget_bytes: 4096, max_entries: 4, idle_ttl: 1s}`, false},
		{`{memory_budget_bytes: 0, max_entries: 4}`, false},
		{`{memory_budget_bytes: 4096, max_entries: 0}`, false},
		{`{memory_budget_bytes: -1}`, true},
		{`{memory_budget_bytes: 4096, max_entries: 4, idle_ttl: 1s, retained_budget_bytes: 1048576}`, false},
		{`{memory_budget_bytes: 4096, max_entries: 4, idle_ttl: 1s, retained_budget_bytes: 0}`, false},
		{`{retained_budget_bytes: -1}`, true},
		{`{retained_budget_bytes: 9223372036854775808}`, true},
		{`{max_entries: -1}`, true},
		{`{memory_budget_bytes: 4096, max_entries: 4}`, true},
		{`{memory_budget_bytes: 4096, max_entries: 4, idle_ttl: 999ms}`, true},
		{`{idle_ttl: garbage}`, true},
		{`{idle_ttl: -1s}`, true},
		{`{idle_ttl: 999999999999999h}`, true},
		{`{memory_budget_bytes: 9223372036854775808}`, true},
	} {
		t.Run(tc.policy, func(t *testing.T) {
			cfg := &config.Config{Plugins: validServerLimitsPlugins()}
			err := yaml.Unmarshal([]byte("server:\n  prefix_reuse: "+tc.policy+"\n"), cfg)
			if err == nil {
				err = config.Validate(cfg)
			}
			if (err != nil) != tc.invalid {
				t.Fatalf("invalid=%v error=%v", tc.invalid, err)
			}
			if err != nil && !strings.Contains(err.Error(), "prefix_reuse") && !strings.Contains(err.Error(), "int64") {
				t.Fatalf("unrelated error: %v", err)
			}
		})
	}
}

func TestServerPrefixReuse_DefaultAndExplicitOptOut(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want config.PrefixReuseConfig
	}{
		{"absent-server", `{}`, config.PrefixReuseConfig{MemoryBudgetBytes: 536870912, RetainedBudgetBytes: 134217728, MaxEntries: 128, IdleTTL: "1m"}},
		{"absent-policy", `server: {}`, config.PrefixReuseConfig{MemoryBudgetBytes: 536870912, RetainedBudgetBytes: 134217728, MaxEntries: 128, IdleTTL: "1m"}},
		{"empty-policy", `server: {prefix_reuse: {}}`, config.PrefixReuseConfig{MemoryBudgetBytes: 536870912, RetainedBudgetBytes: 134217728, MaxEntries: 128, IdleTTL: "1m"}},
		{"null-server", "server:\n  # no settings\n", config.PrefixReuseConfig{MemoryBudgetBytes: 536870912, RetainedBudgetBytes: 134217728, MaxEntries: 128, IdleTTL: "1m"}},
		{"null-policy", "server:\n  prefix_reuse:\n    # no settings\n", config.PrefixReuseConfig{MemoryBudgetBytes: 536870912, RetainedBudgetBytes: 134217728, MaxEntries: 128, IdleTTL: "1m"}},
		{"explicit-null-policy", `server: {prefix_reuse: null}`, config.PrefixReuseConfig{MemoryBudgetBytes: 536870912, RetainedBudgetBytes: 134217728, MaxEntries: 128, IdleTTL: "1m"}},
		{"zero-bytes", `server: {prefix_reuse: {memory_budget_bytes: 0}}`, config.PrefixReuseConfig{MaxEntries: 128, IdleTTL: "1m"}},
		{"zero-entries", `server: {prefix_reuse: {max_entries: 0}}`, config.PrefixReuseConfig{MemoryBudgetBytes: 536870912, RetainedBudgetBytes: 134217728, IdleTTL: "1m"}},
		{"partial-policy", `server: {prefix_reuse: {memory_budget_bytes: 1048576}}`, config.PrefixReuseConfig{MemoryBudgetBytes: 1048576, RetainedBudgetBytes: 262144, MaxEntries: 128, IdleTTL: "1m"}},
		{"custom-policy", `server: {prefix_reuse: {memory_budget_bytes: 4096, max_entries: 4, idle_ttl: 2s}}`, config.PrefixReuseConfig{MemoryBudgetBytes: 4096, MaxEntries: 4, IdleTTL: "2s"}},
		{"retained-policy", `server: {prefix_reuse: {memory_budget_bytes: 4096, max_entries: 4, idle_ttl: 2s, retained_budget_bytes: 1048576}}`, config.PrefixReuseConfig{MemoryBudgetBytes: 4096, MaxEntries: 4, IdleTTL: "2s", RetainedBudgetBytes: 1048576}},
		{"explicit-zero-retained", `server: {prefix_reuse: {memory_budget_bytes: 4096, retained_budget_bytes: 0}}`, config.PrefixReuseConfig{MemoryBudgetBytes: 4096, MaxEntries: 128, IdleTTL: "1m"}},
		{"explicit-zero-retained-default-memory", `server: {prefix_reuse: {retained_budget_bytes: 0}}`, config.PrefixReuseConfig{MemoryBudgetBytes: 536870912, MaxEntries: 128, IdleTTL: "1m"}},
		{"explicit-retained-above-derived", `server: {prefix_reuse: {memory_budget_bytes: 1048576, retained_budget_bytes: 1048576}}`, config.PrefixReuseConfig{MemoryBudgetBytes: 1048576, RetainedBudgetBytes: 1048576, MaxEntries: 128, IdleTTL: "1m"}},
		{"explicit-negative-retained", `server: {prefix_reuse: {retained_budget_bytes: -1}}`, config.PrefixReuseConfig{MemoryBudgetBytes: 536870912, RetainedBudgetBytes: -1, MaxEntries: 128, IdleTTL: "1m"}},
		{"null-retained", `server: {prefix_reuse: {retained_budget_bytes: null}}`, config.PrefixReuseConfig{MemoryBudgetBytes: 536870912, RetainedBudgetBytes: 134217728, MaxEntries: 128, IdleTTL: "1m"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, _, err := config.StrictDecode([]byte(tc.raw))
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.Server.PrefixReuse; got != tc.want {
				t.Fatalf("prefix policy=%+v want=%+v", got, tc.want)
			}
		})
	}
}
