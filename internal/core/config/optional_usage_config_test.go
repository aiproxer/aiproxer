package config_test

import (
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
)

func TestOptionalUsageConfig_EffectiveStartup(t *testing.T) {
	t.Parallel()

	const enabled = "control_plane:\n  enabled: true\n  store: sqlite\n  sqlite_path: unused.sqlite\n"
	const disabled = "control_plane:\n  enabled: false\n"
	const requiredUsage = "  recording_policy: ' ReQuIrEd_PrE_WoRk '\n  required_categories: [audit, ' UsAgE ']\n"
	const optIn = "  async_optional_usage: true\n"
	const optOut = "  async_optional_usage: false\n"

	for _, tc := range []struct {
		name         string
		raw          string
		wantAsync    bool
		wantConflict bool
	}{
		{name: "omitted", raw: enabled + requiredUsage},
		{name: "explicit_false", raw: enabled + requiredUsage + optOut},
		{name: "best_effort_default_with_usage", raw: enabled + "  required_categories: [usage]\n" + optIn, wantAsync: true},
		{name: "required_nonusage", raw: enabled + "  recording_policy: required_pre_work\n  required_categories: [audit]\n" + optIn, wantAsync: true},
		{name: "disabled_inactive_policy", raw: disabled + requiredUsage + optIn, wantAsync: true},
		{name: "normalized_required_usage_conflict", raw: enabled + requiredUsage + optIn, wantConflict: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eff, err := config.LoadEffective(t.Context(), []byte(tc.raw), config.LoadEffectiveOptions{})
			if tc.wantConflict {
				if eff != nil || err == nil || !strings.Contains(err.Error(), "validate config:") || !strings.Contains(err.Error(), "async_optional_usage") {
					t.Fatalf("want effective validation to reject required usage with no candidate, got candidate=%t, err=%v", eff != nil, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("load effective startup config: %v", err)
			}
			if got := eff.Config.ControlPlane.AsyncOptionalUsage; got != tc.wantAsync {
				t.Fatalf("effective async_optional_usage = %t, want %t", got, tc.wantAsync)
			}
		})
	}
}

func TestOptionalUsageConfig_NonBooleanRejected(t *testing.T) {
	t.Parallel()

	_, category, err := config.StrictDecode([]byte("control_plane:\n  async_optional_usage: [true]\n"))
	if err == nil || category != config.CategoryMalformedYAML {
		t.Fatalf("want a typed boolean decode error, got category=%s, err=%v", category, err)
	}
}
