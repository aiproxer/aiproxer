package editprecision

import (
	"fmt"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// decodeConfig decodes raw feature YAML through the feature-owned decoder.
func decodeConfig(t *testing.T, raw string) (Config, error) {
	t.Helper()
	var node yaml.Node
	if err := yaml.Unmarshal([]byte(raw), &node); err != nil {
		t.Fatalf("yaml.Unmarshal(%q): %v", raw, err)
	}
	return DecodeConfig(node)
}

// TestDecodeConfig_Defaults pins the documented defaults and that an absent
// subtree is a valid configuration.
func TestDecodeConfig_Defaults(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{"", "{}\n", "null\n", "# nothing configured\n"} {
		t.Run(strings.ReplaceAll(raw, "\n", " "), func(t *testing.T) {
			t.Parallel()
			cfg, err := decodeConfig(t, raw)
			if err != nil {
				t.Fatalf("DecodeConfig(%q): %v", raw, err)
			}
			if cfg.TargetTemperature != DefaultTargetTemperature {
				t.Fatalf("target_temperature=%v, want %v", cfg.TargetTemperature, DefaultTargetTemperature)
			}
			if cfg.Limits != DefaultLimits() {
				t.Fatalf("limits=%+v, want %+v", cfg.Limits, DefaultLimits())
			}
			if len(cfg.Rules) != 0 {
				t.Fatalf("rules=%+v, want none", cfg.Rules)
			}
		})
	}
}

// TestDecodeConfig_ConfiguredValues pins the R11 shape, including a per-rule
// temperature that overrides the global target and a rule that inherits it.
func TestDecodeConfig_ConfiguredValues(t *testing.T) {
	t.Parallel()
	raw := `
target_temperature: 0.3
max_recent_items: 4
max_scan_bytes_per_result: 1024
max_total_scan_bytes: 4096
model_rules:
  - backend_id: "openai-responses"
    model_pattern: "^my-verified-temperature-model$"
    temperature_support: supported
    temperature: 0.15
  - backend_id: "my-compatible-backend"
    model_pattern: "reasoning-only"
    temperature_support: unsupported
`
	cfg, err := decodeConfig(t, raw)
	if err != nil {
		t.Fatalf("DecodeConfig: %v", err)
	}
	if cfg.TargetTemperature != 0.3 {
		t.Fatalf("target_temperature=%v, want 0.3", cfg.TargetTemperature)
	}
	wantLimits := Limits{MaxRecentItems: 4, MaxScanBytesPerResult: 1024, MaxTotalScanBytes: 4096}
	if cfg.Limits != wantLimits {
		t.Fatalf("limits=%+v, want %+v", cfg.Limits, wantLimits)
	}
	if len(cfg.Rules) != 2 {
		t.Fatalf("rules=%d, want 2", len(cfg.Rules))
	}
	supported := cfg.Rules[0]
	if supported.BackendID != "openai-responses" || supported.Support != SupportSupported {
		t.Fatalf("rule[0]=%+v, want openai-responses supported", supported)
	}
	if supported.Temperature == nil || *supported.Temperature != 0.15 {
		t.Fatalf("rule[0].Temperature=%v, want 0.15", supported.Temperature)
	}
	unsupported := cfg.Rules[1]
	if unsupported.Support != SupportUnsupported {
		t.Fatalf("rule[1].Support=%q, want %q", unsupported.Support, SupportUnsupported)
	}
	if unsupported.Temperature != nil {
		t.Fatalf("rule[1].Temperature=%v, want unset", *unsupported.Temperature)
	}
}

// TestDecodeConfig_RejectsUnknownKeys proves strict decoding, including the
// outer-only enablement: `enabled` inside the subtree is an unknown key.
func TestDecodeConfig_RejectsUnknownKeys(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"enabled inside config": "enabled: true\n",
		"unknown top-level":     "temperature: 0.2\n",
		"unknown rule key": `
model_rules:
  - backend_id: "b"
    model_pattern: "^m$"
    temperature_support: supported
    backend: "other"
`,
		"unknown nested key": "limits:\n  max_recent_items: 4\n",
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := decodeConfig(t, raw)
			if err == nil {
				t.Fatalf("DecodeConfig(%q) accepted an unknown key", raw)
			}
			if !strings.Contains(err.Error(), "unknown") {
				t.Fatalf("error %q does not name an unknown key", err)
			}
		})
	}
}

// TestDecodeConfig_RejectsInvalidNumbers proves NaN, infinities, and values
// outside [0,2] are rejected for the global target and for a rule override.
func TestDecodeConfig_RejectsInvalidNumbers(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"target NaN":     "target_temperature: .nan\n",
		"target +inf":    "target_temperature: .inf\n",
		"target -inf":    "target_temperature: -.inf\n",
		"target below 0": "target_temperature: -0.1\n",
		"target above 2": "target_temperature: 2.1\n",
		"rule NaN": `
model_rules:
  - backend_id: "b"
    model_pattern: "^m$"
    temperature_support: supported
    temperature: .nan
`,
		"rule above 2": `
model_rules:
  - backend_id: "b"
    model_pattern: "^m$"
    temperature_support: supported
    temperature: 2.5
`,
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := decodeConfig(t, raw); err == nil {
				t.Fatalf("DecodeConfig(%q) accepted an invalid temperature", raw)
			}
		})
	}
}

// TestDecodeConfig_RejectsInvalidLimits proves a non-positive scan budget is a
// configuration error, not silently "no scan".
func TestDecodeConfig_RejectsInvalidLimits(t *testing.T) {
	t.Parallel()
	for _, key := range []string{"max_recent_items", "max_scan_bytes_per_result", "max_total_scan_bytes"} {
		for _, value := range []string{"0", "-1"} {
			t.Run(key+"="+value, func(t *testing.T) {
				t.Parallel()
				raw := key + ": " + value + "\n"
				_, err := decodeConfig(t, raw)
				if err == nil {
					t.Fatalf("DecodeConfig(%q) accepted a non-positive limit", raw)
				}
				if !strings.Contains(err.Error(), key) {
					t.Fatalf("error %q does not name %q", err, key)
				}
			})
		}
	}
}

// TestDecodeConfig_RejectsInvalidRules proves every rule field is validated:
// an empty or padded backend ID, an empty or invalid or oversized pattern, and
// an unknown support value.
func TestDecodeConfig_RejectsInvalidRules(t *testing.T) {
	t.Parallel()
	rule := func(backend, pattern, support string) string {
		return "model_rules:\n  - backend_id: " + backend + "\n    model_pattern: " + pattern + "\n    temperature_support: " + support + "\n"
	}
	cases := map[string]string{
		"empty backend":       rule(`""`, `"^m$"`, "supported"),
		"padded backend":      rule(`" b "`, `"^m$"`, "supported"),
		"oversized backend":   rule(`"`+strings.Repeat("b", MaxBackendIDBytes+1)+`"`, `"^m$"`, "supported"),
		"empty pattern":       rule(`"b"`, `""`, "supported"),
		"invalid regex":       rule(`"b"`, `"("`, "supported"),
		"oversized pattern":   rule(`"b"`, `"^`+strings.Repeat("m", MaxModelPatternBytes)+`$"`, "supported"),
		"empty support":       rule(`"b"`, `"^m$"`, `""`),
		"unknown support":     rule(`"b"`, `"^m$"`, "unknown"),
		"capitalized support": rule(`"b"`, `"^m$"`, "Supported"),
		"absent support":      "model_rules:\n  - backend_id: \"b\"\n    model_pattern: \"^m$\"\n",
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := decodeConfig(t, raw); err == nil {
				t.Fatalf("DecodeConfig(%q) accepted an invalid rule", raw)
			}
		})
	}
}

// TestDecodeConfig_RejectsAmbiguousRules proves two rules that name the same
// backend and the same pattern text are a configuration error, whatever their
// support value: one of them could never be reached.
func TestDecodeConfig_RejectsAmbiguousRules(t *testing.T) {
	t.Parallel()
	raw := `
model_rules:
  - backend_id: "b"
    model_pattern: "^m$"
    temperature_support: supported
    temperature: 0.1
  - backend_id: "b"
    model_pattern: "^m$"
    temperature_support: unsupported
`
	_, err := decodeConfig(t, raw)
	if err == nil {
		t.Fatal("DecodeConfig accepted two rules with the same backend and pattern")
	}
	if !strings.Contains(err.Error(), "model_rules[1]") {
		t.Fatalf("error %q does not name the second rule", err)
	}
}

// TestDecodeConfig_RejectsSupportedBlockedRule proves the A2/S5-1/S6-2
// config-build error: an operator cannot assert temperature support for any
// backend in a blocked route namespace, because the route would drop or refuse
// the value while the feature recorded `applied`. An unsupported rule stays
// legal.
func TestDecodeConfig_RejectsSupportedBlockedRule(t *testing.T) {
	t.Parallel()
	for _, backend := range blockedRoutes {
		t.Run("supported "+backend, func(t *testing.T) {
			t.Parallel()
			raw := "model_rules:\n  - backend_id: \"" + backend + "\"\n    model_pattern: \"^m$\"\n    temperature_support: supported\n"
			if _, err := decodeConfig(t, raw); err == nil {
				t.Fatalf("DecodeConfig accepted a supported rule for %q", backend)
			}
		})
		t.Run("unsupported "+backend, func(t *testing.T) {
			t.Parallel()
			raw := "model_rules:\n  - backend_id: \"" + backend + "\"\n    model_pattern: \"^m$\"\n    temperature_support: unsupported\n"
			if _, err := decodeConfig(t, raw); err != nil {
				t.Fatalf("DecodeConfig rejected an unsupported rule for %q: %v", backend, err)
			}
		})
	}
}

// TestDecodeConfig_BlockedPrefixesDoNotOverBlock proves the prefix rule refuses
// only the two blocked namespaces: unrelated backends and backends that merely
// contain the same words stay configurable as supported.
func TestDecodeConfig_BlockedPrefixesDoNotOverBlock(t *testing.T) {
	t.Parallel()
	for _, backend := range []string{"openai-responses", "codex", "chatgpt-plan"} {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()
			raw := "model_rules:\n  - backend_id: \"" + backend + "\"\n    model_pattern: \"^m$\"\n    temperature_support: supported\n"
			cfg, err := decodeConfig(t, raw)
			if err != nil {
				t.Fatalf("DecodeConfig rejected a supported rule for %q: %v", backend, err)
			}
			if len(cfg.Rules) != 1 || cfg.Rules[0].BackendID != backend {
				t.Fatalf("rules=%+v, want one rule for %q", cfg.Rules, backend)
			}
		})
	}
}

// TestDecodeConfig_RuleCap proves the documented cap on the number of rules.
func TestDecodeConfig_RuleCap(t *testing.T) {
	t.Parallel()
	build := func(n int) string {
		var b strings.Builder
		b.WriteString("model_rules:\n")
		for i := range n {
			fmt.Fprintf(&b, "  - backend_id: \"b\"\n    model_pattern: \"^m%d$\"\n    temperature_support: supported\n", i)
		}
		return b.String()
	}
	if _, err := decodeConfig(t, build(MaxModelRules)); err != nil {
		t.Fatalf("DecodeConfig rejected %d rules: %v", MaxModelRules, err)
	}
	_, err := decodeConfig(t, build(MaxModelRules+1))
	if err == nil {
		t.Fatalf("DecodeConfig accepted %d rules", MaxModelRules+1)
	}
	if !strings.Contains(err.Error(), "at most") {
		t.Fatalf("error %q does not state the cap", err)
	}
}

// TestDecodeConfig_RejectsNonMapping proves a scalar subtree is refused.
func TestDecodeConfig_RejectsNonMapping(t *testing.T) {
	t.Parallel()
	if _, err := decodeConfig(t, "just-a-string\n"); err == nil {
		t.Fatal("DecodeConfig accepted a scalar config")
	}
}

// TestConfigResolve_ZeroValueCarriesDefaults proves a Go-constructed zero
// configuration is usable: scan limits take their documented defaults and no
// rule means nothing is supported.
func TestConfigResolve_ZeroValueCarriesDefaults(t *testing.T) {
	t.Parallel()
	resolved, err := Config{}.resolve()
	if err != nil {
		t.Fatalf("Config{}.resolve(): %v", err)
	}
	if resolved.Limits != DefaultLimits() {
		t.Fatalf("limits=%+v, want %+v", resolved.Limits, DefaultLimits())
	}
	if len(resolved.Rules) != 0 {
		t.Fatalf("rules=%+v, want none", resolved.Rules)
	}
}

// TestConfig_ZeroValueDoesNotImplyTheDefaultTarget pins the corrected
// zero-value contract: [DefaultConfig] and [DecodeConfig] carry the documented
// [DefaultTargetTemperature]; a hand-built zero Config is valid but prescribes
// 0.0 and takes only the unset scan budgets from their defaults.
func TestConfig_ZeroValueDoesNotImplyTheDefaultTarget(t *testing.T) {
	t.Parallel()
	resolved, err := Config{}.resolve()
	if err != nil {
		t.Fatalf("Config{}.resolve(): %v", err)
	}
	if resolved.TargetTemperature != 0 {
		t.Fatalf("zero Config target_temperature=%v, want 0 (not the default %v)",
			resolved.TargetTemperature, DefaultTargetTemperature)
	}
	if got := DefaultConfig().TargetTemperature; got != DefaultTargetTemperature {
		t.Fatalf("DefaultConfig target_temperature=%v, want %v", got, DefaultTargetTemperature)
	}
	decoded, err := decodeConfig(t, "{}\n")
	if err != nil {
		t.Fatalf("DecodeConfig({}): %v", err)
	}
	if decoded.TargetTemperature != DefaultTargetTemperature {
		t.Fatalf("decoded target_temperature=%v, want %v", decoded.TargetTemperature, DefaultTargetTemperature)
	}
}

// TestConfigResolve_RevalidatesGoBuiltConfig proves the bundle path is not
// reachable with an unvalidated rule: a decoder is not the only entry point.
func TestConfigResolve_RevalidatesGoBuiltConfig(t *testing.T) {
	t.Parallel()
	bad := Config{Rules: []ModelRule{{BackendID: "b", ModelPattern: "(", Support: SupportSupported}}}
	if _, err := bad.resolve(); err == nil {
		t.Fatal("resolve accepted an invalid regex from a Go-built config")
	}
}
