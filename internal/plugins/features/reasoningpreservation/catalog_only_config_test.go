package reasoningpreservation_test

import (
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/plugins/features/reasoningpreservation"
)

func TestNewCatalogOnlyConfigExactDefaults(t *testing.T) {
	t.Parallel()
	node, err := reasoningpreservation.NewCatalogOnlyConfig()
	if err != nil {
		t.Fatal(err)
	}
	again, err := reasoningpreservation.NewCatalogOnlyConfig()
	if err != nil {
		t.Fatal(err)
	}
	if nodeYAML(t, node) != nodeYAML(t, again) {
		t.Fatal("catalog-only config must be deterministic")
	}
	text := nodeYAML(t, node)
	if strings.Contains(text, "compression") {
		t.Fatalf("catalog-only config must not render compression:\n%s", text)
	}
	decoded, err := reasoningpreservation.DecodeConfig(node)
	if err != nil {
		t.Fatal(err)
	}
	if decoded.Action != reasoningpreservation.ActionRestore || !decoded.UseBuiltinCatalog {
		t.Fatalf("action/catalog = %q/%v", decoded.Action, decoded.UseBuiltinCatalog)
	}
	if len(decoded.Rules) != 0 {
		t.Fatalf("rules must be empty, got %+v", decoded.Rules)
	}
	if decoded.OnAmbiguous != reasoningpreservation.PolicyLogSkip ||
		decoded.OnUnrepresentable != reasoningpreservation.PolicyLogSkip ||
		decoded.OnStateError != reasoningpreservation.PolicyLogSkip {
		t.Fatalf("policies must all be log_skip: %+v", decoded)
	}
	if decoded.State.TTL != 24*time.Hour || decoded.State.MaxTurnsPerSession != 256 ||
		decoded.State.MaxReasoningBytesPerTurn != 1048576 || decoded.State.MaxSessionBytes != 33554432 {
		t.Fatalf("state bounds = %+v", decoded.State)
	}
	if decoded.Compression.Enabled {
		t.Fatal("compression must stay disabled/absent")
	}
}
