package runtimebundle

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
)

func TestHostCallVisibility_WithdrawalCancellationReachesBothReaders(t *testing.T) {
	r := visibilityTestReplica(new(visibilityTestRepository))
	observation := r.coordinator.ObserveLocalCall("withdrawal", leglifecycle.LiveFacts{StartedAt: time.Now(), Agent: "pi"})
	defer observation.End()
	r.refresh(t.Context())
	host := &Host{process: &ProcessServices{ALegLifecycle: r.coordinator, visibility: r}}
	for _, cluster := range []bool{false, true} {
		name := "local"
		if cluster {
			name = "cluster"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			view, err := host.CallVisibility(ctx, cluster)
			if err != nil || len(view.Sources) != 1 || len(view.Sources[0].Observations) != 1 {
				t.Fatalf("live reader failed before withdrawal: sources=%d err=%v", len(view.Sources), err)
			}
			cancel()
			if _, err := host.CallVisibility(ctx, cluster); !errors.Is(err, context.Canceled) {
				t.Fatalf("withdrawal cancellation lost before %s reader: %v", name, err)
			}
		})
	}
}
