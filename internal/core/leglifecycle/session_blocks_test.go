package leglifecycle

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestSessionBlock_AdmissionUsesExactLineageAndExpiry(t *testing.T) {
	now := time.Unix(100, 0)
	c := NewCoordinator(CoordinatorConfig{Now: func() time.Time { return now }})
	c.mu.Lock()
	err := c.putSessionBlockLocked("existing", "provided", time.Minute)
	c.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if !c.SessionBlocked("existing") || c.StartObservedALeg("existing", true, LiveFacts{Principal: "alice"}) != nil {
		t.Fatal("blocked same lineage admitted")
	}
	fresh := c.StartObservedALeg("new", true, LiveFacts{Principal: "alice"})
	if fresh == nil {
		t.Fatal("session block leaked to another lineage")
	}
	fresh.End()
	blocks := c.SessionBlocks()
	if len(blocks) != 1 || blocks[0].ALegID != "existing" || blocks[0].ExpiresAt == nil {
		t.Fatalf("list: %+v", blocks)
	}
	*blocks[0].ExpiresAt = now
	if !c.SessionBlocked("existing") {
		t.Fatal("list snapshot aliases mutable expiry")
	}
	now = now.Add(time.Minute)
	if c.SessionBlocked("existing") || len(c.SessionBlocks()) != 0 {
		t.Fatal("rule active at expiry")
	}
	resumed := c.StartObservedALeg("existing", true, LiveFacts{Principal: "alice"})
	if resumed == nil {
		t.Fatal("expired lineage still denied")
	}
	resumed.End()
}

func TestSessionBlock_CapacityAndTTLErrorsArePreserved(t *testing.T) {
	now := time.Unix(200, 0)
	c := NewCoordinator(CoordinatorConfig{Now: func() time.Time { return now }})
	c.mu.Lock()
	err := c.putSessionBlockLocked("ttl", "provided", maxSessionBlockTTL+time.Second)
	c.mu.Unlock()
	if !errors.Is(err, ErrSessionBlockTTL) || c.SessionBlocked("ttl") {
		t.Fatalf("ttl: %v", err)
	}
	for i := 0; i < maxSessionBlocks; i++ {
		c.mu.Lock()
		err := c.putSessionBlockLocked(fmt.Sprintf("s-%d", i), "", time.Second)
		c.mu.Unlock()
		if err != nil {
			t.Fatalf("fill %d: %v", i, err)
		}
	}
	c.mu.Lock()
	err = c.putSessionBlockLocked("overflow", "", 0)
	c.mu.Unlock()
	if !errors.Is(err, ErrSessionBlockCapacity) || c.SessionBlocked("overflow") {
		t.Fatalf("capacity: %v", err)
	}
	c.mu.Lock()
	err = c.putSessionBlockLocked("s-0", "provided", time.Minute)
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("replacement consumed capacity: %v", err)
	}
	now = now.Add(time.Second)
	c.mu.Lock()
	err = c.putSessionBlockLocked("overflow", "", 0)
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("expiry did not free capacity: %v", err)
	}
	if blocks := c.SessionBlocks(); len(blocks) != 2 || blocks[0].ALegID != "overflow" || blocks[1].ALegID != "s-0" || blocks[1].Reason != "provided" {
		t.Fatalf("list after prune: %+v", blocks)
	}
}

func TestSessionBlock_NilCoordinatorAndReasonRedaction(t *testing.T) {
	var absent *Coordinator
	if absent.SessionBlocked("x") || absent.RemoveSessionBlock("x") || absent.SessionBlocks() == nil || len(absent.SessionBlocks()) != 0 {
		t.Fatal("nil coordinator did not stay open and empty")
	}
	now := time.Unix(300, 0)
	c := NewCoordinator(CoordinatorConfig{Now: func() time.Time { return now }})
	live := c.ObserveLocalCall("live", LiveFacts{Principal: "alice"})
	if live == nil {
		t.Fatal("unblocked local observation refused")
	}
	defer live.End()
	result, err := c.TerminateSession(t.Context(), "live", "free-form\nsecret", time.Minute)
	if err != nil || result.Scopes != 1 {
		t.Fatalf("termination: %+v %v", result, err)
	}
	blocks := c.SessionBlocks()
	if len(blocks) != 1 || blocks[0].ALegID != "live" || blocks[0].Reason != "provided" {
		t.Fatalf("reason not redacted: %+v", blocks)
	}
}
