package prefixreuse

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"testing"
	"time"
	"unsafe"

	"github.com/aiproxer/aiproxer/internal/blobread"
)

func derivedFixtureItems() []DerivedItem {
	rawHash := sha256.New()
	_, _ = rawHash.Write([]byte("alpha"))
	marshaler, ok := rawHash.(interface{ MarshalBinary() ([]byte, error) })
	if !ok {
		panic("sha256 hash does not implement BinaryMarshaler")
	}
	state, err := marshaler.MarshalBinary()
	if err != nil {
		panic(err)
	}
	return []DerivedItem{
		{
			Format: "test/v1", Exact: FrameExactInput(ExactField{Present: true, Data: []byte("user")}, ExactField{Present: true, Data: []byte("alpha")}),
			Values: ItemValues{
				Leaf: LeafValue{Length: 5, Sum: sha256.Sum256([]byte("alpha"))}, HasLeaf: true,
				Atom: AtomValue{Identity: []byte("atom-alpha")}, HasAtom: true,
				Compaction: CompactionValue{Hash: sha256.Sum256([]byte("alpha")), RuneCount: 5, ToolCallCount: 0, StartMarkerMask: 0b101}, HasCompaction: true,
				Watermark: WatermarkValue{State: state, Sum: sha256.Sum256([]byte("alpha"))}, HasWatermark: true,
			},
		},
		{
			Format: "test/v1", Exact: FrameExactInput(ExactField{Present: true, Data: []byte("user")}, ExactField{Present: false}),
			Values: ItemValues{Leaf: LeafValue{Length: 0}, HasLeaf: true},
		},
		{
			Format: "test/v1", Exact: FrameExactInput(ExactField{Present: true, Data: []byte("ab")}, ExactField{Present: true, Data: []byte("c")}),
			Values: ItemValues{Atom: AtomValue{Identity: []byte("atom-abc")}, HasAtom: true},
		},
	}
}

func seedDerived(t *testing.T, f *fixture, req uint64, items []DerivedItem) {
	t.Helper()
	c, ok := f.s.StageDerived(t.Context(), input(req), items)
	if !ok {
		t.Fatal("derived staging refused")
	}
	t.Cleanup(c.Discard)
	if !f.s.Publish(t.Context(), c) {
		t.Fatal("derived publication refused")
	}
}

func memoFor(t *testing.T, l *Lease, req uint64) *RequestMemo {
	t.Helper()
	m, ok := l.RequestMemo(t.Context(), input(req))
	if !ok {
		t.Fatal("memo refused under current proof")
	}
	t.Cleanup(m.Close)
	return m
}

func TestDerived_ExactMatchAndMisses(t *testing.T) {
	f := setup(t, nil, 1<<20, 8, time.Minute)
	f.start(t)
	items := derivedFixtureItems()
	seedDerived(t, f, 1, items)
	l := f.acquire(t, 2)
	m := memoFor(t, l, 2)
	for i, item := range items {
		got, ok := m.ValuesFor(t.Context(), CurrentItemView{Index: i, Format: item.Format, Exact: item.Exact})
		if !ok {
			t.Fatalf("item %d exact current input missed", i)
		}
		if item.Values.HasAtom && !bytes.Equal(got.Atom.Identity, item.Values.Atom.Identity) {
			t.Fatalf("item %d atom=%q", i, got.Atom.Identity)
		}
	}
	misses := []struct {
		name string
		view CurrentItemView
	}{
		{"field diff", CurrentItemView{Index: 0, Format: "test/v1", Exact: FrameExactInput(ExactField{Present: true, Data: []byte("user")}, ExactField{Present: true, Data: []byte("ALPHA")})}},
		{"order diff", CurrentItemView{Index: 0, Format: "test/v1", Exact: FrameExactInput(ExactField{Present: true, Data: []byte("alpha")}, ExactField{Present: true, Data: []byte("user")})}},
		{"presence diff", CurrentItemView{Index: 1, Format: "test/v1", Exact: FrameExactInput(ExactField{Present: true, Data: []byte("user")}, ExactField{Present: true})}},
		{"split diff", CurrentItemView{Index: 2, Format: "test/v1", Exact: FrameExactInput(ExactField{Present: true, Data: []byte("a")}, ExactField{Present: true, Data: []byte("bc")})}},
		{"format diff", CurrentItemView{Index: 0, Format: "other/v1", Exact: items[0].Exact}},
		{"wrong index", CurrentItemView{Index: 1, Format: "test/v1", Exact: items[0].Exact}},
		{"index out of range", CurrentItemView{Index: 3, Format: "test/v1", Exact: items[0].Exact}},
		{"negative index", CurrentItemView{Index: -1, Format: "test/v1", Exact: items[0].Exact}},
		{"empty exact", CurrentItemView{Index: 0, Format: "test/v1"}},
		{"fingerprint only", CurrentItemView{Index: 0, Format: "test/v1", Exact: sha256SumBytes(items[0].Values.Leaf.Sum)}},
	}
	for _, tc := range misses {
		if _, ok := m.MatchItem(t.Context(), tc.view); ok {
			t.Errorf("%s: inexact current input matched", tc.name)
		}
	}
	// A VerifiedItem from another memo is not transferable.
	other := memoFor(t, f.acquire(t, 3), 3)
	vi, ok := m.MatchItem(t.Context(), CurrentItemView{Index: 0, Format: items[0].Format, Exact: items[0].Exact})
	if !ok {
		t.Fatal("exact match missed")
	}
	if _, ok := other.Values(vi); ok {
		t.Fatal("verified item transferred across memos")
	}
	if _, ok := m.Values(VerifiedItem{}); ok {
		t.Fatal("zero verified item produced values")
	}
}

func sha256SumBytes(sum [32]byte) []byte { return sum[:] }

func TestDerived_MutationInvalidationAndCopyIsolation(t *testing.T) {
	f := setup(t, nil, 1<<20, 8, time.Minute)
	f.start(t)
	parts := []string{"user", "alpha"}
	viewOf := func() CurrentItemView {
		fields := make([]ExactField, len(parts))
		for i, p := range parts {
			fields[i] = ExactField{Present: true, Data: []byte(p)}
		}
		return CurrentItemView{Index: 0, Format: "test/v1", Exact: FrameExactInput(fields...)}
	}
	items := derivedFixtureItems()[:1]
	items[0].Exact = viewOf().Exact
	seedDerived(t, f, 1, items)
	// Caller mutation of every staged slice must not corrupt stored slots.
	items[0].Exact[0] ^= 0xff
	items[0].Values.Atom.Identity[0] = 'X'
	items[0].Values.Watermark.State[0] ^= 0xff
	l := f.acquire(t, 2)
	m := memoFor(t, l, 2)
	got, ok := m.ValuesFor(t.Context(), viewOf())
	if !ok {
		t.Fatal("stored slot corrupted by caller mutation")
	}
	if string(got.Atom.Identity) != "atom-alpha" {
		t.Fatalf("atom=%q", got.Atom.Identity)
	}
	if _, ok := blobread.RestoreHashState(got.Watermark.State); !ok {
		t.Fatal("stored watermark state corrupted by caller mutation")
	}
	// Mutation of returned values must not corrupt the stored slot.
	got.Atom.Identity[0] = 'Y'
	got.Watermark.State[0] ^= 0xff
	again, ok := m.ValuesFor(t.Context(), viewOf())
	if !ok || string(again.Atom.Identity) != "atom-alpha" {
		t.Fatalf("restored mutation corrupted slot: %q %v", again.Atom.Identity, ok)
	}
	// Mutating the actual call input invalidates the proof (cold recompute
	// is the caller's ordinary path); the raw history path stays intact on
	// decoded entries, exercised in the decoded memo test below.
	parts[1] = "bravo"
	if _, ok := m.MatchItem(t.Context(), viewOf()); ok {
		t.Fatal("mutated call input still matched")
	}
}

func TestDerived_HashStateCloneRestoreIndependent(t *testing.T) {
	h := sha256.New()
	_, _ = h.Write([]byte("alpha"))
	state, ok := blobread.MarshalHashState(h)
	if !ok {
		t.Fatal("marshal refused")
	}
	_, _ = h.Write([]byte("beta"))
	restored, ok := blobread.RestoreHashState(state)
	if !ok {
		t.Fatal("restore refused")
	}
	wantSum := sha256.Sum256([]byte("alpha"))
	if sum := restored.Sum(nil); !bytes.Equal(sum, wantSum[:]) {
		t.Fatal("restored state continued the wrong stream")
	}
	_, _ = restored.Write([]byte("gamma"))
	again, ok := blobread.RestoreHashState(state)
	if !ok || !bytes.Equal(again.Sum(nil), wantSum[:]) {
		t.Fatal("restored-hash mutation corrupted stored state bytes")
	}
	if _, ok := blobread.RestoreHashState(state[:4]); ok {
		t.Fatal("truncated state restored")
	}
	garbage := bytes.Clone(state)
	garbage[0] ^= 0xff
	if _, ok := blobread.RestoreHashState(garbage); ok {
		t.Fatal("garbage state restored")
	}
	cloned, ok := blobread.CloneHashState(state)
	if !ok || !bytes.Equal(cloned, state) {
		t.Fatal("clone mismatch")
	}
	cloned[0] ^= 0xff
	if fresh, ok := blobread.RestoreHashState(state); !ok || !bytes.Equal(fresh.Sum(nil), wantSum[:]) {
		t.Fatal("clone mutation corrupted source state")
	}
	if _, ok := blobread.MarshalHashState(nil); ok {
		t.Fatal("nil hash marshaled")
	}
}

func TestDerived_PostDecodeEntryNeverAuthorizesResume(t *testing.T) {
	f := setup(t, nil, 1<<20, 8, time.Minute)
	f.start(t)
	seedDerived(t, f, 1, derivedFixtureItems())
	l := f.acquire(t, 2)
	view := testView(`{"role":"user","content":"alpha"}`)
	if got, err := l.Verify(t.Context(), input(2), view); err == nil || got.Items != nil {
		t.Fatalf("post-decode entry verified raw history: %+v err=%v", got, err)
	}
	if raw := l.CopyHistory(t.Context(), input(2)); len(raw) != 0 {
		t.Fatalf("post-decode entry exposed raw history %q", raw)
	}
	if _, ok := l.Base(); ok {
		t.Fatal("post-decode entry pinned a verified base")
	}
	m := memoFor(t, l, 2)
	if _, ok := m.MatchItem(t.Context(), CurrentItemView{Index: 0, Format: "test/v1", Exact: derivedFixtureItems()[0].Exact}); !ok {
		t.Fatal("post-decode memo missed its own entry")
	}
}

func TestDerived_ScopeGenerationAndRevocationIsolation(t *testing.T) {
	f := setup(t, nil, 1<<20, 8, time.Minute)
	f.start(t)
	seedDerived(t, f, 1, derivedFixtureItems())
	l := f.acquire(t, 2)
	m := memoFor(t, l, 2)
	view := CurrentItemView{Index: 0, Format: "test/v1", Exact: derivedFixtureItems()[0].Exact}
	if _, ok := m.MatchItem(t.Context(), view); !ok {
		t.Fatal("baseline match missed")
	}
	f.scope.Key = "other-tenant/route"
	if _, ok := f.s.Acquire(t.Context(), input(3)); ok {
		t.Fatal("cross-scope acquire hit")
	}
	if _, ok := m.MatchItem(t.Context(), view); ok {
		t.Fatal("cross-scope memo match hit after scope change")
	}
	f.scope.Key = "owner/session/route"
	original := f.probe
	f.probe = func(ctx context.Context, in ProbeInput) (ScopeProof, bool) {
		p, ok := original(ctx, in)
		p.Generation++
		return p, ok
	}
	if _, ok := f.s.Acquire(t.Context(), input(4)); ok {
		t.Fatal("cross-generation acquire hit")
	}
	if _, ok := m.MatchItem(t.Context(), view); ok {
		t.Fatal("cross-generation memo match hit")
	}
	f.probe = original
	f.allowed.Store(false)
	if _, ok := m.MatchItem(t.Context(), view); ok {
		t.Fatal("revoked memo match hit")
	}
}

func derivedCharge(items []DerivedItem) int64 {
	var n int64
	for _, item := range items {
		n += int64(unsafe.Sizeof(derivedSlot{})) + int64(len(item.Format)) + int64(len(item.Exact))
		if item.Values.HasAtom {
			n += int64(len(item.Values.Atom.Identity))
		}
		if item.Values.HasWatermark {
			n += int64(len(item.Values.Watermark.State))
		}
	}
	return n
}

func TestDerived_BudgetExactZeroWhenUnusedAndEvictionFrees(t *testing.T) {
	const a = `{"role":"user","content":"alpha"}`
	item := messageItem(0, "alpha")
	data, ok := decodedBytes([]DecodedItem{item}, 0)
	if !ok {
		t.Fatal("decoded bytes")
	}
	data += int64(len(a))
	meta := int64(unsafe.Sizeof(segment{})) + segmentPtrBytes
	plain := storeBytes + entryBytes + candidateBytes + meta + data
	items := derivedFixtureItems()[:1]
	want := plain + derivedCharge(items)
	budget, err := NewBudget(want+storeBytes, 4)
	if err != nil {
		t.Fatal(err)
	}
	f := setup(t, budget, want, 4, time.Minute)
	f.start(t)
	view := testView(a)
	if c, ok := f.s.StageDecodedWithDerived(t.Context(), input(1), view, []DecodedItem{item}, []DerivedItem{{}, {}}); ok {
		c.Discard()
		t.Fatal("derived length mismatch staged")
	}
	c, ok := f.s.StageDecodedWithDerived(t.Context(), input(1), view, []DecodedItem{item}, items)
	if !ok {
		t.Fatal("exact derived reservation refused")
	}
	if got := f.b.Stats().Bytes; got != want {
		t.Fatalf("charged=%d want exact %d", got, want)
	}
	c.Discard()
	if got := f.b.Stats().Bytes; got != storeBytes {
		t.Fatalf("discard left charges %+v", f.b.Stats())
	}
	// Unused slots charge exactly the plain decoded reservation.
	plainBudget, _ := NewBudget(plain+storeBytes, 4)
	g := setup(t, plainBudget, plain, 4, time.Minute)
	g.start(t)
	pc, ok := g.s.StageDecoded(t.Context(), input(1), view, []DecodedItem{item})
	if !ok {
		t.Fatal("plain exact reservation refused")
	}
	if got := g.b.Stats().Bytes; got != plain {
		t.Fatalf("plain charged=%d want %d (derived must charge zero when unused)", got, plain)
	}
	pc.Discard()
	g.s.Close()
	if got := plainBudget.Stats(); got != (BudgetStats{}) {
		t.Fatalf("plain leaked %+v", got)
	}

	// Eviction frees the derived charge: one entry slot, same-size reseed.
	ev := setup(t, nil, 1<<20, 1, time.Minute)
	ev.start(t)
	seedDerived(t, ev, 1, items)
	steady := ev.b.Stats().Bytes
	seedDerived(t, ev, 2, items)
	if got := ev.b.Stats().Bytes; got != steady {
		t.Fatalf("eviction did not free derived charge: steady=%d got=%d", steady, got)
	}
	if ev.s.Stats().Evicted == 0 {
		t.Fatal("second seed did not evict the first entry")
	}
	ev.s.Close()
	if got := ev.b.Stats(); got != (BudgetStats{}) {
		t.Fatalf("eviction leaked %+v", got)
	}
}

func TestDerived_NonPublicationOnDiscardAndFailedConfirm(t *testing.T) {
	for _, kind := range []string{"discard", "failed-confirm", "cancelled"} {
		t.Run(kind, func(t *testing.T) {
			f := setup(t, nil, 1<<20, 8, time.Minute)
			f.start(t)
			baseline := f.b.Stats()
			c, ok := f.s.StageDerived(t.Context(), input(1), derivedFixtureItems())
			if !ok {
				t.Fatal("stage refused")
			}
			ctx := t.Context()
			switch kind {
			case "discard":
				c.Discard()
			case "failed-confirm":
				f.allowed.Store(false)
				if f.s.Publish(ctx, c) {
					t.Fatal("failed confirm published")
				}
				f.allowed.Store(true)
			case "cancelled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
				if f.s.Publish(ctx, c) {
					t.Fatal("cancelled publish succeeded")
				}
			}
			c.Discard()
			if got := f.b.Stats(); got != baseline {
				t.Fatalf("non-publication left charges: baseline=%+v got=%+v", baseline, got)
			}
			if _, ok := f.s.Acquire(t.Context(), input(2)); ok {
				t.Fatal("unpublished derived entry acquired")
			}
		})
	}
}

func TestDerived_ScrubbedOnDiscard(t *testing.T) {
	f := setup(t, nil, 1<<20, 8, time.Minute)
	f.start(t)
	c, ok := f.s.StageDerived(t.Context(), input(1), derivedFixtureItems())
	if !ok {
		t.Fatal("stage refused")
	}
	seg := c.entry.segs[len(c.entry.segs)-1]
	slots := seg.derived
	stateBefore := bytes.Clone(slots[0].values.Watermark.State)
	exactBefore := bytes.Clone(slots[0].exact)
	if len(stateBefore) == 0 || len(exactBefore) == 0 {
		t.Fatal("fixture state/exact empty")
	}
	c.Discard()
	for i, b := range slots[0].values.Watermark.State {
		if b != 0 {
			t.Fatalf("watermark state byte %d not scrubbed on discard", i)
		}
	}
	for i, b := range slots[0].exact {
		if b != 0 {
			t.Fatalf("exact snapshot byte %d not scrubbed on discard", i)
		}
	}
}

func TestDerived_DecodedMemoBesideVerifyAndColdPath(t *testing.T) {
	const a = `{"role":"user","content":"alpha"}`
	const b = `{"role":"user","content":"bravo"}`
	items := []DecodedItem{messageItem(0, "alpha"), messageItem(1, "bravo")}
	derived := derivedFixtureItems()[:2]
	f := setup(t, nil, 1<<20, 8, time.Minute)
	f.start(t)
	c, ok := f.s.StageDecodedWithDerived(t.Context(), input(1), testView(a, b), items, derived)
	if !ok {
		t.Fatal("decoded+derived staging refused")
	}
	if !f.s.Publish(t.Context(), c) {
		t.Fatal("publication refused")
	}
	l := f.acquire(t, 2)
	prefix, err := l.Verify(t.Context(), input(2), testView(a, b))
	if err != nil || len(prefix.Items) != 2 {
		t.Fatalf("verify=%+v err=%v", prefix, err)
	}
	m := memoFor(t, l, 2)
	got, ok := m.ValuesFor(t.Context(), CurrentItemView{Index: 1, Format: derived[1].Format, Exact: derived[1].Exact})
	if !ok || !got.HasLeaf {
		t.Fatalf("decoded memo miss: %+v %v", got, ok)
	}
	// Cold path intact after a memo miss on changed input.
	changed := FrameExactInput(ExactField{Present: true, Data: []byte("user")}, ExactField{Present: true, Data: []byte("BRAVO")})
	if _, ok := m.MatchItem(t.Context(), CurrentItemView{Index: 1, Format: "test/v1", Exact: changed}); ok {
		t.Fatal("changed decoded input matched")
	}
	again, err := l.Verify(t.Context(), input(2), testView(a, b))
	if err != nil || len(again.Items) != 2 {
		t.Fatalf("cold verify after miss: %+v %v", again, err)
	}
}

func stageDerivedVerified(t *testing.T, f *fixture, l *Lease, req uint64, current HistoryView, decoded []DecodedItem, derived []DerivedItem) *Candidate {
	t.Helper()
	if l != nil {
		if base, ok := l.Base(); ok {
			defer base.Release()
			if c, ok := f.s.StageDecodedFromWithDerived(t.Context(), input(req), current, decoded, base, derived); ok {
				return c
			}
		}
	}
	c, ok := f.s.StageDecodedWithDerived(t.Context(), input(req), current, decoded, derived)
	if !ok {
		t.Fatal("derived staging refused")
	}
	return c
}

func TestDerived_ShareKeepsBaseSlotsAligned(t *testing.T) {
	const a = `{"role":"user","content":"alpha"}`
	const b = `{"role":"user","content":"bravo"}`
	f := setup(t, nil, 1<<20, 8, time.Minute)
	f.start(t)
	first := derivedFixtureItems()[:1]
	c, ok := f.s.StageDecodedWithDerived(t.Context(), input(1), testView(a), []DecodedItem{messageItem(0, "alpha")}, first)
	if !ok || !f.s.Publish(t.Context(), c) {
		t.Fatal("seed refused")
	}
	l := f.acquire(t, 2)
	current := testView(a, b)
	if _, err := l.Verify(t.Context(), input(2), current); err != nil {
		t.Fatal(err)
	}
	both := append(append([]DerivedItem{}, DerivedItem{Format: "test/v1", Exact: FrameExactInput(ExactField{Present: true, Data: []byte("caller-prefix")}), Values: ItemValues{Atom: AtomValue{Identity: []byte("caller")}, HasAtom: true}}), derivedFixtureItems()[1:]...)
	both = append(both[:1], DerivedItem{Format: "test/v1", Exact: FrameExactInput(ExactField{Present: true, Data: []byte("user")}, ExactField{Present: true, Data: []byte("bravo")}), Values: ItemValues{Leaf: LeafValue{Length: 5}, HasLeaf: true}})
	cand := stageDerivedVerified(t, f, l, 2, current, []DecodedItem{messageItem(0, "alpha"), messageItem(1, "bravo")}, both)
	l.Release()
	if !f.s.Publish(t.Context(), cand) {
		t.Fatal("shared publication refused")
	}
	next := f.acquire(t, 3)
	if got := len(next.entry.segs); got != 2 {
		t.Fatalf("shared chain depth=%d want 2 (share path)", got)
	}
	m := memoFor(t, next, 3)
	got, ok := m.ValuesFor(t.Context(), CurrentItemView{Index: 0, Format: first[0].Format, Exact: first[0].Exact})
	if !ok || string(got.Atom.Identity) != "atom-alpha" {
		t.Fatalf("base slot lost or misaligned across share: %+v %v", got, ok)
	}
	if _, ok := m.MatchItem(t.Context(), CurrentItemView{Index: 0, Format: "test/v1", Exact: both[0].Exact}); ok {
		t.Fatal("caller-supplied prefix replaced the verified base slot across share")
	}
	if _, ok := m.MatchItem(t.Context(), CurrentItemView{Index: 1, Format: both[1].Format, Exact: both[1].Exact}); !ok {
		t.Fatal("suffix slot lost across share")
	}
}

func TestDerived_FlattenKeepsEverySlotAligned(t *testing.T) {
	f := setup(t, nil, 4<<20, 64, time.Minute)
	f.start(t)
	raws := make([]string, 0, maxSegments+2)
	decoded := make([]DecodedItem, 0, maxSegments+2)
	derived := make([]DerivedItem, 0, maxSegments+2)
	appendItem := func(i int) {
		raws = append(raws, fmt.Sprintf(`{"role":"user","content":"m%02d"}`, i))
		decoded = append(decoded, messageItem(i, fmt.Sprintf("m%02d", i)))
		derived = append(derived, DerivedItem{
			Format: "test/v1",
			Exact:  FrameExactInput(ExactField{Present: true, Data: []byte(fmt.Sprintf("m%02d", i))}),
			Values: ItemValues{Atom: AtomValue{Identity: []byte(fmt.Sprintf("atom-%02d", i))}, HasAtom: true},
		})
	}
	appendItem(0)
	c, ok := f.s.StageDecodedWithDerived(t.Context(), input(1), testView(raws...), decoded, derived)
	if !ok || !f.s.Publish(t.Context(), c) {
		t.Fatal("seed refused")
	}
	// One append per turn grows the chain segment by segment until the
	// bound forces flattening on the next append.
	for i := 1; i <= maxSegments; i++ {
		appendItem(i)
		l := f.acquire(t, uint64(100+i))
		current := testView(raws...)
		if _, err := l.Verify(t.Context(), input(uint64(100+i)), current); err != nil {
			t.Fatal(err)
		}
		cand := stageDerivedVerified(t, f, l, uint64(100+i), current, decoded, derived)
		l.Release()
		if !f.s.Publish(t.Context(), cand) {
			t.Fatalf("append %d publication refused", i)
		}
	}
	next := f.acquire(t, 999)
	if got := len(next.entry.segs); got != 1 {
		t.Fatalf("flattened chain depth=%d want 1", got)
	}
	m := memoFor(t, next, 999)
	for i, d := range derived {
		got, ok := m.ValuesFor(t.Context(), CurrentItemView{Index: i, Format: d.Format, Exact: d.Exact})
		if !ok || string(got.Atom.Identity) != string(d.Values.Atom.Identity) {
			t.Fatalf("slot %d misaligned after flatten: %+v %v", i, got, ok)
		}
	}
	// Flattened slots are deep copies: scrubbing the source segments on
	// their drop must not corrupt the flattened entry (covered by the
	// intact matches above after base release each turn).
}

func TestDerived_SlabBackedEntryKeepsSlots(t *testing.T) {
	ledger := retainedLedger(t, 32<<20)
	f := setupRetained(t, 32<<20, 32<<20, ledger, 8, time.Minute)
	f.start(t)
	const a = `{"role":"user","content":"alpha"}`
	derived := derivedFixtureItems()[:1]
	c, ok := f.s.StageDecodedWithDerived(t.Context(), input(1), testView(a), []DecodedItem{messageItem(0, "alpha")}, derived)
	if !ok || !f.s.Publish(t.Context(), c) {
		t.Fatal("slab-backed decoded+derived staging refused")
	}
	l := f.acquire(t, 2)
	if _, err := l.Verify(t.Context(), input(2), testView(a)); err != nil {
		t.Fatalf("slab-backed verify: %v", err)
	}
	m := memoFor(t, l, 2)
	if _, ok := m.MatchItem(t.Context(), CurrentItemView{Index: 0, Format: derived[0].Format, Exact: derived[0].Exact}); !ok {
		t.Fatal("slab-backed memo missed")
	}
	l.Release()
	// Post-decode staging on a slab-bound store stays heap-backed with no
	// raw extent and still never verifies as raw history.
	seedDerived(t, f, 3, derivedFixtureItems())
	l2 := f.acquire(t, 4)
	if _, err := l2.Verify(t.Context(), input(4), testView(a)); err == nil {
		t.Fatal("post-decode slab-store entry verified raw history")
	}
}
