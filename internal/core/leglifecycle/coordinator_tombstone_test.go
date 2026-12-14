package leglifecycle

import (
	"context"
	"fmt"
	"testing"
)

func TestCoordinator_ReservedCancelTombstonesBounded(t *testing.T) {
	t.Parallel()
	c := NewCoordinator(CoordinatorConfig{})
	ctx := context.Background()
	for i := range maxReservedCancels + 500 {
		if err := c.CancelALeg(ctx, fmt.Sprintf("id-%d", i), CancelCause{}); err != nil {
			t.Fatal(err)
		}
	}
	c.mu.Lock()
	gotEntries := len(c.alegs)
	gotReserved := c.reservedCancels
	c.mu.Unlock()
	if gotEntries != maxReservedCancels || gotReserved != maxReservedCancels {
		t.Fatalf("tombstones entries=%d reserved=%d, want bound %d", gotEntries, gotReserved, maxReservedCancels)
	}
	if _, ok := c.alegs["id-0"]; ok {
		t.Fatal("oldest tombstone must be evicted past the bound")
	}
	if _, ok := c.alegs[fmt.Sprintf("id-%d", maxReservedCancels+499)]; !ok {
		t.Fatal("newest tombstone must be retained")
	}
}

func TestCoordinator_ReservedCancelConsumedByStartSurvivesEviction(t *testing.T) {
	t.Parallel()
	c := NewCoordinator(CoordinatorConfig{})
	ctx := context.Background()
	for i := range maxReservedCancels {
		if err := c.CancelALeg(ctx, fmt.Sprintf("id-%d", i), CancelCause{}); err != nil {
			t.Fatal(err)
		}
	}
	started := c.StartTurnALeg("id-0")
	if !started.canceled {
		t.Fatal("cancel-before-start must still cancel the started leg")
	}
	c.mu.Lock()
	reserved := c.reservedCancels
	c.mu.Unlock()
	if reserved != maxReservedCancels-1 {
		t.Fatalf("reserved after consume = %d, want %d", reserved, maxReservedCancels-1)
	}
	for i := range 3 {
		if err := c.CancelALeg(ctx, fmt.Sprintf("extra-%d", i), CancelCause{}); err != nil {
			t.Fatal(err)
		}
	}
	c.mu.Lock()
	_, consumedPresent := c.alegs["id-0"]
	_, evictedPresent := c.alegs["id-1"]
	c.mu.Unlock()
	if !consumedPresent {
		t.Fatal("started leg must not be evicted as a tombstone")
	}
	if evictedPresent {
		t.Fatal("oldest unconsumed tombstone must be evicted")
	}
}
