package compactiondetect

import (
	"context"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/compactionfacts"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/compaction"
	"github.com/stretchr/testify/require"
)

type memoTurnView interface {
	PreviewRequest(compaction.PreservationMeta, aipapi.Call) RequestPreview
	RequestOpened(compaction.PreservationMeta, aipapi.Call) []compaction.Event
	PreviewResponse(compaction.PreservationMeta, aipapi.Event) ResponsePreview
	ResponseReleased(compaction.PreservationMeta, aipapi.Event) []compaction.Event
	CompactionMemoFormat() string
	RequestOpenedWithMemo(compaction.PreservationMeta, aipapi.Call, *compactionfacts.ItemMemo) []compaction.Event
}

type stagedMemoLookup struct {
	byFrame map[string]compactionfacts.MemoFacts
	poison  map[int]compactionfacts.MemoFacts
	calls   int
}

func (l *stagedMemoLookup) CompactionItem(_ context.Context, index int, frame []byte) (compactionfacts.MemoFacts, bool) {
	l.calls++
	if facts, ok := l.poison[index]; ok {
		return facts, true
	}
	facts, ok := l.byFrame[string(frame)]
	return facts, ok
}

func memoTestMeta(trace string) compaction.PreservationMeta {
	return compaction.PreservationMeta{
		TraceID: trace, ALegID: "leg-memo", BLegID: "bleg-1", AttemptSeq: 1, SessionID: "session-1",
	}
}

func memoTestDetector() *Detector {
	at := time.Unix(1700000000, 0)
	return New(Config{Now: func() time.Time { return at }})
}

func memoView(t *testing.T, d *Detector, aLegID string, active bool) (memoTurnView, memoTurnView) {
	t.Helper()
	view := d.ForTurn(aLegID, active)
	require.NotNil(t, view)
	mv, ok := view.(memoTurnView)
	require.True(t, ok, "turn view must expose the detector and compaction memo capabilities")
	return mv, mv
}

func collectMemoLookup(t *testing.T, call aipapi.Call, format string) (*stagedMemoLookup, []compactionfacts.DerivedCompactionItem) {
	t.Helper()
	collect := compactionfacts.NewItemMemo(context.Background(), nil, format, true)
	_, err := compactionfacts.ReadDetectorFactsWithMemo(call, collect)
	require.NoError(t, err)
	items := collect.DerivedItems()
	lookup := &stagedMemoLookup{byFrame: make(map[string]compactionfacts.MemoFacts)}
	for _, item := range items {
		require.True(t, item.HasFacts)
		lookup.byFrame[string(item.Frame)] = item.Facts
	}
	return lookup, items
}

func poisonCodexLookup(base *stagedMemoLookup, items []compactionfacts.DerivedCompactionItem) *stagedMemoLookup {
	bit, _ := compactionfacts.StartMarkerBit(compactionfacts.MarkerCodexCheckpoint)
	poisoned := items[0].Facts
	poisoned.StartMarkerMask |= bit
	return &stagedMemoLookup{byFrame: base.byFrame, poison: map[int]compactionfacts.MemoFacts{0: poisoned}}
}

// TestTurnMemoOpenMatchesColdTransaction proves observer-only memo opens
// (collect path and staged-hit path) produce byte-identical previews,
// events, and release observations to the cold turn transaction.
func TestTurnMemoOpenMatchesColdTransaction(t *testing.T) {
	ordinary := itemCall("ordinary turn history")
	marker := itemCall("CONTEXT CHECKPOINT COMPACTION\ncompact now")
	releaseEv := aipapi.Event{Kind: aipapi.EventItem, Item: &aipapi.Item{Kind: aipapi.ItemKindCompaction, Status: aipapi.ItemStatusCompleted}}

	run := func(t *testing.T, useMemo bool, staged *stagedMemoLookup) []compaction.Event {
		t.Helper()
		d := memoTestDetector()
		view, mv := memoView(t, d, "leg-memo", true)
		var events []compaction.Event
		open := func(meta compaction.PreservationMeta, call aipapi.Call) []compaction.Event {
			if !useMemo {
				return view.RequestOpened(meta, call)
			}
			var memo *compactionfacts.ItemMemo
			if staged != nil {
				memo = compactionfacts.NewItemMemo(context.Background(), staged, mv.CompactionMemoFormat(), false)
			} else {
				memo = compactionfacts.NewItemMemo(context.Background(), nil, mv.CompactionMemoFormat(), true)
			}
			return mv.RequestOpenedWithMemo(meta, call, memo)
		}
		events = append(events, open(memoTestMeta("trace-1"), ordinary)...)
		events = append(events, open(memoTestMeta("trace-2"), marker)...)
		events = append(events, view.ResponseReleased(memoTestMeta("trace-2"), releaseEv)...)
		return events
	}

	cold := run(t, false, nil)
	require.Len(t, cold, 2, "cold sequence: started then completed")
	require.Equal(t, cold, run(t, true, nil), "collect-path memo open must match cold")

	stageDet := memoTestDetector()
	_, stageView := memoView(t, stageDet, "leg-memo", true)
	staged, _ := collectMemoLookup(t, marker, stageView.CompactionMemoFormat())
	got := run(t, true, staged)
	require.Equal(t, cold, got, "staged-hit memo open must match cold")
	require.Positive(t, staged.calls, "staged lookup must be consulted")
}

// TestTurnMemoHitSuppliesFactsToTransaction proves a staged poisoned mask
// reaches the current detector transaction (a started event the cold
// ordinary call never emits), while aggregates still come from the current
// call's per-item facts.
func TestTurnMemoHitSuppliesFactsToTransaction(t *testing.T) {
	ordinary := itemCall("ordinary turn history")
	d := memoTestDetector()
	_, mv := memoView(t, d, "leg-memo", true)
	base, items := collectMemoLookup(t, ordinary, mv.CompactionMemoFormat())
	staged := poisonCodexLookup(base, items)
	memo := compactionfacts.NewItemMemo(context.Background(), staged, mv.CompactionMemoFormat(), false)
	events := mv.RequestOpenedWithMemo(memoTestMeta("trace-1"), ordinary, memo)
	require.Len(t, events, 1)
	require.Equal(t, compaction.PhaseStarted, events[0].Phase)
	require.Equal(t, compactionfacts.RuleCodexLocalCheckpoint, string(events[0].RuleID))
	require.Positive(t, staged.calls)
}

// TestTurnMemoEpochIsolation proves disabled-to-enabled observation epochs
// are never crossed by staged facts: a detached turn view and a fresh
// post-gap epoch both refuse a memo built under the prior epoch (zero
// lookups, cold events), while a memo rebuilt under the current epoch hits.
func TestTurnMemoEpochIsolation(t *testing.T) {
	ordinary := itemCall("ordinary turn history")
	d := memoTestDetector()
	_, mv1 := memoView(t, d, "leg-memo", true)
	format1 := mv1.CompactionMemoFormat()
	require.NotEmpty(t, format1)
	base, items := collectMemoLookup(t, ordinary, format1)
	staged := poisonCodexLookup(base, items)
	memoEpoch1 := compactionfacts.NewItemMemo(context.Background(), staged, format1, false)

	// Same epoch: the poisoned staged mask is consumed.
	events := mv1.RequestOpenedWithMemo(memoTestMeta("trace-1"), ordinary, memoEpoch1)
	require.Len(t, events, 1, "same-epoch memo hit must reach the transaction")
	callsAfterHit := staged.calls
	require.Positive(t, callsAfterHit)

	// Policy gap: the epoch detaches; the stale view refuses the memo.
	require.Nil(t, d.ForTurn("leg-memo", false))
	require.Empty(t, mv1.CompactionMemoFormat(), "detached epoch must not offer a memo format")
	events = mv1.RequestOpenedWithMemo(memoTestMeta("trace-2"), ordinary, memoEpoch1)
	require.Empty(t, events, "detached epoch must fall back to cold facts")
	require.Equal(t, callsAfterHit, staged.calls, "detached epoch must not consult the lookup at all")

	// Re-enabled epoch: fresh format; the prior epoch's memo is refused.
	_, mv2 := memoView(t, d, "leg-memo", true)
	require.NotEqual(t, format1, mv2.CompactionMemoFormat(), "re-enabled turn must mint a fresh epoch")
	events = mv2.RequestOpenedWithMemo(memoTestMeta("trace-3"), ordinary, memoEpoch1)
	require.Empty(t, events, "cross-epoch memo must not be consumed")
	require.Equal(t, callsAfterHit, staged.calls, "cross-epoch memo must not consult the lookup at all")

	// A memo rebuilt under the current epoch hits again.
	memoEpoch2 := compactionfacts.NewItemMemo(context.Background(), staged, mv2.CompactionMemoFormat(), false)
	events = mv2.RequestOpenedWithMemo(memoTestMeta("trace-4"), ordinary, memoEpoch2)
	require.Len(t, events, 1, "current-epoch memo must hit")
	require.Greater(t, staged.calls, callsAfterHit)
}

// TestTurnMemoHistoryFreshAfterGap proves the detector transaction history
// itself never crosses the gap: with the gap, the post-gap sequence equals
// a fresh detector's sequence, while the same sequence without the gap
// heuristically completes against pre-gap history.
func TestTurnMemoHistoryFreshAfterGap(t *testing.T) {
	big := itemCall(bigText(40000), "tail-one", "tail-two")
	reduced := itemCall(bigText(6000), "tail-one", "tail-two")

	// Control: without a gap the reduced turn heuristically completes.
	control := memoTestDetector()
	cView, _ := memoView(t, control, "leg-memo", true)
	_ = cView.RequestOpened(memoTestMeta("trace-1"), big)
	controlEvents := cView.RequestOpened(memoTestMeta("trace-2"), reduced)
	require.Len(t, controlEvents, 1, "control sequence must heuristically complete")
	require.Equal(t, compaction.EvidenceHistoryHeuristic, controlEvents[0].Evidence)

	// With a disabled-to-enabled gap the same reduced turn is cold: it
	// equals a fresh detector opening the reduced call first.
	gapped := memoTestDetector()
	gView, _ := memoView(t, gapped, "leg-memo", true)
	_ = gView.RequestOpened(memoTestMeta("trace-1"), big)
	require.Nil(t, gapped.ForTurn("leg-memo", false))
	gView2, _ := memoView(t, gapped, "leg-memo", true)
	gappedEvents := gView2.RequestOpened(memoTestMeta("trace-2"), reduced)

	fresh := memoTestDetector()
	fView, _ := memoView(t, fresh, "leg-memo", true)
	freshEvents := fView.RequestOpened(memoTestMeta("trace-2"), reduced)
	require.Equal(t, freshEvents, gappedEvents, "post-gap turn must observe against a fresh epoch")
	require.Empty(t, gappedEvents)
}

// TestTurnMemoNilAndMismatchedMemoCold proves nil memos and memos built
// under a foreign format take the ordinary cold path with identical events.
func TestTurnMemoNilAndMismatchedMemoCold(t *testing.T) {
	marker := itemCall("CONTEXT CHECKPOINT COMPACTION")

	coldDet := memoTestDetector()
	coldView, _ := memoView(t, coldDet, "leg-memo", true)
	want := coldView.RequestOpened(memoTestMeta("trace-1"), marker)

	for name, makeMemo := range map[string]func(mv memoTurnView) *compactionfacts.ItemMemo{
		"nil": func(mv memoTurnView) *compactionfacts.ItemMemo { return nil },
		"foreign": func(mv memoTurnView) *compactionfacts.ItemMemo {
			return compactionfacts.NewItemMemo(context.Background(), nil, "compactionfacts/item/v1@999", false)
		},
		"collect-only": func(mv memoTurnView) *compactionfacts.ItemMemo {
			return compactionfacts.NewItemMemo(context.Background(), nil, mv.CompactionMemoFormat(), true)
		},
	} {
		t.Run(name, func(t *testing.T) {
			d := memoTestDetector()
			_, mv := memoView(t, d, "leg-memo", true)
			got := mv.RequestOpenedWithMemo(memoTestMeta("trace-1"), marker, makeMemo(mv))
			require.Equal(t, want, got)
		})
	}
}
