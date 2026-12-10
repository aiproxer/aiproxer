package leglifecycle

import (
	"errors"
	"testing"
	"time"
)

// A client cancel that arrives after an execution drained reserves the A-leg ID
// so a start racing the drain is refused rather than reviving the lineage. The
// drained execution's own End must not erase that reservation.
func TestALegEnd_StaleEndKeepsCancelReservation(t *testing.T) {
	t.Parallel()
	c := NewCoordinator(CoordinatorConfig{CancelTimeout: time.Second})
	drained := c.StartALeg("reserved-after-drain")
	drained.End()

	if err := c.CancelALeg(t.Context(), "reserved-after-drain", CancelCause{Kind: CancelExplicit}); err != nil {
		t.Fatalf("CancelALeg: %v", err)
	}
	drained.End()

	late := c.StartALeg("reserved-after-drain")
	if !errors.Is(late.Err(), ErrALegCanceled) {
		t.Fatalf("start racing the drain err=%v, want ErrALegCanceled", late.Err())
	}
	if _, _, err := late.BeginBLegLaunch(t.Context(), "b-leg", LiveCandidate{}); err == nil {
		t.Fatal("reserved canceled scope authorized a B-leg launch")
	}
}

// An execution replaced under the same A-leg ID owns the live B-legs. The
// replaced execution's postponed End must not drop that successor from the
// coordinator, or CancelALeg can no longer reach its B-legs.
func TestALegEnd_StaleEndKeepsSuccessorCancellable(t *testing.T) {
	t.Parallel()
	c := NewCoordinator(CoordinatorConfig{CancelTimeout: time.Second})
	replaced := c.StartALeg("replaced-lineage")
	replaced.End()

	successor := c.StartALeg("replaced-lineage")
	bLeg := &recordingBLeg{}
	if err := successor.RegisterBLeg(t.Context(), BLegHandle{ID: "b-successor", Attempt: bLeg}); err != nil {
		t.Fatalf("RegisterBLeg: %v", err)
	}

	replaced.End()

	if err := c.CancelALeg(t.Context(), "replaced-lineage", CancelCause{Kind: CancelClientGone}); err != nil {
		t.Fatalf("CancelALeg successor: %v", err)
	}
	if got := bLeg.calls(); len(got) != 2 || got[0] != "cancel:client_gone" || got[1] != "close" {
		t.Fatalf("successor B-leg calls=%v, want [cancel:client_gone close]", got)
	}
}

// A canceled ordinary scope is shared with executions admitted for the same ID
// until the drain completes, so a start racing the cancel cannot launch. Once
// every execution of the ID ended, the cancel is not a tombstone: the next start
// is a fresh lineage.
func TestStartObservedALeg_CanceledScopeRefusesStartDuringDrain(t *testing.T) {
	t.Parallel()
	c := NewCoordinator(CoordinatorConfig{CancelTimeout: time.Second})
	live := c.StartObservedALeg("drain-lineage", false, LiveFacts{})
	if live == nil {
		t.Fatal("first start refused")
	}
	if err := c.CancelALeg(t.Context(), "drain-lineage", CancelCause{Kind: CancelExplicit}); err != nil {
		t.Fatalf("CancelALeg: %v", err)
	}
	if !errors.Is(live.Err(), ErrALegCanceled) {
		t.Fatalf("canceled live scope err=%v, want ErrALegCanceled", live.Err())
	}

	drained := c.StartObservedALeg("drain-lineage", false, LiveFacts{})
	if drained == nil {
		t.Fatal("admission refused the start instead of sharing the canceled scope")
	}
	if !errors.Is(drained.Err(), ErrALegCanceled) {
		t.Fatalf("start during drain err=%v, want ErrALegCanceled", drained.Err())
	}
	if _, _, err := drained.BeginBLegLaunch(t.Context(), "b-leg"); err == nil {
		t.Fatal("canceled shared scope authorized a B-leg launch")
	}

	live.End()
	drained.End()

	fresh := c.StartObservedALeg("drain-lineage", false, LiveFacts{})
	if fresh == nil {
		t.Fatal("fresh start after the drain was refused")
	}
	if fresh.Err() != nil {
		t.Fatalf("fresh start after the drain err=%v, want an admitted lineage", fresh.Err())
	}
	fresh.End()
}
