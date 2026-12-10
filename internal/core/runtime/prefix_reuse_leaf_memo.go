package runtime

import (
	"context"

	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/core/metering/checkpoint"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// prefixLeafMemoLookup binds the leaf-1 request memo to the metering leaf
// lookups under their slot formats. ValuesFor revalidates exact frame,
// position, format and current scope on every call; the memo supplies
// per-leaf (length, sum) values only.
type prefixLeafMemoLookup struct{ memo *prefixreuse.RequestMemo }

func (l prefixLeafMemoLookup) BillableLeaf(ctx context.Context, index int, frame []byte) (int64, [32]byte, bool) {
	if l.memo == nil {
		return 0, [32]byte{}, false
	}
	vals, ok := l.memo.ValuesFor(ctx, prefixreuse.CurrentItemView{
		Index: index, Format: checkpoint.BillableLeafMemoFormat, Exact: frame,
	})
	if !ok || !vals.HasLeaf {
		return 0, [32]byte{}, false
	}
	return vals.Leaf.Length, vals.Leaf.Sum, true
}

func (l prefixLeafMemoLookup) OrderedLeaf(ctx context.Context, index int, frame []byte) (int64, [32]byte, bool) {
	if l.memo == nil {
		return 0, [32]byte{}, false
	}
	vals, ok := l.memo.ValuesFor(ctx, prefixreuse.CurrentItemView{
		Index: index, Format: diag.OrderedLeafMemoFormat, Exact: frame,
	})
	if !ok || !vals.HasLeaf {
		return 0, [32]byte{}, false
	}
	return vals.Leaf.Length, vals.Leaf.Sum, true
}

// prefixMeteringLeafMemos returns the billable and ordered metering leaf
// memos for this request when the derived-value memo is available under
// current authoritative scope. Collection is on: every leaf resolved at
// this actual consuming boundary records its frame and value for
// attachment to the turn's single decoded candidate at publish time, never
// a competing derived-only candidate, which would shadow the frontendpipe
// candidate for the same request. Callers must acquire these memos only
// at boundaries that actually consume a comparison fingerprint — never on
// pure-validation or unexposed paths — and must call the release func
// when done.
func prefixMeteringLeafMemos(ctx context.Context) (*checkpoint.BillableLeafMemo, *diag.OrderedLeafMemo, func(), bool) {
	memo, release, ok := prefixDerivedMemo(ctx)
	if !ok {
		if !prefixCollectOnlyEligible(ctx) {
			return nil, nil, nil, false
		}
		// Cold-start seeding: collect-only memos (nil lookup) record the
		// leaves this consumed freeze actually resolves; publication
		// still requires the successful-turn receipt at publish time.
		billable := checkpoint.NewBillableLeafMemo(ctx, nil, true)
		ordered := diag.NewOrderedLeafMemo(ctx, nil, true)
		billable.WithOrderedMemo(ordered)
		registerLeafCollectors(ctx, billable, ordered)
		return billable, ordered, func() {}, true
	}
	lookup := prefixLeafMemoLookup{memo: memo}
	billable := checkpoint.NewBillableLeafMemo(ctx, lookup, true)
	ordered := diag.NewOrderedLeafMemo(ctx, lookup, true)
	billable.WithOrderedMemo(ordered)
	registerLeafCollectors(ctx, billable, ordered)
	return billable, ordered, release, true
}

func registerLeafCollectors(ctx context.Context, billable *checkpoint.BillableLeafMemo, ordered *diag.OrderedLeafMemo) {
	registerDerivedCollector(ctx, func() []prefixreuse.DerivedItem {
		items := billable.DerivedItems()
		out := make([]prefixreuse.DerivedItem, len(items))
		for i, item := range items {
			if !item.HasLeaf {
				continue
			}
			out[i] = prefixreuse.DerivedItem{
				Format: checkpoint.BillableLeafMemoFormat, Exact: item.Frame,
				Values: prefixreuse.ItemValues{Leaf: prefixreuse.LeafValue{Length: item.Length, Sum: item.Sum}, HasLeaf: true},
			}
		}
		return out
	})
	registerDerivedCollector(ctx, func() []prefixreuse.DerivedItem {
		items := ordered.DerivedItems()
		out := make([]prefixreuse.DerivedItem, len(items))
		for i, item := range items {
			if !item.HasLeaf {
				continue
			}
			out[i] = prefixreuse.DerivedItem{
				Format: diag.OrderedLeafMemoFormat, Exact: item.Frame,
				Values: prefixreuse.ItemValues{Leaf: prefixreuse.LeafValue{Length: item.Length, Sum: item.Sum}, HasLeaf: true},
			}
		}
		return out
	})
}

// billableLeafMemo acquires the billable leaf memo only when exposurePossible
// makes the backend freeze a consumed comparison fingerprint; the unexposed
// validation path never acquires or consults it. The release func is always
// non-nil and safe to call exactly once by the caller.
func (e *Executor) billableLeafMemo(ctx context.Context, exposurePossible bool) (*checkpoint.BillableLeafMemo, func()) {
	if !exposurePossible {
		return nil, func() {}
	}
	memo, _, release, _ := prefixMeteringLeafMemos(ctx)
	if release == nil {
		release = func() {}
	}
	return memo, release
}

func (e *Executor) storeBackendIngressWithLeafMemo(ctx context.Context, holder *checkpoint.RequestHolder, exposurePossible bool, input checkpoint.BackendIngressInput) (checkpoint.Snapshot, error) {
	memo, release := e.billableLeafMemo(ctx, exposurePossible)
	defer release()
	input.BillableMemo = memo
	return holder.StoreBackendIngress(input)
}

func (e *Executor) freezeBillableWithLeafMemo(ctx context.Context, call aipapi.Call) (checkpoint.BillableFreeze, error) {
	memo, release := e.billableLeafMemo(ctx, true)
	defer release()
	return checkpoint.FreezeBillableWithMemo(call, memo)
}
