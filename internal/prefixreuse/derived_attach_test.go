package prefixreuse

import (
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/blobread"
)

// AttachDerived merges consumer sets onto a staged decoded candidate: both
// formats at the same index hit independently, mutated and cross-format
// views miss, and a second attach replaces only its own keys.
func TestAttachDerived_MergesFormatsAndReplacesKeys(t *testing.T) {
	f := setup(t, nil, 1<<20, 8, time.Minute)
	f.start(t)
	view := testView(`{"role":"user","content":"alpha"}`)
	item := messageItem(0, "alpha")
	cand, ok := f.s.StageDecoded(t.Context(), input(1), view, []DecodedItem{item})
	if !ok {
		t.Fatal("decoded staging refused")
	}
	atomExact := FrameExactInput(ExactField{Present: true, Data: []byte("atom-frame")})
	leafExact := FrameExactInput(ExactField{Present: true, Data: []byte("leaf-frame")})
	atomSet := []DerivedItem{{Format: "test/atom/v1", Exact: atomExact, Values: ItemValues{
		Atom: AtomValue{Identity: []byte("atom-1")}, HasAtom: true,
	}}}
	leafSet := []DerivedItem{{Format: "test/leaf/v1", Exact: leafExact, Values: ItemValues{
		Leaf: LeafValue{Length: 7}, HasLeaf: true,
	}}}
	if !cand.AttachDerived(t.Context(), atomSet) || !cand.AttachDerived(t.Context(), leafSet) {
		t.Fatal("attach refused")
	}
	// Replacement attach for the atom key only.
	if !cand.AttachDerived(t.Context(), []DerivedItem{{Format: "test/atom/v1", Exact: atomExact, Values: ItemValues{
		Atom: AtomValue{Identity: []byte("atom-2")}, HasAtom: true,
	}}}) {
		t.Fatal("replacement attach refused")
	}
	if !f.s.Publish(t.Context(), cand) {
		t.Fatal("unified publication refused")
	}
	lease, ok := f.s.Acquire(t.Context(), input(1))
	if !ok {
		t.Fatal("acquire refused")
	}
	defer lease.Release()
	memo, ok := lease.RequestMemo(t.Context(), input(1))
	if !ok {
		t.Fatal("memo refused")
	}
	defer memo.Close()
	gotAtom, ok := memo.ValuesFor(t.Context(), CurrentItemView{Index: 0, Format: "test/atom/v1", Exact: atomExact})
	if !ok || string(gotAtom.Atom.Identity) != "atom-2" {
		t.Fatalf("atom values=%+v ok=%v", gotAtom, ok)
	}
	gotLeaf, ok := memo.ValuesFor(t.Context(), CurrentItemView{Index: 0, Format: "test/leaf/v1", Exact: leafExact})
	if !ok || gotLeaf.Leaf.Length != 7 {
		t.Fatalf("leaf values=%+v ok=%v", gotLeaf, ok)
	}
	// Cross-format and mutated views miss.
	if _, ok := memo.ValuesFor(t.Context(), CurrentItemView{Index: 0, Format: "test/atom/v1", Exact: leafExact}); ok {
		t.Fatal("cross-format frame matched an attached slot")
	}
	mutated := append([]byte(nil), atomExact...)
	mutated[len(mutated)-1] ^= 0xff
	if _, ok := memo.ValuesFor(t.Context(), CurrentItemView{Index: 0, Format: "test/atom/v1", Exact: mutated}); ok {
		t.Fatal("mutated frame matched an attached slot")
	}
	// Mutating a returned copy must not corrupt the stored slot.
	gotAtom.Atom.Identity[0] = 'X'
	again, ok := memo.ValuesFor(t.Context(), CurrentItemView{Index: 0, Format: "test/atom/v1", Exact: atomExact})
	if !ok || string(again.Atom.Identity) != "atom-2" {
		t.Fatalf("stored slot corrupted via returned copy: %+v ok=%v", again, ok)
	}
}

// Cumulative (watermark) slots describe the entire preceding stream, so a
// later collector set for the watermark format must replace that format's
// whole slot set: trailing keys from an earlier longer collector describe a
// different trajectory and must not survive. Per-item formats (leaf here)
// keep merge semantics: a shorter later set replaces only its own keys and
// trailing independent leaves stay attached.
func TestAttachDerived_WatermarkSetReplacesWholeCumulativeFormat(t *testing.T) {
	f := setup(t, nil, 1<<20, 8, time.Minute)
	f.start(t)
	view := testView(`{"role":"user","content":"alpha"}`)
	item := messageItem(0, "alpha")
	cand, ok := f.s.StageDecoded(t.Context(), input(1), view, []DecodedItem{item})
	if !ok {
		t.Fatal("decoded staging refused")
	}
	wmItem := func(frame, state string) DerivedItem {
		return DerivedItem{Format: blobread.WatermarkSlotFormat, Exact: FrameExactInput(ExactField{Present: true, Data: []byte(frame)}), Values: ItemValues{
			Watermark: WatermarkValue{State: []byte(state)}, HasWatermark: true,
		}}
	}
	oldSet := []DerivedItem{wmItem("old-frame-0", "old-state-0"), wmItem("old-frame-1", "old-state-1")}
	newSet := []DerivedItem{wmItem("new-frame-0", "new-state-0")}
	leafItem := func(frame string, length int64) DerivedItem {
		return DerivedItem{Format: "test/leaf/v1", Exact: FrameExactInput(ExactField{Present: true, Data: []byte(frame)}), Values: ItemValues{
			Leaf: LeafValue{Length: length}, HasLeaf: true,
		}}
	}
	leafOld := []DerivedItem{leafItem("leaf-frame-0", 10), leafItem("leaf-frame-1", 11)}
	leafNew := []DerivedItem{leafItem("leaf-frame-0", 20)}
	for _, set := range [][]DerivedItem{oldSet, leafOld, newSet, leafNew} {
		if !cand.AttachDerived(t.Context(), set) {
			t.Fatal("attach refused")
		}
	}
	if !f.s.Publish(t.Context(), cand) {
		t.Fatal("unified publication refused")
	}
	lease, ok := f.s.Acquire(t.Context(), input(1))
	if !ok {
		t.Fatal("acquire refused")
	}
	defer lease.Release()
	memo, ok := lease.RequestMemo(t.Context(), input(1))
	if !ok {
		t.Fatal("memo refused")
	}
	defer memo.Close()
	newFrame := FrameExactInput(ExactField{Present: true, Data: []byte("new-frame-0")})
	gotWM, ok := memo.ValuesFor(t.Context(), CurrentItemView{Index: 0, Format: blobread.WatermarkSlotFormat, Exact: newFrame})
	if !ok || string(gotWM.Watermark.State) != "new-state-0" {
		t.Fatalf("watermark slot 0 not replaced: %+v ok=%v", gotWM, ok)
	}
	tailFrame := FrameExactInput(ExactField{Present: true, Data: []byte("old-frame-1")})
	if _, ok := memo.ValuesFor(t.Context(), CurrentItemView{Index: 1, Format: blobread.WatermarkSlotFormat, Exact: tailFrame}); ok {
		t.Fatal("stale trailing watermark slot from the earlier longer collector survived")
	}
	leafTail := FrameExactInput(ExactField{Present: true, Data: []byte("leaf-frame-1")})
	gotLeaf, ok := memo.ValuesFor(t.Context(), CurrentItemView{Index: 1, Format: "test/leaf/v1", Exact: leafTail})
	if !ok || gotLeaf.Leaf.Length != 11 {
		t.Fatalf("independent trailing leaf must keep merge semantics: %+v ok=%v", gotLeaf, ok)
	}
}

// Attach after publication refuses, and budget refusal leaves the candidate
// publishable without derived values.
func TestAttachDerived_Refusals(t *testing.T) {
	f := setup(t, nil, 1<<20, 8, time.Minute)
	f.start(t)
	view := testView(`{"role":"user","content":"alpha"}`)
	item := messageItem(0, "alpha")
	exact := FrameExactInput(ExactField{Present: true, Data: []byte("frame")})
	set := []DerivedItem{{Format: "test/atom/v1", Exact: exact, Values: ItemValues{
		Atom: AtomValue{Identity: []byte("atom-1")}, HasAtom: true,
	}}}
	cand, ok := f.s.StageDecoded(t.Context(), input(1), view, []DecodedItem{item})
	if !ok {
		t.Fatal("decoded staging refused")
	}
	if !f.s.Publish(t.Context(), cand) {
		t.Fatal("publication refused")
	}
	if cand.AttachDerived(t.Context(), set) {
		t.Fatal("attach after publication succeeded")
	}
}
