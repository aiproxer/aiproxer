package source

import (
	"context"
	"encoding/hex"
	"io"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

type fakeWatermarkSlot struct {
	frame []byte
	state []byte
	sum   [32]byte
}

type fakeWatermarkLookup struct {
	slots  map[int]fakeWatermarkSlot
	calls  []int
	closed bool
}

func newFakeWatermarkLookup(items []DerivedWatermarkItem) *fakeWatermarkLookup {
	slots := make(map[int]fakeWatermarkSlot, len(items))
	for i, item := range items {
		if item.HasWatermark {
			slots[i] = fakeWatermarkSlot{frame: item.Frame, state: item.State, sum: item.Sum}
		}
	}
	return &fakeWatermarkLookup{slots: slots}
}

func (f *fakeWatermarkLookup) WatermarkState(_ context.Context, index int, frame []byte) ([]byte, [32]byte, bool) {
	f.calls = append(f.calls, index)
	slot, ok := f.slots[index]
	if !ok || f.closed || string(slot.frame) != string(frame) {
		return nil, [32]byte{}, false
	}
	// Deliberately hand out the stored slice: Prepare must clone before
	// restoring so the staged bytes can never be corrupted through it.
	return slot.state, slot.sum, true
}

func (f *fakeWatermarkLookup) Close() error {
	f.closed = true
	return nil
}

func stagedWatermarkHistory(t *testing.T) (Prepared, *countedWatermarkBlob, aipapi.Call) {
	t.Helper()
	src := &countedWatermarkBlob{fixtureTextSpill: fixtureTextSpill(strings.Repeat("history ", 10000))}
	blob, err := aipapi.NewContentBlob(src)
	require.NoError(t, err)
	call := prepareCall(
		textItem("user", aipapi.RoleUser, "Decision: retain the fixture."),
		aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartFileRef, FileDataBlob: blob}}},
	)
	collect := NewWatermarkMemo(t.Context(), nil, true)
	first, err := Prepare(t.Context(), Input{Call: call, WatermarkMemo: collect})
	require.NoError(t, err)
	items := collect.DerivedItems()
	require.Len(t, items, 2)
	for i, item := range items {
		require.True(t, item.HasWatermark, "item %d must carry a midstate", i)
		h, ok := blobread.RestoreHashState(item.State)
		require.True(t, ok, "item %d state must restore", i)
		require.Equal(t, hex.EncodeToString(item.Sum[:]), hex.EncodeToString(h.Sum(nil)), "item %d recorded sum must match restored state", i)
		wantDigest, err := digestItems(call.Items[:i+1])
		require.NoError(t, err)
		require.Equal(t, wantDigest, hex.EncodeToString(item.Sum[:]), "item %d midstate must be the prefix digest state", i)
	}
	return first, src, call
}

func TestPrepareWatermarkMemoReuseParityAndSinglePrefixRead(t *testing.T) {
	ctx := t.Context()
	first, src, call := stagedWatermarkHistory(t)
	lookup := newFakeWatermarkLookup(stagedItems(t, first, call))

	call.Items = append(call.Items, textItem("new", aipapi.RoleUser, "Decision: add another fixture."))
	src.opens = 0
	memo := NewWatermarkMemo(ctx, lookup, true)
	got, err := Prepare(ctx, Input{Call: call, Existing: first.Envelope, WatermarkMemo: memo})
	require.NoError(t, err)
	opensMemo := src.opens

	want, err := Prepare(ctx, Input{Call: call, Existing: first.Envelope})
	require.NoError(t, err)
	require.Equal(t, want.HighWatermark, got.HighWatermark)
	require.Equal(t, want.Envelope.Canonical(), got.Envelope.Canonical())
	require.Equal(t, want.NewEntries, got.NewEntries)
	require.Len(t, got.NewEntries, 1)
	// The large prefix item is framed once for exact proof instead of the
	// cold two-pass hash (buffer pass + streaming pass).
	require.Equal(t, 1, opensMemo, "memo path must not rehash the large prefix item")
	require.Equal(t, []int{0, 1}, lookup.calls, "every prefix item must be exact-matched")

	// Collection chains: the memo turn stages a midstate for the new item
	// whose sum is the new persisted digest, so a third turn can resume.
	collected := memo.DerivedItems()
	require.Len(t, collected, 3)
	for i, item := range collected {
		require.True(t, item.HasWatermark, "collected item %d", i)
	}
	require.Equal(t, got.HighWatermark.Digest, hex.EncodeToString(collected[2].Sum[:]))

	call.Items = append(call.Items, textItem("newer", aipapi.RoleUser, "Decision: add yet another fixture."))
	src.opens = 0
	lookup3 := newFakeWatermarkLookup(collected)
	got3, err := Prepare(ctx, Input{Call: call, Existing: got.Envelope, WatermarkMemo: NewWatermarkMemo(ctx, lookup3, false)})
	require.NoError(t, err)
	require.Equal(t, 1, src.opens)
	want3, err := Prepare(ctx, Input{Call: call, Existing: got.Envelope})
	require.NoError(t, err)
	require.Equal(t, want3.HighWatermark, got3.HighWatermark)
	require.Equal(t, []int{0, 1, 2}, lookup3.calls)
}

func stagedItems(t *testing.T, first Prepared, call aipapi.Call) []DerivedWatermarkItem {
	t.Helper()
	collect := NewWatermarkMemo(t.Context(), nil, true)
	got, err := Prepare(t.Context(), Input{Call: call, WatermarkMemo: collect})
	require.NoError(t, err)
	require.Equal(t, first.HighWatermark, got.HighWatermark)
	return collect.DerivedItems()
}

func TestPrepareWatermarkMemoPrefixMutationFallsBack(t *testing.T) {
	ctx := t.Context()
	first, _, call := stagedWatermarkHistory(t)
	lookup := newFakeWatermarkLookup(stagedItems(t, first, call))

	call.Items[0] = textItem("user", aipapi.RoleUser, "Decision: changed fixture.")
	call.Items = append(call.Items, textItem("new", aipapi.RoleUser, "Decision: add another fixture."))
	got, err := Prepare(ctx, Input{Call: call, Existing: first.Envelope, WatermarkMemo: NewWatermarkMemo(ctx, lookup, false)})
	require.NoError(t, err)
	want, err := Prepare(ctx, Input{Call: call, Existing: first.Envelope})
	require.NoError(t, err)
	require.Equal(t, want.HighWatermark, got.HighWatermark)
	require.Equal(t, want.Envelope.Canonical(), got.Envelope.Canonical())
	require.Equal(t, want.NewEntries, got.NewEntries)
	require.NotEqual(t, first.HighWatermark.Digest, got.HighWatermark.Digest)
}

func TestPrepareWatermarkMemoBranchMismatchFallsBack(t *testing.T) {
	ctx := t.Context()
	first, _, call := stagedWatermarkHistory(t)
	lookup := newFakeWatermarkLookup(stagedItems(t, first, call))

	otherCall := prepareCall(
		textItem("user", aipapi.RoleUser, "Decision: retain the fixture."),
		textItem("other", aipapi.RoleAssistant, "I will make a plan and inspect the options."),
	)
	other, err := Prepare(ctx, Input{Call: otherCall})
	require.NoError(t, err)
	require.Equal(t, 2, other.HighWatermark.ItemCount)
	require.NotEqual(t, first.HighWatermark.Digest, other.HighWatermark.Digest)

	call.Items = append(call.Items, textItem("new", aipapi.RoleUser, "Decision: add another fixture."))
	in := Input{Call: call, Existing: first.Envelope, Previous: other.HighWatermark}
	got, err := Prepare(ctx, Input{Call: call, Existing: first.Envelope, Previous: other.HighWatermark, WatermarkMemo: NewWatermarkMemo(ctx, lookup, false)})
	require.NoError(t, err)
	want, err := Prepare(ctx, in)
	require.NoError(t, err)
	// Persisted watermark is the authority: even though every frame matches
	// the staged slots, a prefix sum that is not the persisted branch sum
	// must not resume. Result and entry freshness equal the cold path.
	require.Equal(t, want.HighWatermark, got.HighWatermark)
	require.Equal(t, want.NewEntries, got.NewEntries)
	require.Equal(t, want.Envelope.Canonical(), got.Envelope.Canonical())
	require.Equal(t, []int{0, 1}, lookup.calls)
}

func TestPrepareWatermarkMemoCorruptStateFallsBack(t *testing.T) {
	ctx := t.Context()
	first, _, call := stagedWatermarkHistory(t)
	base := newFakeWatermarkLookup(stagedItems(t, first, call))

	for name, corrupt := range map[string]func(*fakeWatermarkLookup){
		"state": func(f *fakeWatermarkLookup) {
			slot := f.slots[1]
			slot.state = append([]byte(nil), slot.state...)
			slot.state[0] ^= 0xff
			f.slots[1] = slot
		},
		"sum": func(f *fakeWatermarkLookup) {
			slot := f.slots[1]
			slot.sum[0] ^= 0xff
			f.slots[1] = slot
		},
	} {
		t.Run(name, func(t *testing.T) {
			lookup := &fakeWatermarkLookup{slots: make(map[int]fakeWatermarkSlot, len(base.slots))}
			for i, slot := range base.slots {
				lookup.slots[i] = slot
			}
			corrupt(lookup)
			call.Items = append(call.Items, textItem("new", aipapi.RoleUser, "Decision: add another fixture."))
			got, err := Prepare(ctx, Input{Call: call, Existing: first.Envelope, WatermarkMemo: NewWatermarkMemo(ctx, lookup, false)})
			require.NoError(t, err)
			want, err := Prepare(ctx, Input{Call: call, Existing: first.Envelope})
			require.NoError(t, err)
			require.Equal(t, want.HighWatermark, got.HighWatermark)
			require.Equal(t, want.NewEntries, got.NewEntries)
			require.Len(t, got.NewEntries, 1, "corrupt midstate must fall back to prefix verification, not full rebuild")
			call.Items = call.Items[:len(call.Items)-1]
		})
	}
}

func TestPrepareWatermarkMemoSuffixCallbackMutationRechecked(t *testing.T) {
	ctx := t.Context()
	call := prepareCall(textItem("first", aipapi.RoleUser, "Decision: first fixture."))
	collect := NewWatermarkMemo(ctx, nil, true)
	first, err := Prepare(ctx, Input{Call: call, WatermarkMemo: collect})
	require.NoError(t, err)
	lookup := newFakeWatermarkLookup(collect.DerivedItems())

	call.Items = append(call.Items, call.Items[0])
	call.Items[1].ID = "second"
	got, err := Prepare(ctx, Input{Call: call, Existing: first.Envelope, WatermarkMemo: NewWatermarkMemo(ctx, lookup, false), Recognizer: CarrierRecognizerFunc(func(item aipapi.Item) (StructuredCarrier, bool) {
		item.Content[0].Text = "Decision: changed fixture."
		return StructuredCarrier{}, false
	})})
	require.NoError(t, err)
	require.Equal(t, []int{0}, lookup.calls, "memo path must be entered before the suffix callback runs")
	want, err := Prepare(ctx, Input{Call: call})
	require.NoError(t, err)
	require.Equal(t, want.HighWatermark, got.HighWatermark)
	require.NotEqual(t, first.HighWatermark.Digest, got.HighWatermark.Digest)
}

func TestPrepareWatermarkMemoCloneIsolationAndClose(t *testing.T) {
	ctx := t.Context()
	first, _, call := stagedWatermarkHistory(t)
	lookup := newFakeWatermarkLookup(stagedItems(t, first, call))
	before := make(map[int][]byte, len(lookup.slots))
	for i, slot := range lookup.slots {
		before[i] = append([]byte(nil), slot.state...)
	}

	call.Items = append(call.Items, textItem("new", aipapi.RoleUser, "Decision: add another fixture."))
	for run := 0; run < 2; run++ {
		got, err := Prepare(ctx, Input{Call: call, Existing: first.Envelope, WatermarkMemo: NewWatermarkMemo(ctx, lookup, false)})
		require.NoError(t, err)
		want, err := Prepare(ctx, Input{Call: call, Existing: first.Envelope})
		require.NoError(t, err)
		require.Equal(t, want.HighWatermark, got.HighWatermark, "run %d must reuse the same uncorrupted midstate", run)
	}
	for i, slot := range lookup.slots {
		require.Equal(t, before[i], slot.state, "Prepare must never mutate stored midstate bytes at %d", i)
	}

	memo := NewWatermarkMemo(ctx, lookup, false)
	memo.Close()
	require.True(t, lookup.closed)
	callsBefore := len(lookup.calls)
	got, err := Prepare(ctx, Input{Call: call, Existing: first.Envelope, WatermarkMemo: memo})
	require.NoError(t, err)
	want, err := Prepare(ctx, Input{Call: call, Existing: first.Envelope})
	require.NoError(t, err)
	require.Equal(t, want.HighWatermark, got.HighWatermark)
	require.Equal(t, callsBefore, len(lookup.calls), "closed memo must not consult the lookup")
}

var _ io.Closer = (*fakeWatermarkLookup)(nil)
