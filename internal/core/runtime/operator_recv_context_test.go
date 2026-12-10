package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type operatorWakeProbe struct{ callback func() }

func (p *operatorWakeProbe) OnOperatorTermination(callback func()) func() bool {
	p.callback = callback
	return func() bool { return false }
}

func TestOperatorRecvContext_InFlightOldWakeCannotCancelRebind(t *testing.T) {
	var wake operatorRecvContext
	defer wake.close()
	owner := &operatorWakeProbe{}
	first := wake.bindOwner(t.Context(), owner)
	inFlight := owner.callback
	parent, cancel := context.WithCancel(t.Context())
	defer cancel()
	second := wake.bindOwner(parent, owner)
	inFlight()
	if first.Err() == nil || second.Err() != nil {
		t.Fatal("old callback canceled replacement binding")
	}
	owner.callback()
	if second.Err() == nil {
		t.Fatal("current callback failed to wake receive")
	}
}

func TestOperatorRecvContext_RebindsOwnerAndEntry(t *testing.T) {
	c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	a := c.StartObservedALeg("first", false, leglifecycle.LiveFacts{})
	b := c.StartObservedALeg("second", false, leglifecycle.LiveFacts{})
	defer a.End()
	defer b.End()
	var wake operatorRecvContext
	defer wake.close()
	old := wake.bind(t.Context(), a)
	current := wake.bind(t.Context(), b)
	if old == current || old.Err() == nil || current.Err() != nil {
		t.Fatal("scope binding was not replaced")
	}
	if _, err := c.TerminateLineage(t.Context(), "first", nil); err != nil {
		t.Fatal(err)
	}
	if current.Err() != nil {
		t.Fatal("old scope canceled new binding")
	}
	p1, err := b.RegisterBLegWithPermit(t.Context(), leglifecycle.BLegHandle{ID: "one", Attempt: aipapi.NewFixedEventStream(nil)})
	if err != nil {
		t.Fatal(err)
	}
	p2, err := b.RegisterBLegWithPermit(t.Context(), leglifecycle.BLegHandle{ID: "two", Attempt: aipapi.NewFixedEventStream(nil)})
	if err != nil {
		t.Fatal(err)
	}
	oldEntry := wake.bind(t.Context(), b, p1)
	newEntry := wake.bind(t.Context(), b, p2)
	if oldEntry == newEntry || oldEntry.Err() == nil || newEntry.Err() != nil {
		t.Fatal("entry binding was not replaced")
	}
	if _, err := c.TerminateBLeg(t.Context(), "second", "one"); err != nil {
		t.Fatal(err)
	}
	if newEntry.Err() != nil {
		t.Fatal("old entry canceled new receive")
	}
	if _, err := c.TerminateBLeg(t.Context(), "second", "two"); err != nil {
		t.Fatal(err)
	}
	if newEntry.Err() == nil || b.Err() != nil {
		t.Fatal("selected wake missing or widened to A-leg")
	}
}

func TestOperatorRecvContext_TracksCallerAndWithdrawal(t *testing.T) {
	c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	a := c.StartObservedALeg("lineage", true, leglifecycle.LiveFacts{})
	defer a.End()
	var wake operatorRecvContext
	defer wake.close()
	first, cancel := context.WithCancel(t.Context())
	defer cancel()
	derived := wake.bind(first, a)
	if wake.bind(first, a) != derived {
		t.Fatal("stable caller did not reuse its operator wake")
	}
	cancel()
	if derived.Err() == nil {
		t.Fatal("caller cancellation lost")
	}
	second, stop := context.WithCancel(t.Context())
	defer stop()
	live := wake.bind(second, a)
	if live.Err() != nil {
		t.Fatal("replacement caller inherited old cancellation")
	}
	if _, err := c.TerminateLineage(t.Context(), "lineage", nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-live.Done():
	case <-time.After(time.Second):
		t.Fatal("operator did not wake receive")
	}
}
