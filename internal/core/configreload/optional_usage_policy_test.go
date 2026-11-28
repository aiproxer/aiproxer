package configreload_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/configreload"
	"gopkg.in/yaml.v3"
)

func TestOptionalUsagePolicy_EffectiveReload(t *testing.T) {
	t.Parallel()

	const on = "enabled: true\n"
	const off = "enabled: false\n"
	const async = "async_optional_usage: true\n"
	const sync = "async_optional_usage: false\n"
	const redaction = "redaction_default: strict\n"
	const requiredUsage = "recording_policy: ' ReQuIrEd_PrE_WoRk '\nrequired_categories: [audit, ' UsAgE ']\n"

	for _, tc := range []struct {
		name, active, candidate string
		blocked                 []string
		reloadable              []configreload.SafeChange
		conflict                bool
	}{
		{name: "opt_in_requires_restart_without_partial_changes", active: on + sync, candidate: on + async + redaction, blocked: []string{"control_plane.async_optional_usage"}},
		{name: "opt_out_requires_restart", active: on + async, candidate: on + sync, blocked: []string{"control_plane.async_optional_usage"}},
		{name: "enable_with_async_configured_requires_restart", active: off + async, candidate: on + async, blocked: []string{"control_plane.enabled"}},
		{name: "disable_with_async_configured_requires_restart", active: on + async, candidate: off + async, blocked: []string{"control_plane.enabled"}},
		{name: "disabled_opt_in_requires_restart", active: off, candidate: off + async + requiredUsage, blocked: []string{"control_plane.async_optional_usage"}},
		{name: "enable_and_opt_in_report_both_paths", active: off, candidate: on + async, blocked: []string{"control_plane.async_optional_usage", "control_plane.enabled"}},
		{name: "omitted_and_explicit_false_are_equivalent", active: on, candidate: on + sync},
		{name: "sync_enable_remains_reloadable", active: off, candidate: on + sync, reloadable: []configreload.SafeChange{{Path: "control_plane.enabled", Disposition: configreload.ChangeReloadable}}},
		{name: "compatible_async_candidate_remains_reloadable", active: on + async, candidate: on + async + redaction, reloadable: []configreload.SafeChange{{Path: "control_plane.redaction_default", Disposition: configreload.ChangeReloadable}}},
		{name: "disabled_async_policy_is_inactive", active: off + async, candidate: off + async + requiredUsage, reloadable: []configreload.SafeChange{
			{Path: "control_plane.recording_policy", Disposition: configreload.ChangeReloadable},
			{Path: "control_plane.required_categories", Disposition: configreload.ChangeReloadable},
		}},
		{name: "effective_required_usage_conflict", active: on + async, candidate: on + async + requiredUsage + redaction, conflict: true},
		{name: "conflicting_opt_in_is_policy_rejection", active: on, candidate: on + async + requiredUsage, conflict: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			active := optionalUsagePolicyConfig(t, tc.active)
			candidate := optionalUsagePolicyConfig(t, tc.candidate)
			changes, err := configreload.ClassifyEffective(active, candidate)
			var restart *configreload.RestartRequiredError
			switch {
			case tc.conflict:
				if len(changes) != 0 || err == nil || errors.As(err, &restart) || !strings.Contains(err.Error(), "async_optional_usage") {
					t.Fatalf("want candidate policy rejection with no eligible changes, got changes=%v, err=%v", changes, err)
				}
			case len(tc.blocked) > 0:
				if len(changes) != 0 || !errors.As(err, &restart) || restart.TotalBlocked != len(tc.blocked) || !slices.Equal(restart.RestartRequiredFields, tc.blocked) {
					t.Fatalf("want restart required for %s with no eligible changes, got changes=%v, err=%v", tc.blocked, changes, err)
				}
			default:
				if err != nil || !slices.Equal(changes, tc.reloadable) {
					t.Fatalf("want changes=%v, got changes=%v, err=%v", tc.reloadable, changes, err)
				}
			}
		})
	}
}

func optionalUsagePolicyConfig(t *testing.T, raw string) *config.EffectiveConfig {
	t.Helper()
	cfg := &config.Config{}
	// Bypass startup validation to exercise the classifier independently,
	// including its rejection of normalized conflicts.
	raw += "store: sqlite\nsqlite_path: unused.sqlite\n"
	if err := yaml.Unmarshal([]byte(raw), &cfg.ControlPlane); err != nil {
		t.Fatal(err)
	}
	return &config.EffectiveConfig{Config: cfg}
}
