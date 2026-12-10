package diag_test

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/diag"
)

// forcedMissOrderedLeafLookup is the negative-control switch: same call
// site, same frames, but reuse is disabled because every consultation
// misses.
type forcedMissOrderedLeafLookup struct {
	calls atomic.Int64
}

func (f *forcedMissOrderedLeafLookup) OrderedLeaf(_ context.Context, _ int, _ []byte) (int64, [32]byte, bool) {
	f.calls.Add(1)
	return 0, [32]byte{}, false
}

// NEGATIVE CONTROL (reconstructed during Spec C slice-review remediation
// F4; NOT the historical task-2.3 RED, which was compile-only): the ordered
// metering savings assertion (every leaf hits, zero misses) is evaluated at
// the same OrderedMeteringSumWithMemo call site with reuse enabled and
// disabled. Enabled it holds; disabled it degrades to all-miss while the
// sum stays identical, proving the assertion is sensitive to the reuse
// mechanism itself.
func TestOrderedLeafMemo_NegativeControl_ReconstructedReuseDisabledDegrades(t *testing.T) {
	t.Parallel()
	items := orderedLeafItems(t)
	cold, ok := diag.OrderedMeteringSum(items, "")
	if !ok {
		t.Fatal("cold ordered sum failed")
	}
	_, collected := orderedCollect(t, items, "")
	leaves := int64(len(collected))
	if leaves == 0 {
		t.Fatal("collected no leaves")
	}
	savingsObserved := func(hits, misses int64) bool {
		return hits == leaves && misses == 0
	}

	t.Run("reuse_enabled", func(t *testing.T) {
		spy := &orderedLeafSpy{items: collected}
		got, ok := diag.OrderedMeteringSumWithMemo(items, "", diag.NewOrderedLeafMemo(t.Context(), spy, false))
		if !ok {
			t.Fatal("enabled-arm ordered sum failed")
		}
		if got != cold {
			t.Fatal("enabled-arm sum differs from cold")
		}
		if !savingsObserved(spy.hits.Load(), spy.misses.Load()) {
			t.Fatalf("savings assertion failed with reuse enabled: hits=%d misses=%d leaves=%d",
				spy.hits.Load(), spy.misses.Load(), leaves)
		}
		t.Logf("enabled: hits=%d misses=%d", spy.hits.Load(), spy.misses.Load())
	})

	t.Run("reuse_disabled_forced_miss", func(t *testing.T) {
		forced := &forcedMissOrderedLeafLookup{}
		got, ok := diag.OrderedMeteringSumWithMemo(items, "", diag.NewOrderedLeafMemo(t.Context(), forced, false))
		if !ok {
			t.Fatal("disabled-arm ordered sum failed")
		}
		if got != cold {
			t.Fatal("disabled-arm sum must keep cold parity")
		}
		if forced.calls.Load() != leaves {
			t.Fatalf("forced-miss consultations=%d, want one per leaf (%d)", forced.calls.Load(), leaves)
		}
		if savingsObserved(0, forced.calls.Load()) {
			t.Fatal("savings assertion unexpectedly holds with reuse disabled")
		}
		t.Logf("disabled-forced-miss: hits=0 misses=%d (savings assertion fails as designed)", forced.calls.Load())
	})
}
