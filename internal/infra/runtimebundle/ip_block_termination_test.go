package runtimebundle

import (
	"errors"
	"net/netip"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
)

func TestIPBlockTerminationMatchesOnlyResolvedPrefix(t *testing.T) {
	c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	h := &Host{process: &ProcessServices{ALegLifecycle: c}}
	target := c.StartObservedALeg("same", false, leglifecycle.LiveFacts{ClientIP: "192.0.2.3"})
	other := c.StartObservedALeg("same", false, leglifecycle.LiveFacts{ClientIP: "198.51.100.1"})
	defer target.End()
	defer other.End()
	if _, err := h.TerminateIPBlock(t.Context(), netip.MustParsePrefix("192.0.2.0/24")); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(target.Err(), leglifecycle.ErrOperatorTerminated) || other.Err() != nil {
		t.Fatalf("target=%v other=%v", target.Err(), other.Err())
	}
}
