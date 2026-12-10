package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/core/metering/checkpoint"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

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

func stageBillableLeaves(ctx context.Context, t *testing.T, items []checkpoint.DerivedBillableLeafItem) {
	t.Helper()
	stored := make([]prefixreuse.DerivedItem, len(items))
	for i, item := range items {
		stored[i].Format = checkpoint.BillableLeafMemoFormat
		stored[i].Exact = item.Frame
		if item.HasLeaf {
			stored[i].Values = prefixreuse.ItemValues{
				Leaf: prefixreuse.LeafValue{Length: item.Length, Sum: item.Sum}, HasLeaf: true,
			}
		}
	}
	cand, ok := prefixRequest(ctx).stageDerivedItems(ctx, stored)
	if !ok {
		t.Fatal("post-decode billable leaf staging refused after actual-scope confirmation")
	}
	store := prefixRequest(ctx).store
	if !store.Publish(ctx, cand) {
		t.Fatal("post-decode billable leaf publication refused")
	}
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

// The executor must bind the request memo to checkpoint billable leaf lookup
// under confirmed actual scope, so the backend freeze reuses verified leaves
// while outer framing stays current.
func TestPrefixReuse_BillableLeafMemoThreadedIntoFreeze(t *testing.T) {
	f := newPrefixFixture(t, time.Minute, 2*time.Minute)
	_, bind := leafMemoStoreFor(t, f)

	// Turn 1: execute, collect billable leaves, stage and publish them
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
	collect := checkpoint.NewBillableLeafMemo(ctx1, nil, true)
	if _, err := checkpoint.FreezeBillableWithMemo(*prefixCall(f.session, prefixReferenceSelector), collect); err != nil {
		t.Fatal(err)
	}
	items := collect.DerivedItems()
	if len(items) != 2 || !items[0].HasLeaf {
		t.Fatalf("derived billable leaves=%+v", items)
	}
	stageBillableLeaves(ctx1, t, items)

	// Turn 2: the threaded memo freezes the same call bit-identically.
	ctx2, _, ok := bind(f.ctx, "legacy-instance", "chat.completions", f.session, prefixReferenceSelector)
	if !ok {
		t.Fatal("bind2 refused")
	}
	bm, _, release, ok := prefixMeteringLeafMemos(ctx2)
	if !ok || bm == nil {
		t.Fatal("turn-2 metering leaf memos refused")
	}
	defer release()
	got, err := checkpoint.FreezeBillableWithMemo(*prefixCall(f.session, prefixReferenceSelector), bm)
	if err != nil {
		t.Fatal(err)
	}
	want, err := checkpoint.FreezeBillable(*prefixCall(f.session, prefixReferenceSelector))
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("memo freeze=%+v want cold %+v", got, want)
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
