package leglifecycle

import (
	"errors"
	"testing"
	"time"
)

func TestLiveCalls_IsolatesOverlappingTurnsAndBridgePublication(t *testing.T) {
	c := NewCoordinator(CoordinatorConfig{})
	start := time.Unix(100, 0).UTC()
	a := c.StartObservedALeg("lineage", false, LiveFacts{StartedAt: start, Principal: "alice"})
	b := c.StartObservedALeg("lineage", false, LiveFacts{StartedAt: start, Principal: "bob"})
	if a == b || len(c.Snapshot()) != 2 {
		t.Fatal("overlapping calls of one lineage must remain independently visible")
	}
	_, permit, err := a.BeginBLegLaunch(t.Context(), "b1", LiveCandidate{Backend: "primary", Model: "model-a"})
	if err != nil {
		t.Fatal(err)
	}
	check := func(state string) {
		t.Helper()
		found := false
		for _, row := range c.Snapshot() {
			if row.Principal == "bob" && len(row.BLegs) != 0 {
				t.Fatalf("sibling contains other turn's B-leg: %+v", row)
			}
			if row.Principal == "alice" {
				if len(row.BLegs) != 1 || row.BLegs[0].State != state || row.BLegs[0].Backend != "primary" || row.BLegs[0].Model != "model-a" {
					t.Fatalf("expected primary %s, got %+v", state, row)
				}
				row.BLegs[0].Backend = "mutated snapshot"
				found = true
			}
		}
		if !found {
			t.Fatal("alice not found")
		}
	}
	check("launching")
	if _, err := permit.Commit(&recordingBLeg{}); err != nil {
		t.Fatal(err)
	}
	check("opened")
	a.MarkBridged("b1")
	check("bridged")
	// Ending an observation must not erase a different execution's B-leg.
	_, siblingPermit, err := b.BeginBLegLaunch(t.Context(), "b2", LiveCandidate{Backend: "sibling", Model: "model-b"})
	if err != nil {
		t.Fatal(err)
	}
	defer siblingPermit.Abort()
	a.End()
	a.End()
	rows := c.Snapshot()
	if len(rows) != 1 || rows[0].Principal != "bob" || len(rows[0].BLegs) != 1 || rows[0].BLegs[0].ID != "b2" {
		t.Fatalf("ending one turn removed sibling: %+v", rows)
	}
	b.End()
	if len(c.Snapshot()) != 0 {
		t.Fatal("ended calls retained")
	}
}

func TestLiveCalls_AbortReleaseAndReservedCancel(t *testing.T) {
	c := NewCoordinator(CoordinatorConfig{})
	if err := c.CancelALeg(t.Context(), "reserved", CancelCause{Kind: CancelExplicit}); err != nil {
		t.Fatal(err)
	}
	if len(c.Snapshot()) != 0 {
		t.Fatal("reserved cancellation is not a live call")
	}
	a := c.StartObservedALeg("active", true, LiveFacts{StartedAt: time.Unix(100, 0)})
	_, permit, err := a.BeginBLegLaunch(t.Context(), "failed", LiveCandidate{Backend: "backend", Model: "model"})
	if err != nil {
		t.Fatal(err)
	}
	permit.Abort()
	if rows := c.Snapshot(); len(rows) != 1 || len(rows[0].BLegs) != 0 {
		t.Fatalf("aborted launch retained: %+v", rows)
	}
	_, permit, err = a.BeginBLegLaunch(t.Context(), "opened", LiveCandidate{Backend: "backend", Model: "model"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := permit.Commit(&recordingBLeg{}); err != nil {
		t.Fatal(err)
	}
	a.ReleaseBLeg("opened")
	if rows := c.Snapshot(); len(rows) != 1 || len(rows[0].BLegs) != 0 {
		t.Fatalf("released attempt retained: %+v", rows)
	}
	a.End()
}

func TestLiveCalls_BridgeReplacementUsesRegisteredAttempts(t *testing.T) {
	c := NewCoordinator(CoordinatorConfig{})
	a := c.StartObservedALeg("lineage", false, LiveFacts{})
	defer a.End()
	for _, id := range []string{"first", "next"} {
		_, permit, err := a.BeginBLegLaunch(t.Context(), id, LiveCandidate{Backend: id})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := permit.Commit(&recordingBLeg{}); err != nil {
			t.Fatal(err)
		}
	}
	a.MarkBridged("first")
	a.MarkBridged("next", "first")
	states := map[string]string{}
	for _, leg := range c.Snapshot()[0].BLegs {
		states[leg.ID] = leg.State
	}
	if len(states) != 2 || states["first"] != "opened" || states["next"] != "bridged" {
		t.Fatalf("replacement publication: %v", states)
	}
	if err := a.Cancel(t.Context(), CancelCause{Kind: CancelExplicit}); err != nil {
		t.Fatal(err)
	}
	if rows := c.Snapshot(); len(rows) != 1 || len(rows[0].BLegs) != 0 {
		t.Fatalf("canceled lifecycle retained attempts: %+v", rows)
	}
}

func TestLiveCalls_StalePermitCommitPreservesSuccessorAttribution(t *testing.T) {
	c := NewCoordinator(CoordinatorConfig{})
	a := c.StartObservedALeg("lineage", false, LiveFacts{Principal: "alice"})
	b := c.StartObservedALeg("lineage", false, LiveFacts{Principal: "bob"})
	defer a.End()
	defer b.End()
	_, first, err := a.BeginBLegLaunch(t.Context(), "shared", LiveCandidate{Backend: "first"})
	if err != nil {
		t.Fatal(err)
	}
	_, next, err := b.BeginBLegLaunch(t.Context(), "shared", LiveCandidate{Backend: "next"})
	if err != nil {
		t.Fatal(err)
	}
	late := &recordingBLeg{}
	if result, err := first.Commit(late); !result.Canceled || !errors.Is(err, ErrBLegInactive) {
		t.Fatalf("superseded commit = %+v, %v", result, err)
	}
	if len(late.calls()) != 0 {
		t.Fatal("late handle cleanup must stay with its opening owner")
	}
	check := func(principal, backend, state string) {
		t.Helper()
		seen := 0
		for _, row := range c.Snapshot() {
			for _, leg := range row.BLegs {
				seen++
				if row.Principal != principal || leg.Backend != backend || leg.State != state {
					t.Fatalf("unexpected attribution: %+v", row)
				}
			}
		}
		if seen != 1 {
			t.Fatalf("expected exactly one visible B-leg, got %d", seen)
		}
	}
	check("bob", "next", "launching")
	if _, err := next.Commit(&recordingBLeg{}); err != nil {
		t.Fatal(err)
	}
	check("bob", "next", "opened")
	first.Release()
	check("bob", "next", "opened")
	next.Release()
	for _, row := range c.Snapshot() {
		if len(row.BLegs) != 0 {
			t.Fatalf("released leg remains visible: %+v", row)
		}
	}
}

func TestLiveCalls_OrdinaryExecutionInheritsCanceledALeg(t *testing.T) {
	c := NewCoordinator(CoordinatorConfig{})
	first := c.StartALeg("lineage")
	defer first.End()
	if err := first.Cancel(t.Context(), CancelCause{Kind: CancelExplicit}); err != nil {
		t.Fatal(err)
	}
	next := c.StartObservedALeg("lineage", false, LiveFacts{Principal: "alice"})
	defer next.End()
	if _, _, err := next.BeginBLegLaunch(t.Context(), "new"); !errors.Is(err, ErrALegCanceled) {
		t.Fatalf("launch after lineage cancellation: %v, want ErrALegCanceled", err)
	}
}

func TestLiveCalls_ObservedSecureTurnsRetainCancellationIsolation(t *testing.T) {
	c := NewCoordinator(CoordinatorConfig{})
	a := c.StartObservedALeg("lineage", true, LiveFacts{Principal: "alice"})
	b := c.StartObservedALeg("lineage", true, LiveFacts{Principal: "bob"})
	defer b.End()
	if err := a.CancelActiveTurn(t.Context(), CancelCause{Kind: CancelExplicit}); err != nil {
		t.Fatal(err)
	}
	if err := b.Err(); err != nil {
		t.Fatalf("cancel leaked into sibling: %v", err)
	}
	a.End()
	if err := a.CancelActiveTurn(t.Context(), CancelCause{Kind: CancelExplicit}); !errors.Is(err, ErrTurnInactive) {
		t.Fatalf("ended turn remains cancellable: %v", err)
	}
	if rows := c.Snapshot(); len(rows) != 1 || rows[0].Principal != "bob" {
		t.Fatalf("unexpected inventory: %+v", rows)
	}
}
