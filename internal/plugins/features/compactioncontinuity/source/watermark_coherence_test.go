package source

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/jsonshape"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

// storedWatermarkLookup binds a real prefixreuse RequestMemo to the
// watermark lookup seam, mirroring the runtime adapter.
type storedWatermarkLookup struct {
	memo *prefixreuse.RequestMemo
}

func (l storedWatermarkLookup) WatermarkState(ctx context.Context, index int, frame []byte) ([]byte, [32]byte, bool) {
	v, ok := l.memo.ValuesFor(ctx, prefixreuse.CurrentItemView{Index: index, Format: WatermarkMemoFormat, Exact: frame})
	return v.Watermark.State, v.Watermark.Sum, ok && v.HasWatermark
}

func collectWatermarkItems(t *testing.T, call aipapi.Call) []DerivedWatermarkItem {
	t.Helper()
	memo := NewWatermarkMemo(t.Context(), nil, true)
	_, err := Prepare(t.Context(), Input{Call: call, WatermarkMemo: memo})
	require.NoError(t, err)
	items := memo.DerivedItems()
	require.NotEmpty(t, items)
	return items
}

// toWatermarkDerivedItems mirrors the plugin harvest conversion: items
// without a derivable midstate keep their position as an empty slot.
func toWatermarkDerivedItems(items []DerivedWatermarkItem) []prefixreuse.DerivedItem {
	out := make([]prefixreuse.DerivedItem, len(items))
	for i, item := range items {
		if !item.HasWatermark {
			continue
		}
		out[i] = prefixreuse.DerivedItem{
			Format: WatermarkMemoFormat, Exact: item.Frame,
			Values: prefixreuse.ItemValues{
				Watermark: prefixreuse.WatermarkValue{State: item.State, Sum: item.Sum}, HasWatermark: true,
			},
		}
	}
	return out
}

func newWatermarkCoherenceStore(t *testing.T) (*prefixreuse.Store, prefixreuse.RequestID) {
	t.Helper()
	ctx := t.Context()
	budget, err := prefixreuse.NewBudget(1<<20, 8)
	require.NoError(t, err)
	scope := prefixreuse.Scope{Key: "reviewer-scope", ALegID: "reviewer-leg"}
	deadline := time.Now().Add(time.Hour)
	request := prefixreuse.RequestID{1}
	store, err := prefixreuse.NewStore(budget, prefixreuse.Config{Generation: 1, Bytes: 1 << 20, Entries: 8, IdleTTL: time.Minute},
		func(context.Context, prefixreuse.ProbeInput) (prefixreuse.ScopeProof, bool) {
			return prefixreuse.ScopeProof{Request: request, Generation: 1, Scope: scope, Deadline: deadline}, true
		},
		func(_ context.Context, b prefixreuse.CandidateBinding) (prefixreuse.TurnReceipt, bool) {
			return prefixreuse.TurnReceipt{Binding: b, Scope: scope, Deadline: deadline}, true
		},
		func(context.Context, prefixreuse.Scope) bool { return true },
	)
	require.NoError(t, err)
	require.True(t, store.Start(ctx))
	t.Cleanup(store.Close)
	return store, request
}

func stageSyntheticDecoded(t *testing.T, store *prefixreuse.Store, request prefixreuse.RequestID) *prefixreuse.Candidate {
	t.Helper()
	ctx := t.Context()
	raw := `{"role":"user","content":"synthetic"}`
	cand, ok := store.StageDecoded(ctx, prefixreuse.ProbeInput{Request: request},
		prefixreuse.HistoryView{Source: strings.NewReader(raw), Size: int64(len(raw)), Spans: []jsonshape.Span{{Length: int64(len(raw))}}, Present: true},
		[]prefixreuse.DecodedItem{{SourceIndex: 0, Outcome: prefixreuse.DecodedMessage, Message: aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("synthetic")}}}},
	)
	require.True(t, ok)
	return cand
}

// publishAttachedWatermark attaches every set to one staged candidate,
// publishes it through the real store, acquires a lease, and returns the
// lookup bound to the real request memo.
func publishAttachedWatermark(t *testing.T, sets ...[]prefixreuse.DerivedItem) WatermarkMemoLookup {
	t.Helper()
	ctx := t.Context()
	store, request := newWatermarkCoherenceStore(t)
	cand := stageSyntheticDecoded(t, store, request)
	for _, set := range sets {
		require.True(t, cand.AttachDerived(ctx, set), "watermark attach refused")
	}
	require.True(t, store.Publish(ctx, cand))
	lease, ok := store.Acquire(ctx, prefixreuse.ProbeInput{Request: request})
	require.True(t, ok)
	t.Cleanup(lease.Release)
	memo, ok := lease.RequestMemo(ctx, prefixreuse.ProbeInput{Request: request})
	require.True(t, ok)
	t.Cleanup(memo.Close)
	return storedWatermarkLookup{memo: memo}
}

// publishStagedWatermarkSets stages one derived-only candidate through
// StageDerived (segment slots, no AttachDerived merge) and publishes it.
func publishStagedWatermarkSets(t *testing.T, items []prefixreuse.DerivedItem) WatermarkMemoLookup {
	t.Helper()
	ctx := t.Context()
	store, request := newWatermarkCoherenceStore(t)
	cand, ok := store.StageDerived(ctx, prefixreuse.ProbeInput{Request: request}, items)
	require.True(t, ok)
	require.True(t, store.Publish(ctx, cand))
	lease, ok := store.Acquire(ctx, prefixreuse.ProbeInput{Request: request})
	require.True(t, ok)
	t.Cleanup(lease.Release)
	memo, ok := lease.RequestMemo(ctx, prefixreuse.ProbeInput{Request: request})
	require.True(t, ok)
	t.Cleanup(memo.Close)
	return storedWatermarkLookup{memo: memo}
}

func requirePrepareParityWithLookup(t *testing.T, current aipapi.Call, existing Prepared, lookup WatermarkMemoLookup) {
	t.Helper()
	ctx := t.Context()
	got, err := Prepare(ctx, Input{Call: current, Existing: existing.Envelope, WatermarkMemo: NewWatermarkMemo(ctx, lookup, false)})
	require.NoError(t, err)
	want, err := Prepare(ctx, Input{Call: current, Existing: existing.Envelope})
	require.NoError(t, err)
	require.Equal(t, want.HighWatermark, got.HighWatermark,
		"memoized watermark must equal the cold recomputation (incoherent slots must cold-fallback)")
	require.Equal(t, want.Envelope.Canonical(), got.Envelope.Canonical())
	require.Equal(t, want.NewEntries, got.NewEntries)
}

func watermarkCoherenceCalls() (oldCall, newCall, mixedCall aipapi.Call) {
	oldCall = prepareCall(
		textItem("a", aipapi.RoleUser, "Decision: retain OLD fixture."),
		textItem("b", aipapi.RoleUser, "Decision: stable tail."),
	)
	newCall = prepareCall(textItem("a", aipapi.RoleUser, "Decision: retain NEW fixture."))
	mixedCall = prepareCall(newCall.Items[0], oldCall.Items[1])
	return oldCall, newCall, mixedCall
}

// Slice-review F2 counterexample through the real store: collect a longer
// [OLD,TAIL] trajectory, then a shorter [NEW] trajectory, attach both sets
// to one candidate and publish. Prepare for [NEW,TAIL] against the OLD
// persisted envelope must cold-fallback to the cold digest, never resume
// the stale trailing state that still describes [OLD,TAIL].
func TestPrepareWatermarkMemo_MixedTrajectoriesFallBackCold(t *testing.T) {
	ctx := t.Context()
	oldCall, newCall, mixedCall := watermarkCoherenceCalls()
	first, err := Prepare(ctx, Input{Call: oldCall})
	require.NoError(t, err)
	lookup := publishAttachedWatermark(t,
		toWatermarkDerivedItems(collectWatermarkItems(t, oldCall)),
		toWatermarkDerivedItems(collectWatermarkItems(t, newCall)),
	)
	requirePrepareParityWithLookup(t, mixedCall, first, lookup)
}

// A hole in the attached watermark set (one item without a derivable
// midstate) must miss for the whole prefix even when the surrounding slots
// are individually valid.
func TestPrepareWatermarkMemo_HoleInSetFallsBackCold(t *testing.T) {
	oldCall, _, mixedCall := watermarkCoherenceCalls()
	_ = mixedCall
	first, err := Prepare(t.Context(), Input{Call: oldCall})
	require.NoError(t, err)
	items := collectWatermarkItems(t, oldCall)
	require.Len(t, items, 2)
	items[0].HasWatermark = false
	items[0].State = nil
	lookup := publishAttachedWatermark(t, toWatermarkDerivedItems(items))
	requirePrepareParityWithLookup(t, oldCall, first, lookup)
}

// Multiple-set attach where the later set is a complete coherent
// replacement trajectory keeps exact parity (resume or cold, the digest
// must be the cold one), and a shorter valid replacement prefix still
// resumes correctly against its own persisted envelope.
func TestPrepareWatermarkMemo_MultiSetReplacementParity(t *testing.T) {
	ctx := t.Context()
	oldCall, newCall, mixedCall := watermarkCoherenceCalls()
	first, err := Prepare(ctx, Input{Call: oldCall})
	require.NoError(t, err)
	newEnvelope, err := Prepare(ctx, Input{Call: mixedCall})
	require.NoError(t, err)

	lookup := publishAttachedWatermark(t,
		toWatermarkDerivedItems(collectWatermarkItems(t, oldCall)),
		toWatermarkDerivedItems(collectWatermarkItems(t, mixedCall)),
	)
	requirePrepareParityWithLookup(t, mixedCall, newEnvelope, lookup)

	// Shorter-coherent: attaching [NEW] after [OLD,TAIL] leaves a valid
	// one-item prefix for a [NEW] current call under its own envelope.
	lookup = publishAttachedWatermark(t,
		toWatermarkDerivedItems(collectWatermarkItems(t, oldCall)),
		toWatermarkDerivedItems(collectWatermarkItems(t, newCall)),
	)
	newFirst, err := Prepare(ctx, Input{Call: newCall})
	require.NoError(t, err)
	requirePrepareParityWithLookup(t, newCall, newFirst, lookup)
	_ = first
}

// Cumulative linkage is verified at lookup time, independent of how the
// slots were stored: a single derived set whose slot 1 state describes
// [OLD,TAIL] while its frame matches TAIL after NEW must miss, because
// slot 0's state fed with the TAIL frame does not produce slot 1's state.
func TestPrepareWatermarkMemo_IncoherentSingleSetFallsBackCold(t *testing.T) {
	ctx := t.Context()
	oldCall, newCall, mixedCall := watermarkCoherenceCalls()
	first, err := Prepare(ctx, Input{Call: oldCall})
	require.NoError(t, err)
	oldItems := collectWatermarkItems(t, oldCall)
	newItems := collectWatermarkItems(t, newCall)
	mixed := []prefixreuse.DerivedItem{
		toWatermarkDerivedItems(newItems)[0],
		toWatermarkDerivedItems(oldItems)[1],
	}
	lookup := publishStagedWatermarkSets(t, mixed)
	requirePrepareParityWithLookup(t, mixedCall, first, lookup)
}
