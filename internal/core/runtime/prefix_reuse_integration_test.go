package runtime

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/core/metering/checkpoint"
	"github.com/aiproxer/aiproxer/internal/jsonshape"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

// integrationDecodedView builds the one-item decoded staging view frontendpipe
// would stage for prefixCall's single user message.
func integrationDecodedView() (prefixreuse.HistoryView, []prefixreuse.DecodedItem) {
	raw := `[{"role":"user","content":"synthetic"}]`
	item := `{"role":"user","content":"synthetic"}`
	view := prefixreuse.HistoryView{
		Source:  strings.NewReader(raw),
		Size:    int64(len(raw)),
		Spans:   []jsonshape.Span{{Offset: 1, Length: int64(len(item))}},
		Present: true,
	}
	items := []prefixreuse.DecodedItem{{
		SourceIndex: 0, Outcome: prefixreuse.DecodedMessage,
		Message: aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("synthetic")}},
	}}
	return view, items
}

// attachHarvested mimics frontendpipe.publish: attach every harvested
// collector set to the one decoded candidate, then publish it.
func attachHarvested(ctx context.Context, t *testing.T, store *prefixreuse.Store, cand *prefixreuse.Candidate, sets [][]prefixreuse.DerivedItem) {
	t.Helper()
	for _, set := range sets {
		require.True(t, cand.AttachDerived(ctx, set), "attach of harvested derived set refused")
	}
	require.True(t, store.Publish(ctx, cand), "unified publication refused")
}

func findDerivedSet(sets [][]prefixreuse.DerivedItem, format string) []prefixreuse.DerivedItem {
	for _, set := range sets {
		for _, item := range set {
			if item.Format == format {
				return set
			}
		}
	}
	return nil
}

// Turn 1 computes projection atoms and metering leaves at the real consumer
// invocation points; the unified publish must attach exactly those values to
// the decoded candidate so turn 2 hits them with no test-only staging. If
// production collection or attachment is disconnected, the harvest is empty
// or turn 2 misses and this test fails.
func TestPrefixReuse_ProductionDerivedHitsUnifiedPublish(t *testing.T) {
	for _, tc := range []struct{ name, frontend, operation string }{
		{name: "legacy", frontend: "legacy-instance", operation: "chat.completions"},
		{name: "responses", frontend: "responses-instance", operation: "responses.create"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPrefixFixture(t, time.Minute, 2*time.Minute)
			store, bind := leafMemoStoreFor(t, f)

			unrelated, err := conversationprojection.MessageIdentityOf(aipapi.Message{
				Role:  aipapi.RoleUser,
				Parts: []aipapi.Part{aipapi.TextPart("unrelated-tag-content")},
			})
			require.NoError(t, err)
			snap := conversationprojection.Snapshot{
				StateRevision: 1,
				NeverBackend:  []conversationprojection.Tag{{Identity: unrelated}},
			}
			f.e.ConversationViewReader = identityMemoSnapReader{snap: snap}

			ctx1, probe1, ok := bind(f.ctx, tc.frontend, tc.operation, f.session, prefixReferenceSelector)
			require.True(t, ok, "bind refused")
			stream, err := f.e.Execute(ctx1, prefixCall(f.session, prefixReferenceSelector))
			require.NoError(t, err)
			_, err = aipapi.Collect(ctx1, stream)
			require.NoError(t, err)
			// The production authorized-freeze entry point (the prefix
			// fixture runs no counter service, so the open-attempt freeze
			// is invoked at its real entry rather than through billing).
			if _, err := f.e.freezeBillableWithLeafMemo(ctx1, *prefixCall(f.session, prefixReferenceSelector)); err != nil {
				t.Fatal(err)
			}
			// Item-authority freeze: the ordered-region sum is consumed only
			// for item calls, so its leaves are harvested here.
			if _, err := f.e.freezeBillableWithLeafMemo(ctx1, leafOrderedCall(f.session)); err != nil {
				t.Fatal(err)
			}

			src, ok := prefixreuse.DerivedItemsFromContext(ctx1)
			require.True(t, ok, "bound context must carry the production derived source")
			sets := src.DerivedItemSets()
			require.NotEmpty(t, sets, "production collectors harvested nothing on turn 1")
			atomSet := findDerivedSet(sets, conversationprojection.AtomMemoFormat)
			require.NotEmpty(t, atomSet, "no atom collector set harvested")
			billableSet := findDerivedSet(sets, checkpoint.BillableLeafMemoFormat)
			require.NotEmpty(t, billableSet, "no billable leaf collector set harvested")
			orderedSet := findDerivedSet(sets, diag.OrderedLeafMemoFormat)
			require.NotEmpty(t, orderedSet, "no ordered leaf collector set harvested")

			view, decodedItems := integrationDecodedView()
			cand, ok := store.StageDecoded(ctx1, probe1, view, decodedItems)
			require.True(t, ok, "decoded staging refused")
			attachHarvested(ctx1, t, store, cand, sets)

			// Turn 2: the production memos must hit the attached values.
			ctx2, _, ok := bind(f.ctx, tc.frontend, tc.operation, f.session, prefixReferenceSelector)
			require.True(t, ok, "bind2 refused")
			memo, release, ok := prefixDerivedMemo(ctx2)
			require.True(t, ok, "turn-2 memo refused")
			defer release()

			atomItem := atomSet[0]
			require.True(t, atomItem.Values.HasAtom, "harvested atom item carries no identity")
			gotAtom, ok := memo.ValuesFor(ctx2, prefixreuse.CurrentItemView{Index: 0, Format: atomItem.Format, Exact: atomItem.Exact})
			require.True(t, ok, "turn-2 atom lookup missed production-staged identity")
			require.Equal(t, atomItem.Values.Atom.Identity, gotAtom.Atom.Identity)

			for i, item := range billableSet {
				require.True(t, item.Values.HasLeaf, "harvested billable item %d carries no leaf", i)
				got, ok := memo.ValuesFor(ctx2, prefixreuse.CurrentItemView{Index: i, Format: item.Format, Exact: item.Exact})
				require.True(t, ok, "turn-2 billable lookup missed at %d", i)
				require.Equal(t, item.Values.Leaf, got.Leaf)
			}
			for i, item := range orderedSet {
				require.True(t, item.Values.HasLeaf, "harvested ordered item %d carries no leaf", i)
				got, ok := memo.ValuesFor(ctx2, prefixreuse.CurrentItemView{Index: i, Format: item.Format, Exact: item.Exact})
				require.True(t, ok, "turn-2 ordered lookup missed at %d", i)
				require.Equal(t, item.Values.Leaf, got.Leaf)
			}

			// Mutated input must miss even though the slot exists.
			mutated := append([]byte(nil), billableSet[0].Exact...)
			mutated[len(mutated)-1] ^= 0xff
			_, ok = memo.ValuesFor(ctx2, prefixreuse.CurrentItemView{Index: 0, Format: checkpoint.BillableLeafMemoFormat, Exact: mutated})
			require.False(t, ok, "mutated billable frame hit a staged leaf")

			// Memo freeze stays bit-identical to the cold freeze.
			bm, om, releaseMemos, ok := prefixMeteringLeafMemos(ctx2)
			require.True(t, ok, "turn-2 metering memos refused")
			defer releaseMemos()
			gotFreeze, err := checkpoint.FreezeBillableWithMemo(*prefixCall(f.session, prefixReferenceSelector), bm)
			require.NoError(t, err)
			wantFreeze, err := checkpoint.FreezeBillable(*prefixCall(f.session, prefixReferenceSelector))
			require.NoError(t, err)
			require.Equal(t, wantFreeze, gotFreeze)
			gotSum, ok := diag.OrderedMeteringSumWithMemo(leafOrderedCall(f.session).Items, "", om)
			require.True(t, ok, "memo ordered sum failed")
			wantSum, ok := diag.OrderedMeteringSum(leafOrderedCall(f.session).Items, "")
			require.True(t, ok, "cold ordered sum failed")
			require.Equal(t, wantSum, gotSum)
		})
	}
}

// The compaction observer-only open must collect under the production epoch
// format on turn 1 and hit on turn 2 through the unified publish, with the
// counting detector proving the memo boundary was actually taken.
func TestPrefixReuse_ProductionCompactionHitsUnifiedPublish(t *testing.T) {
	cf := newCompactionMemoFixture(t, false)
	text := compactionMemoCall(cf.f.session, "synthetic").Messages[0].Parts[0].Text

	ctx1 := cf.execute(t, text)
	src, ok := prefixreuse.DerivedItemsFromContext(ctx1)
	require.True(t, ok, "bound context must carry the production derived source")
	sets := src.DerivedItemSets()
	compactionSet := findDerivedSet(sets, cf.epochFmt)
	require.NotEmpty(t, compactionSet, "no compaction collector set harvested under the epoch format")

	view, decodedItems := integrationDecodedView()
	view.Source = strings.NewReader(`[{"role":"user","content":"synthetic"}]`)
	probe1 := prefixRequest(ctx1).probeInput
	cand, ok := cf.store.StageDecoded(ctx1, probe1, view, decodedItems)
	require.True(t, ok, "decoded staging refused")
	attachHarvested(ctx1, t, cf.store, cand, sets)

	before := cf.counting.memoOpens.Load()
	_ = cf.execute(t, text)
	require.Greater(t, cf.counting.memoOpens.Load(), before,
		"turn-2 compaction open did not take the memo boundary")
}

// A cancelled turn publishes nothing: attachment happens only inside the
// publish gate, so a cancelled context refuses publication and the next
// turn misses.
func TestPrefixReuse_ProductionDerivedCancelledTurnPublishesNothing(t *testing.T) {
	f := newPrefixFixture(t, time.Minute, 2*time.Minute)
	store, bind := leafMemoStoreFor(t, f)

	ctx1, probe1, ok := bind(f.ctx, "legacy-instance", "chat.completions", f.session, prefixReferenceSelector)
	require.True(t, ok, "bind refused")
	stream, err := f.e.Execute(ctx1, prefixCall(f.session, prefixReferenceSelector))
	require.NoError(t, err)
	_, err = aipapi.Collect(ctx1, stream)
	require.NoError(t, err)

	cancelled, cancel := context.WithCancel(ctx1)
	cancel()
	view, decodedItems := integrationDecodedView()
	cand, ok := store.StageDecoded(ctx1, probe1, view, decodedItems)
	require.True(t, ok, "decoded staging refused")
	if src, ok := prefixreuse.DerivedItemsFromContext(cancelled); ok {
		for _, set := range src.DerivedItemSets() {
			_ = cand.AttachDerived(cancelled, set)
		}
	}
	require.False(t, store.Publish(cancelled, cand), "cancelled turn published a candidate")

	ctx2, _, ok := bind(f.ctx, "legacy-instance", "chat.completions", f.session, prefixReferenceSelector)
	require.True(t, ok, "bind2 refused")
	if _, release, ok := prefixDerivedMemo(ctx2); ok {
		release()
		t.Fatal("turn-2 memo hit after a cancelled turn published nothing")
	}
}
