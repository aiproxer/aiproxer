package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/plugins/features/compactioncontinuity/source"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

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
