package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/core/metering/checkpoint"
	"github.com/aiproxer/aiproxer/internal/plugins/features/compactioncontinuity/source"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// Memo threading into prepare, freeze, and projection: the executor binds
// the request memo at each boundary once actual scope is confirmed, and
// the output stays identical to the cold path.

func watermarkDecisionItem(id, text string) aipapi.Item {
	return aipapi.Item{
		Kind: aipapi.ItemKindMessage, ID: id, Role: aipapi.RoleUser,
		Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}},
	}
}

// The executor must bind the request memo to continuity watermark lookup
// under confirmed actual scope, so source.Prepare resumes the verified
// prefix midstate while the persisted watermark stays the authority.
func TestPrefixReuse_WatermarkMemoThreadedIntoPrepare(t *testing.T) {
	f := newPrefixFixture(t, time.Minute, 2*time.Minute)
	budget, err := prefixreuse.NewBudget(1<<20, 8)
	if err != nil {
		t.Fatal(err)
	}
	cfg := prefixreuse.Config{Generation: 1, Bytes: 1 << 20, Entries: 8, IdleTTL: time.Minute, Now: func() time.Time { return f.now }}
	store, bind, err := f.e.NewPrefixReuseStore(budget, cfg, func(_ context.Context) bool { return true })
	if err != nil || store == nil {
		t.Fatalf("store=%v err=%v", store, err)
	}
	if !store.Start(t.Context()) {
		t.Fatal("store start refused")
	}
	t.Cleanup(store.Close)

	watermarkCall := func(items ...aipapi.Item) aipapi.Call {
		return aipapi.Call{Session: f.session, Route: aipapi.RouteIntent{Selector: prefixReferenceSelector}, Items: items}
	}

	// Turn 1: execute, collect watermark midstates, stage and publish them
	// post-decode under the confirmed actual scope.
	ctx1, _, ok := bind(f.ctx, "legacy-instance", "chat.completions", f.session, prefixReferenceSelector)
	if !ok {
		t.Fatal("bind refused")
	}
	stream, err := f.e.Execute(ctx1, prefixCall(f.session, prefixReferenceSelector))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = aipapi.Collect(ctx1, stream); err != nil {
		t.Fatal(err)
	}
	firstCall := watermarkCall(watermarkDecisionItem("user", "Decision: retain the fixture."))
	collect := source.NewWatermarkMemo(ctx1, nil, true)
	first, err := source.Prepare(ctx1, source.Input{Call: firstCall, WatermarkMemo: collect})
	if err != nil {
		t.Fatal(err)
	}
	items := collect.DerivedItems()
	if len(items) != 1 || !items[0].HasWatermark {
		t.Fatalf("derived items=%+v", items)
	}
	stored := make([]prefixreuse.DerivedItem, len(items))
	for i, item := range items {
		stored[i].Format = source.WatermarkMemoFormat
		stored[i].Exact = item.Frame
		if item.HasWatermark {
			stored[i].Values = prefixreuse.ItemValues{
				Watermark: prefixreuse.WatermarkValue{State: item.State, Sum: item.Sum}, HasWatermark: true,
			}
		}
	}
	cand, ok := prefixRequest(ctx1).stageDerivedItems(ctx1, stored)
	if !ok {
		t.Fatal("post-decode staging refused after actual-scope confirmation")
	}
	if !store.Publish(ctx1, cand) {
		t.Fatal("post-decode publication refused")
	}

	// Turn 2: the bound context carries the lazy watermark lookup, the
	// eager memo binds under confirmed scope, and Prepare through the memo
	// produces the cold watermark exactly.
	ctx2, _, ok := bind(f.ctx, "legacy-instance", "chat.completions", f.session, prefixReferenceSelector)
	if !ok {
		t.Fatal("bind2 refused")
	}
	if _, ok := source.WatermarkMemoLookupFromContext(ctx2); !ok {
		t.Fatal("bound context must carry the watermark lookup")
	}
	eagerMemo, releaseEager, ok := prefixDerivedMemo(ctx2)
	if !ok || eagerMemo == nil {
		t.Fatal("turn-2 derived memo refused")
	}
	defer releaseEager()
	memo := source.NewWatermarkMemo(ctx2, prefixWatermarkMemoLookup{memo: eagerMemo}, false)

	secondCall := watermarkCall(
		watermarkDecisionItem("user", "Decision: retain the fixture."),
		watermarkDecisionItem("new", "Decision: add another fixture."),
	)
	got, err := source.Prepare(ctx2, source.Input{Call: secondCall, Existing: first.Envelope, WatermarkMemo: memo})
	if err != nil {
		t.Fatal(err)
	}
	want, err := source.Prepare(ctx2, source.Input{Call: secondCall, Existing: first.Envelope})
	if err != nil {
		t.Fatal(err)
	}
	if got.HighWatermark != want.HighWatermark {
		t.Fatalf("memo watermark=%+v want cold %+v", got.HighWatermark, want.HighWatermark)
	}
	if len(got.NewEntries) != len(want.NewEntries) || len(got.NewEntries) != 1 {
		t.Fatalf("new entries memo=%d cold=%d want 1", len(got.NewEntries), len(want.NewEntries))
	}
}

func leafMemoStoreFor(t *testing.T, f *prefixFixture) (*prefixreuse.Store, func(context.Context, string, string, aipapi.SessionRef, string) (context.Context, prefixreuse.ProbeInput, bool)) {
	t.Helper()
	budget, err := prefixreuse.NewBudget(1<<20, 8)
	if err != nil {
		t.Fatal(err)
	}
	cfg := prefixreuse.Config{Generation: 1, Bytes: 1 << 20, Entries: 8, IdleTTL: time.Minute, Now: func() time.Time { return f.now }}
	store, bind, err := f.e.NewPrefixReuseStore(budget, cfg, func(_ context.Context) bool { return true })
	if err != nil || store == nil {
		t.Fatalf("store=%v err=%v", store, err)
	}
	if !store.Start(t.Context()) {
		t.Fatal("store start refused")
	}
	t.Cleanup(store.Close)
	return store, bind
}

func stageOrderedLeaves(ctx context.Context, t *testing.T, items []diag.DerivedOrderedLeafItem) {
	t.Helper()
	stored := make([]prefixreuse.DerivedItem, len(items))
	for i, item := range items {
		stored[i].Format = diag.OrderedLeafMemoFormat
		stored[i].Exact = item.Frame
		if item.HasLeaf {
			stored[i].Values = prefixreuse.ItemValues{
				Leaf: prefixreuse.LeafValue{Length: item.Length, Sum: item.Sum}, HasLeaf: true,
			}
		}
	}
	cand, ok := prefixRequest(ctx).stageDerivedItems(ctx, stored)
	if !ok {
		t.Fatal("post-decode ordered leaf staging refused after actual-scope confirmation")
	}
	store := prefixRequest(ctx).store
	if !store.Publish(ctx, cand) {
		t.Fatal("post-decode ordered leaf publication refused")
	}
}

func leafOrderedCall(session aipapi.SessionRef) aipapi.Call {
	return aipapi.Call{
		Session: session,
		Route:   aipapi.RouteIntent{Selector: prefixReferenceSelector},
		Items: []aipapi.Item{{
			Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "ordered leaf body"}},
		}},
	}
}

// The executor must bind the request memo to ordered metering leaf lookup
// under confirmed actual scope, so both the ordered sum and the billable
// freeze over an item call stay bit-identical to cold computation.
func TestPrefixReuse_OrderedLeafMemoThreadedIntoFreeze(t *testing.T) {
	f := newPrefixFixture(t, time.Minute, 2*time.Minute)
	_, bind := leafMemoStoreFor(t, f)

	ctx1, _, ok := bind(f.ctx, "legacy-instance", "chat.completions", f.session, prefixReferenceSelector)
	if !ok {
		t.Fatal("bind refused")
	}
	stream, err := f.e.Execute(ctx1, prefixCall(f.session, prefixReferenceSelector))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = aipapi.Collect(ctx1, stream); err != nil {
		t.Fatal(err)
	}
	orderedCall := leafOrderedCall(f.session)
	collect := diag.NewOrderedLeafMemo(ctx1, nil, true)
	if _, ok := diag.OrderedMeteringSumWithMemo(orderedCall.Items, orderedCall.PreviousResponseID, collect); !ok {
		t.Fatal("collecting ordered sum failed")
	}
	items := collect.DerivedItems()
	if len(items) != 1 || !items[0].HasLeaf {
		t.Fatalf("derived ordered leaves=%+v", items)
	}
	stageOrderedLeaves(ctx1, t, items)

	ctx2, _, ok := bind(f.ctx, "legacy-instance", "chat.completions", f.session, prefixReferenceSelector)
	if !ok {
		t.Fatal("bind2 refused")
	}
	bm, om, release, ok := prefixMeteringLeafMemos(ctx2)
	if !ok || bm == nil || om == nil {
		t.Fatal("turn-2 metering leaf memos refused")
	}
	defer release()

	gotSum, ok := diag.OrderedMeteringSumWithMemo(orderedCall.Items, orderedCall.PreviousResponseID, om)
	if !ok {
		t.Fatal("memo ordered sum failed")
	}
	wantSum, ok := diag.OrderedMeteringSum(orderedCall.Items, orderedCall.PreviousResponseID)
	if !ok || gotSum != wantSum {
		t.Fatalf("memo ordered sum=%x want cold %x", gotSum, wantSum)
	}

	gotFreeze, err := checkpoint.FreezeBillableWithMemo(orderedCall, bm)
	if err != nil {
		t.Fatal(err)
	}
	wantFreeze, err := checkpoint.FreezeBillable(orderedCall)
	if err != nil {
		t.Fatal(err)
	}
	if gotFreeze != wantFreeze {
		t.Fatalf("memo freeze=%+v want cold %+v", gotFreeze, wantFreeze)
	}
}

type identityMemoSnapReader struct {
	snap conversationprojection.Snapshot
}

func (r identityMemoSnapReader) Snapshot(context.Context, string) (conversationprojection.Snapshot, error) {
	return r.snap, nil
}

// The executor must thread the request memo into early projection once the
// actual scope is confirmed, while the projection output stays identical to
// the cold path.
func TestPrefixReuse_IdentityMemoThreadedIntoProjection(t *testing.T) {
	f := newPrefixFixture(t, time.Minute, 2*time.Minute)
	budget, err := prefixreuse.NewBudget(1<<20, 8)
	if err != nil {
		t.Fatal(err)
	}
	cfg := prefixreuse.Config{Generation: 1, Bytes: 1 << 20, Entries: 8, IdleTTL: time.Minute, Now: func() time.Time { return f.now }}
	store, bind, err := f.e.NewPrefixReuseStore(budget, cfg, func(_ context.Context) bool { return true })
	if err != nil || store == nil {
		t.Fatalf("store=%v err=%v", store, err)
	}
	if !store.Start(t.Context()) {
		t.Fatal("store start refused")
	}
	t.Cleanup(store.Close)

	unrelated, err := conversationprojection.MessageIdentityOf(aipapi.Message{
		Role:  aipapi.RoleUser,
		Parts: []aipapi.Part{aipapi.TextPart("unrelated-tag-content")},
	})
	if err != nil {
		t.Fatal(err)
	}
	snap := conversationprojection.Snapshot{
		StateRevision: 1,
		NeverBackend:  []conversationprojection.Tag{{Identity: unrelated}},
	}
	f.e.ConversationViewReader = identityMemoSnapReader{snap: snap}

	// Turn 1: execute, collect the projection's derived atom items, stage
	// and publish them post-decode under the confirmed actual scope.
	ctx1, _, ok := bind(f.ctx, "legacy-instance", "chat.completions", f.session, prefixReferenceSelector)
	if !ok {
		t.Fatal("bind refused")
	}
	stream, err := f.e.Execute(ctx1, prefixCall(f.session, prefixReferenceSelector))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = aipapi.Collect(ctx1, stream); err != nil {
		t.Fatal(err)
	}
	collect := conversationprojection.NewIdentityMemo(ctx1, nil, true)
	if _, _, err := conversationprojection.ProjectWithMemo(collect, *prefixCall(f.session, prefixReferenceSelector), snap); err != nil {
		t.Fatal(err)
	}
	items := collect.DerivedItems()
	if len(items) != 1 || !items[0].HasAtom {
		t.Fatalf("derived items=%+v", items)
	}
	stored := make([]prefixreuse.DerivedItem, len(items))
	for i, item := range items {
		stored[i].Format = conversationprojection.AtomMemoFormat
		stored[i].Exact = item.Frame
		if item.HasAtom {
			stored[i].Values = prefixreuse.ItemValues{
				Atom: prefixreuse.AtomValue{Identity: []byte(string(item.Identity))}, HasAtom: true,
			}
		}
	}
	cand, ok := prefixRequest(ctx1).stageDerivedItems(ctx1, stored)
	if !ok {
		t.Fatal("post-decode staging refused after actual-scope confirmation")
	}
	if !store.Publish(ctx1, cand) {
		t.Fatal("post-decode publication refused")
	}

	// Turn 2: the memo is available under the confirmed scope and the
	// executor's early projection (threaded) equals the cold projection.
	ctx2, _, ok := bind(f.ctx, "legacy-instance", "chat.completions", f.session, prefixReferenceSelector)
	if !ok {
		t.Fatal("bind2 refused")
	}
	im, release, ok := prefixIdentityMemo(ctx2)
	if !ok || im == nil {
		t.Fatal("turn-2 identity memo refused")
	}
	release()

	gotSnap, _, got, err := f.e.snapshotAndProjectViews(ctx2, "leg", *prefixCall(f.session, prefixReferenceSelector), nil)
	if err != nil {
		t.Fatal(err)
	}
	if gotSnap.StateRevision != snap.StateRevision {
		t.Fatalf("snapshot revision=%d want %d", gotSnap.StateRevision, snap.StateRevision)
	}
	want, _, wantErr := conversationprojection.Project(*prefixCall(f.session, prefixReferenceSelector), snap)
	if wantErr != nil {
		t.Fatal(wantErr)
	}
	if got.Items == nil || len(got.Items) != len(want.Items) {
		t.Fatalf("threaded projection items=%v want %v", got.Items, want.Items)
	}
	for i := range want.Items {
		if got.Items[i].Kind != want.Items[i].Kind || got.Items[i].Role != want.Items[i].Role ||
			len(got.Items[i].Content) != len(want.Items[i].Content) ||
			got.Items[i].Content[0].Text != want.Items[i].Content[0].Text {
			t.Fatalf("threaded projection differs at %d: %+v vs %+v", i, got.Items[i], want.Items[i])
		}
	}
}
