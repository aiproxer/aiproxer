package leglifecycle

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestTerminateExecutions_ExactScopeAndNoReservation(t *testing.T) {
	c := NewCoordinator(CoordinatorConfig{})
	first := c.StartObservedALeg("lineage", true, LiveFacts{Credential: "first"})
	sibling := c.StartObservedALeg("lineage", true, LiveFacts{Credential: "sibling"})
	openCtx, permit, err := first.BeginBLegLaunch(t.Context(), "b")
	if err != nil {
		t.Fatal(err)
	}
	result, err := c.TerminateExecutions(t.Context(), func(row LiveCall) bool { return row.Credential == "first" })
	if err != nil || result.Scopes != 1 || !result.Partial || len(result.BLegIDs) != 1 || result.BLegIDs[0] != "b" {
		t.Fatalf("termination: %+v %v", result, err)
	}
	if openCtx.Err() == nil || !errors.Is(first.Err(), ErrOperatorTerminated) || !errors.Is(first.Err(), ErrALegCanceled) || sibling.Err() != nil {
		t.Fatal("withdrawal did not isolate exact scope")
	}
	permit.Abort()
	first.End()
	sibling.End()
	result, err = c.TerminateLineage(t.Context(), "lineage", nil)
	if err != nil || result.Scopes != 0 {
		t.Fatalf("ended: %+v %v", result, err)
	}
	next := c.StartObservedALeg("lineage", true, LiveFacts{})
	defer next.End()
	if next.Err() != nil {
		t.Fatal("new scope was canceled")
	}
	result, err = c.TerminateLineage(t.Context(), "unknown", nil)
	if err != nil || result.Scopes != 0 {
		t.Fatalf("unknown: %+v %v", result, err)
	}
	unknown := c.StartObservedALeg("unknown", true, LiveFacts{})
	defer unknown.End()
	if unknown.Err() != nil {
		t.Fatal("unknown ID was reserved")
	}
}

func TestTerminateLineage_CleanupBoundedAfterCallerDisconnect(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c := NewCoordinator(CoordinatorConfig{CancelTimeout: 50 * time.Millisecond})
	a := c.StartObservedALeg("live", true, LiveFacts{})
	defer a.End()
	b := &nonCooperativeBLeg{cancelStarted: make(chan struct{}), cancelDone: make(chan struct{}), releaseCancel: make(chan struct{})}
	if err := a.RegisterBLeg(ctx, BLegHandle{ID: "blocked", Attempt: b}); err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		result TerminationResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := c.TerminateLineage(ctx, "live", nil)
		done <- outcome{result, err}
	}()
	select {
	case <-b.cancelStarted:
	case <-time.After(time.Second):
		t.Fatal("Cancel was not called")
	}
	next := c.StartObservedALeg("live", true, LiveFacts{})
	defer next.End()
	cancel()
	select {
	case out := <-done:
		if !errors.Is(out.err, context.DeadlineExceeded) || !out.result.Partial || out.result.Scopes != 1 || len(out.result.BLegIDs) != 1 || out.result.BLegIDs[0] != "blocked" || b.closeCalls.Load() != 1 {
			t.Fatalf("outcome: %+v / %v", out.result, out.err)
		}
	case <-time.After(time.Second):
		t.Fatal("cleanup did not complete within budget")
	}
	if next.Err() != nil {
		t.Fatal("termination of accepted scope canceled a later scope")
	}
}

func TestTerminateLineage_SharedOrdinaryScopeOnceAndLocalObservationAlone(t *testing.T) {
	c := NewCoordinator(CoordinatorConfig{})
	x := c.StartObservedALeg("shared", false, LiveFacts{Principal: "x"})
	y := c.StartObservedALeg("shared", false, LiveFacts{Principal: "y"})
	other := c.StartObservedALeg("other", false, LiveFacts{Principal: "other"})
	local := c.ObserveLocalCall("local", LiveFacts{Principal: "local"})
	defer x.End()
	defer y.End()
	defer other.End()
	defer local.End()
	result, err := c.TerminateLineage(t.Context(), "shared", nil)
	if err != nil || result.Scopes != 1 || len(result.ALegIDs) != 1 || result.ALegIDs[0] != "shared" {
		t.Fatalf("shared scope: %+v %v", result, err)
	}
	if !errors.Is(x.Err(), ErrOperatorTerminated) || !errors.Is(y.Err(), ErrOperatorTerminated) || other.Err() != nil || local.Err() != nil {
		t.Fatal("shared-authority termination did not stay exact")
	}
	woke := make(chan struct{})
	stop := local.OnOperatorTermination(func() { close(woke) })
	defer stop()
	result, err = c.TerminateExecutions(t.Context(), func(row LiveCall) bool { return row.Principal == "local" })
	if err != nil || result.Scopes != 1 || len(result.ALegIDs) != 1 || result.ALegIDs[0] != "local" {
		t.Fatalf("local observation: %+v %v", result, err)
	}
	select {
	case <-woke:
	case <-time.After(time.Second):
		t.Fatal("local observation was not woken")
	}
	if !errors.Is(local.Err(), ErrOperatorTerminated) || other.Err() != nil {
		t.Fatal("local termination was not exact")
	}
	result, err = c.TerminateExecutions(t.Context(), func(row LiveCall) bool { return row.Principal == "local" || row.ALegID == "shared" })
	if err != nil || result.Scopes != 0 {
		t.Fatalf("already terminated units were accepted again: %+v %v", result, err)
	}
}

func TestTerminateExecutions_PreservesSiblingLifecycle(t *testing.T) {
	c := NewCoordinator(CoordinatorConfig{})
	first := c.StartObservedALeg("shared", false, LiveFacts{Principal: "first"})
	sibling := c.StartObservedALeg("shared", false, LiveFacts{Principal: "sibling"})
	defer sibling.End()
	firstCtx, firstPermit, err := first.BeginBLegLaunch(t.Context(), "first")
	if err != nil {
		t.Fatal(err)
	}
	siblingCtx, siblingPermit, err := sibling.BeginBLegLaunch(t.Context(), "sibling")
	if err != nil {
		t.Fatal(err)
	}
	defer siblingPermit.Abort()
	result, err := c.TerminateExecutions(t.Context(), func(row LiveCall) bool { return row.Principal == "first" })
	if err != nil || result.Scopes != 1 || len(result.BLegIDs) != 1 || result.BLegIDs[0] != "first" {
		t.Fatalf("withdrawal: %+v %v", result, err)
	}
	if firstCtx.Err() == nil || siblingCtx.Err() != nil || !errors.Is(first.Err(), ErrOperatorTerminated) || sibling.Err() != nil {
		t.Fatal("withdrawal did not stay execution-local")
	}
	if result, err := firstPermit.Commit(&recordingBLeg{}); err != nil || !result.Canceled {
		t.Fatalf("withdrawn launch committed: %+v %v", result, err)
	}
	if err := first.Cancel(t.Context(), CancelCause{Kind: CancelContextDone}); err != nil {
		t.Fatal(err)
	}
	first.End()
	if sibling.Err() != nil {
		t.Fatal("withdrawn execution cleanup canceled sibling")
	}
	if err := c.CancelALeg(t.Context(), "shared", CancelCause{Kind: CancelExplicit}); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(sibling.Err(), ErrALegCanceled) || siblingCtx.Err() == nil {
		t.Fatal("lineage cancellation lost surviving execution")
	}
}
