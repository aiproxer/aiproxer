package checkpoint_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/metering/checkpoint"
)

// forcedMissBillableLeafLookup is the negative-control switch: same call
// site, same frames, but reuse is disabled because every consultation
// misses.
type forcedMissBillableLeafLookup struct {
	calls atomic.Int64
}

func (f *forcedMissBillableLeafLookup) BillableLeaf(_ context.Context, _ int, _ []byte) (int64, [32]byte, bool) {
	f.calls.Add(1)
	return 0, [32]byte{}, false
}

// NEGATIVE CONTROL (reconstructed during Spec C slice-review remediation
// F4; NOT the historical task-2.3 RED, which was compile-only): the same
// metering savings assertion (every leaf hits the memo, so no leaf is
// recomputed) is evaluated at the same FreezeBillableWithMemo call site
// with reuse enabled and disabled. Enabled, hits == leaves and misses ==
// 0. Disabled (forced-miss lookup, and memo absent), every leaf is
// recomputed cold while the fingerprint stays identical — the assertion
// observably fails. This proves the reuse assertions are sensitive to the
// reuse mechanism itself, not vacuous parity checks.
//
// Note on blob bytes: a verified-proof blob's digest is read-free on both
// arms (the proof path builds the frame without reading), so the
// reuse-sensitive signal for the blob arm is the hit counter, with
// bytesRead==0 additionally asserted on the enabled arm.
func TestBillableLeafMemo_NegativeControl_ReconstructedReuseDisabledDegrades(t *testing.T) {
	t.Parallel()
	call := leafRichLegacyCall()
	cold, items := leafCollectFreeze(t, call)
	leaves := int64(len(items))
	if leaves == 0 {
		t.Fatal("collected no leaves")
	}
	savingsObserved := func(hits, misses int64) bool {
		return hits == leaves && misses == 0
	}

	t.Run("reuse_enabled_inline", func(t *testing.T) {
		spy := &leafSpyLookup{items: items}
		got, err := checkpoint.FreezeBillableWithMemo(call,
			checkpoint.NewBillableLeafMemo(t.Context(), spy, false))
		if err != nil {
			t.Fatal(err)
		}
		if got != cold {
			t.Fatal("enabled-arm freeze differs from cold")
		}
		if !savingsObserved(spy.hits.Load(), spy.misses.Load()) {
			t.Fatalf("savings assertion failed with reuse enabled: hits=%d misses=%d leaves=%d",
				spy.hits.Load(), spy.misses.Load(), leaves)
		}
		t.Logf("enabled inline: hits=%d misses=%d", spy.hits.Load(), spy.misses.Load())
	})

	t.Run("reuse_disabled_forced_miss_inline", func(t *testing.T) {
		forced := &forcedMissBillableLeafLookup{}
		got, err := checkpoint.FreezeBillableWithMemo(call,
			checkpoint.NewBillableLeafMemo(t.Context(), forced, false))
		if err != nil {
			t.Fatal(err)
		}
		if got != cold {
			t.Fatal("disabled-arm freeze must keep cold parity")
		}
		if forced.calls.Load() != leaves {
			t.Fatalf("forced-miss consultations=%d, want one per leaf (%d)", forced.calls.Load(), leaves)
		}
		if savingsObserved(0, forced.calls.Load()) {
			t.Fatal("savings assertion unexpectedly holds with reuse disabled")
		}
		t.Logf("disabled inline: hits=0 recomputed=%d (savings assertion fails as designed)", forced.calls.Load())
	})

	t.Run("reuse_disabled_memo_absent_inline", func(t *testing.T) {
		got, err := checkpoint.FreezeBillable(call)
		if err != nil {
			t.Fatal(err)
		}
		if got != cold {
			t.Fatal("memo-absent freeze must keep cold parity")
		}
		if savingsObserved(0, leaves) {
			t.Fatal("savings assertion unexpectedly holds with memo absent")
		}
		t.Logf("memo-absent inline: hits=0 recomputed=%d (savings assertion fails as designed)", leaves)
	})

	t.Run("reuse_enabled_blob_proof", func(t *testing.T) {
		text := strings.Repeat("spilled history ", 64)
		blobCold, blobItems := leafCollectFreeze(t, leafBlobCall(t, &leafBlobSource{text: text, proof: true}))
		src := &leafBlobSource{text: text, proof: true}
		spy := &leafSpyLookup{items: blobItems}
		got, err := checkpoint.FreezeBillableWithMemo(leafBlobCall(t, src),
			checkpoint.NewBillableLeafMemo(t.Context(), spy, false))
		if err != nil {
			t.Fatal(err)
		}
		if got != blobCold {
			t.Fatal("enabled blob freeze differs from cold")
		}
		if spy.hits.Load() != int64(len(blobItems)) || spy.misses.Load() != 0 {
			t.Fatalf("blob savings failed with reuse enabled: hits=%d misses=%d leaves=%d",
				spy.hits.Load(), spy.misses.Load(), len(blobItems))
		}
		if src.bytesRead.Load() != 0 {
			t.Fatalf("enabled blob arm read %d bytes, want 0", src.bytesRead.Load())
		}
		t.Logf("enabled blob: hits=%d misses=0 bytesRead=0", spy.hits.Load())
	})

	t.Run("reuse_disabled_blob_proof_forced_miss", func(t *testing.T) {
		text := strings.Repeat("spilled history ", 64)
		blobCold, blobItems := leafCollectFreeze(t, leafBlobCall(t, &leafBlobSource{text: text, proof: true}))
		src := &leafBlobSource{text: text, proof: true}
		forced := &forcedMissBillableLeafLookup{}
		got, err := checkpoint.FreezeBillableWithMemo(leafBlobCall(t, src),
			checkpoint.NewBillableLeafMemo(t.Context(), forced, false))
		if err != nil {
			t.Fatal(err)
		}
		if got != blobCold {
			t.Fatal("disabled blob freeze must keep cold parity")
		}
		if forced.calls.Load() != int64(len(blobItems)) {
			t.Fatalf("forced-miss consultations=%d, want %d", forced.calls.Load(), len(blobItems))
		}
		t.Logf("disabled blob: hits=0 recomputed=%d bytesRead=%d (proof digest is read-free; hits are the sensitive signal)",
			forced.calls.Load(), src.bytesRead.Load())
	})
}
