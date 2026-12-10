package runtimebundle

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type backendTerminationStream struct{}

func (backendTerminationStream) Recv(context.Context) (aipapi.Event, error) {
	return aipapi.Event{}, io.EOF
}

func (backendTerminationStream) Cancel(context.Context, aipapi.CancelCause) aipapi.CancelResult {
	return aipapi.CancelResult{Mode: aipapi.CancelModeCloseOnly}
}
func (backendTerminationStream) Close() error { return nil }

func TestBackendTerminationMatchesOnlySelectedBridge(t *testing.T) {
	c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	h := &Host{process: &ProcessServices{ALegLifecycle: c}}
	selected := c.StartObservedALeg("same", false, leglifecycle.LiveFacts{})
	contender := c.StartObservedALeg("same", false, leglifecycle.LiveFacts{})
	defer selected.End()
	defer contender.End()
	for i, a := range []*leglifecycle.ALeg{selected, contender} {
		legID := fmt.Sprintf("leg-%d", i)
		_, permit, err := a.BeginBLegLaunch(t.Context(), legID, leglifecycle.LiveCandidate{Backend: "target", Model: "model"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = permit.Commit(backendTerminationStream{}); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			a.MarkBridged(legID)
		}
	}
	result, err := h.TerminateBackendBridges(t.Context(), "target")
	if err != nil || result.Partial {
		t.Fatalf("termination partial=%t err=%v", result.Partial, err)
	}
	if !errors.Is(selected.Err(), leglifecycle.ErrOperatorTerminated) || contender.Err() != nil {
		t.Fatalf("selected=%v contender=%v", selected.Err(), contender.Err())
	}
}
