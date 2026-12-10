package configreload_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/configreload"
)

func TestClassify_SpillKnobsAreRestartRequired(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		path   string
		mutate func(*config.SpillConfig)
	}{
		{
			name: "threshold",
			path: "server.spill.threshold_bytes",
			mutate: func(s *config.SpillConfig) {
				s.ThresholdBytes = 128 << 10
			},
		},
		{
			name: "budget",
			path: "server.spill.budget_bytes",
			mutate: func(s *config.SpillConfig) {
				s.BudgetBytes = 512 << 20
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			active := baseConfig()
			candidate := baseConfig()
			tc.mutate(&candidate.Server.Spill)
			_, err := configreload.Classify(active, candidate)
			var restart *configreload.RestartRequiredError
			if !errors.As(err, &restart) {
				t.Fatalf("spill change must restart_required, got %v", err)
			}
			if !slices.Contains(restart.RestartRequiredFields, tc.path) {
				t.Fatalf("restart fields = %v, want %q", restart.RestartRequiredFields, tc.path)
			}
		})
	}
}

func TestClassify_SpillDefaultsSpelledOutAreNoOp(t *testing.T) {
	t.Parallel()
	active := baseConfig()
	candidate := baseConfig()
	candidate.Server.Spill = config.SpillConfig{
		ThresholdBytes: 64 << 10,
		BudgetBytes:    256 << 20,
	}
	changes, err := configreload.Classify(active, candidate)
	if err != nil {
		t.Fatalf("spelled-out defaults rejected: %v", err)
	}
	if len(changes) != 0 {
		t.Fatalf("spelled-out defaults classified as changes: %+v", changes)
	}
}
