package proxymemory

import (
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/response"
)

func TestCapturePendingOrderTracksLiveKeys(t *testing.T) {
	h := newCaptureTestHarness(t, captureTestConfig())
	c := h.capture
	key := capturePendingKey("pending", captureTestALeg)
	base := h.clock.Now()
	c.storePending(key, pendingTurn{at: base, sourceSeq: 1})
	c.storePending("peer", pendingTurn{at: base.Add(time.Minute)})
	c.storePending(key, pendingTurn{at: base.Add(2 * time.Minute), sourceSeq: 2})
	assertPendingOrder(t, c)

	// Replacing the old minimum moved it behind the peer. The peer survives
	// exactly at the cutoff, but not one nanosecond later.
	cutoff := base.Add(time.Minute + capturePendingTTL)
	c.storePending("trigger", pendingTurn{at: cutoff})
	if _, ok := c.pending["peer"]; !ok {
		t.Fatal("entry at the cutoff was dropped")
	}
	c.storePending("trigger", pendingTurn{at: cutoff.Add(time.Nanosecond)})
	if _, ok := c.pending["peer"]; ok || c.pending[key].sourceSeq != 2 {
		t.Fatal("expiry did not respect the replacement timestamp")
	}
	assertPendingOrder(t, c)

	observer, err := c.Open(t.Context(), captureTestStreamMeta("pending", captureTestALeg), response.Services{})
	if err != nil {
		t.Fatal(err)
	}
	if err := observer.Finish(t.Context(), response.OutcomeSuccessReleased); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.pending[key]; ok {
		t.Fatal("successful release retained its key")
	}
	assertPendingOrder(t, c)
	c.storePending(key, pendingTurn{at: cutoff, sourceSeq: 3})
	assertPendingOrder(t, c)
}

func TestCapturePendingOrderDiscardsMixedClockIndex(t *testing.T) {
	for _, tc := range []struct {
		name      string
		monoFirst bool
	}{
		{name: "wall-to-monotonic"},
		{name: "monotonic-to-wall", monoFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newCaptureTestHarness(t, captureTestConfig())
			c := h.capture
			mono := time.Now()
			monotonic := mono != mono.Round(0)
			if !monotonic {
				t.Fatal("expected a monotonic sample")
			}
			wall := mono.Round(0)
			first, next := wall, mono
			if tc.monoFirst {
				first, next = mono, wall
			}
			c.storePending("due", pendingTurn{at: first.Add(-time.Nanosecond)})
			c.storePending("boundary", pendingTurn{at: first})
			assertPendingOrder(t, c)
			c.storePending("trigger", pendingTurn{at: next.Add(capturePendingTTL)})
			if !c.pendingOrder.scanOnly || c.pendingOrder.items != nil || c.pendingOrder.positions != nil {
				t.Fatal("mixed clock metadata retained an ordered index")
			}
			_, due := c.pending["due"]
			_, boundary := c.pending["boundary"]
			if due || !boundary || len(c.pending) != 2 || captureCounter(t, h.metrics, EventCaptureDroppedPending) != 1 {
				t.Fatal("mixed clock metadata changed the strict TTL sweep")
			}
		})
	}
}

func assertPendingOrder(t *testing.T, c *Capture) {
	t.Helper()
	o := &c.pendingOrder
	if o.scanOnly || len(c.pending) != len(o.items) || len(o.items) != len(o.positions) {
		t.Fatal("pending order does not have one position per live key")
	}
	for i, entry := range o.items {
		turn, live := c.pending[entry.key]
		pos, indexed := o.positions[entry.key]
		if !live || !indexed || pos != i || entry.at != turn.at || (i > 0 && o.Less(i, (i-1)/2)) {
			t.Fatal("pending order does not match map keys, positions and timestamps")
		}
	}
}
