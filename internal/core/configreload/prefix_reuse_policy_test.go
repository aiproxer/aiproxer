package configreload_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/configreload"
)

func TestClassify_PrefixReuseRetainedBudgetIsRestartRequired(t *testing.T) {
	t.Parallel()
	active := baseConfig()
	candidate := baseConfig()
	candidate.Server.PrefixReuse.RetainedBudgetBytes = 64 << 20
	_, err := configreload.Classify(active, candidate)
	var restart *configreload.RestartRequiredError
	if !errors.As(err, &restart) {
		t.Fatalf("retained budget change must be restart_required, got %v", err)
	}
	if !slices.Contains(restart.RestartRequiredFields, "server.prefix_reuse.retained_budget_bytes") {
		t.Fatalf("restart fields = %v, want server.prefix_reuse.retained_budget_bytes", restart.RestartRequiredFields)
	}
	// Last-good is retained: the active config itself is untouched.
	if active.Server.PrefixReuse.RetainedBudgetBytes != 0 {
		t.Fatalf("active retained budget mutated: %d", active.Server.PrefixReuse.RetainedBudgetBytes)
	}
}

func TestClassify_PrefixReuseRetainedBudgetUnchangedIsNoOp(t *testing.T) {
	t.Parallel()
	active := baseConfig()
	candidate := baseConfig()
	candidate.Server.PrefixReuse.RetainedBudgetBytes = active.Server.PrefixReuse.RetainedBudgetBytes
	changes, err := configreload.Classify(active, candidate)
	if err != nil {
		t.Fatalf("unchanged retained budget rejected: %v", err)
	}
	if len(changes) != 0 {
		t.Fatalf("unchanged retained budget classified as changes: %+v", changes)
	}
}
