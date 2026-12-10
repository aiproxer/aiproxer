package runtime

import (
	"context"
	"sync"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
)

// prefixDerivedMemo returns the request-local derived-value memo for this
// request, acquired only under current authoritative scope confirmation:
// the pre-decode proof, or the post-decode actual scope after the normal
// Begin/route barrier when the early proof missed. The release func ends
// the lease pin and revokes the memo; it is idempotent.
func prefixDerivedMemo(ctx context.Context) (*prefixreuse.RequestMemo, func(), bool) {
	r := prefixRequest(ctx)
	if r == nil {
		return nil, nil, false
	}
	return r.derivedMemo(ctx)
}

// prefixAtomMemoLookup binds the leaf-1 request memo to conversation
// projection's lookup interface under the atom slot format. ValuesFor
// revalidates exact frame, position, format and current scope on every
// call; the memo supplies identity bytes only.
type prefixAtomMemoLookup struct{ memo *prefixreuse.RequestMemo }

func (l prefixAtomMemoLookup) AtomIdentity(ctx context.Context, index int, frame []byte) ([]byte, bool) {
	vals, ok := l.memo.ValuesFor(ctx, prefixreuse.CurrentItemView{
		Index: index, Format: conversationprojection.AtomMemoFormat, Exact: frame,
	})
	if !ok || !vals.HasAtom {
		return nil, false
	}
	return vals.Atom.Identity, true
}

// prefixIdentityMemo returns the conversationprojection identity memo for
// this request when the derived-value memo is available under current
// authoritative scope. Collection is on: every derivation at this actual
// invocation records its frame and identity for attachment to the turn's
// single decoded candidate at publish time, never a competing derived-only
// entry. Empty collector positions keep their trajectory index. The
// release func ends the lease pin and revokes the memo.
func prefixIdentityMemo(ctx context.Context) (*conversationprojection.IdentityMemo, func(), bool) {
	memo, release, ok := prefixDerivedMemo(ctx)
	if !ok {
		if !prefixCollectOnlyEligible(ctx) {
			return nil, nil, false
		}
		// Cold-start seeding: no lease verifies yet, so the memo carries
		// no lookup and computes every identity through the ordinary
		// path while recording the actually-derived values. Staging
		// still requires the successful-turn receipt at publish.
		identityMemo := conversationprojection.NewIdentityMemo(ctx, nil, true)
		registerIdentityCollector(ctx, identityMemo)
		return identityMemo, func() {}, true
	}
	identityMemo := conversationprojection.NewIdentityMemo(ctx, prefixAtomMemoLookup{memo: memo}, true)
	registerIdentityCollector(ctx, identityMemo)
	return identityMemo, release, true
}

// prefixCollectOnlyEligible reports whether this request is bound to a
// prefix store, so a collect-only memo (nil lookup) may record values
// derived at actual consumer invocations on a turn with no verified entry
// yet. It authorizes no reuse: lookup stays impossible without a lease,
// and publication still requires the confirmed successful-turn receipt.
func prefixCollectOnlyEligible(ctx context.Context) bool {
	r := prefixRequest(ctx)
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.invalid && r.store != nil && r.probeInput.Request != (prefixreuse.RequestID{})
}

func registerIdentityCollector(ctx context.Context, identityMemo *conversationprojection.IdentityMemo) {
	registerDerivedCollector(ctx, func() []prefixreuse.DerivedItem {
		items := identityMemo.DerivedItems()
		out := make([]prefixreuse.DerivedItem, len(items))
		for i, item := range items {
			if !item.HasAtom {
				continue
			}
			out[i] = prefixreuse.DerivedItem{
				Format: conversationprojection.AtomMemoFormat, Exact: item.Frame,
				Values: prefixreuse.ItemValues{Atom: prefixreuse.AtomValue{Identity: []byte(string(item.Identity))}, HasAtom: true},
			}
		}
		return out
	})
}

// prefixIdentityMemoForSnap skips memo acquisition entirely on empty
// NeverBackend/Steering views, whose unhashed validation path must never
// hash atoms speculatively.
func prefixIdentityMemoForSnap(ctx context.Context, snap conversationprojection.Snapshot) (*conversationprojection.IdentityMemo, func(), bool) {
	if len(snap.NeverBackend) == 0 && len(snap.Steering) == 0 {
		return nil, nil, false
	}
	return prefixIdentityMemo(ctx)
}

// prefixWatermarkMemoLookup binds the leaf-1 request memo to continuity
// watermark midstate lookup under the watermark slot format. ValuesFor
// revalidates exact frame, position, format and current scope on every
// call; the memo supplies serialized hash state only.
type prefixWatermarkMemoLookup struct{ memo *prefixreuse.RequestMemo }

func (l prefixWatermarkMemoLookup) WatermarkState(ctx context.Context, index int, frame []byte) ([]byte, [32]byte, bool) {
	vals, ok := l.memo.ValuesFor(ctx, prefixreuse.CurrentItemView{
		Index: index, Format: blobread.WatermarkSlotFormat, Exact: frame,
	})
	if !ok || !vals.HasWatermark {
		return nil, [32]byte{}, false
	}
	return vals.Watermark.State, vals.Watermark.Sum, true
}

// prefixLazyWatermarkMemoLookup acquires the derived-value memo on first
// use, when the post-open continuity boundary can prove current scope,
// and caches it for the rest of the request. Close releases the pin.
type prefixLazyWatermarkMemoLookup struct {
	r       *prefixReuseRequest
	mu      sync.Mutex
	memo    *prefixreuse.RequestMemo
	release func()
	tried   bool
}

func (l *prefixLazyWatermarkMemoLookup) WatermarkState(ctx context.Context, index int, frame []byte) ([]byte, [32]byte, bool) {
	if l == nil || l.r == nil {
		return nil, [32]byte{}, false
	}
	l.mu.Lock()
	if !l.tried {
		l.tried = true
		if memo, release, ok := l.r.derivedMemo(ctx); ok {
			l.memo, l.release = memo, release
		}
	}
	memo := l.memo
	l.mu.Unlock()
	if memo == nil {
		return nil, [32]byte{}, false
	}
	return prefixWatermarkMemoLookup{memo: memo}.WatermarkState(ctx, index, frame)
}

func (l *prefixLazyWatermarkMemoLookup) Close() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	release, memo := l.release, l.memo
	l.memo, l.release = nil, nil
	l.mu.Unlock()
	if release != nil {
		release()
	} else if memo != nil {
		memo.Close()
	}
	return nil
}

func (r *prefixReuseRequest) derivedMemo(ctx context.Context) (*prefixreuse.RequestMemo, func(), bool) {
	r.mu.Lock()
	if r.invalid || r.store == nil || r.probeInput.Request == (prefixreuse.RequestID{}) {
		r.mu.Unlock()
		return nil, nil, false
	}
	if r.memo != nil {
		memo, lease := r.memo, r.memoLease
		r.mu.Unlock()
		return memo, func() { r.releaseMemo(memo, lease) }, true
	}
	store, probe := r.store, r.probeInput
	r.mu.Unlock()
	lease, ok := store.Acquire(ctx, probe)
	if !ok {
		return nil, nil, false
	}
	memo, ok := lease.RequestMemo(ctx, probe)
	if !ok {
		r.releaseMemo(memo, lease)
		return nil, nil, false
	}
	r.mu.Lock()
	if r.invalid || prefixRequest(ctx) != r {
		r.mu.Unlock()
		r.releaseMemo(memo, lease)
		return nil, nil, false
	}
	if r.memo != nil {
		existing, existingLease := r.memo, r.memoLease
		r.mu.Unlock()
		r.releaseMemo(memo, lease)
		return existing, func() { r.releaseMemo(existing, existingLease) }, true
	}
	r.memo, r.memoLease = memo, lease
	r.mu.Unlock()
	return memo, func() { r.releaseMemo(memo, lease) }, true
}

func (r *prefixReuseRequest) releaseMemo(memo *prefixreuse.RequestMemo, lease *prefixreuse.Lease) {
	r.mu.Lock()
	if r.memo == memo {
		r.memo, r.memoLease = nil, nil
	}
	r.mu.Unlock()
	if memo != nil {
		memo.Close()
	}
	if lease != nil {
		lease.Release()
	}
}

// RegisterDerivedCollector records one harvest closure for this request.
// Closures capture the consumer memo instance created at the actual
// invocation boundary and convert its collected items at publish time;
// registration itself computes nothing. It implements
// prefixreuse.DerivedCollectorRegistry.
// RegisterWatermarkCollector implements blobread.WatermarkCollectorRegistry:
// harvested watermark items convert to DerivedItems under the watermark
// slot format and ride the same registration order as every other collector.
func (r *prefixReuseRequest) RegisterWatermarkCollector(fn func() []blobread.CollectedWatermarkItem) {
	if r == nil || fn == nil {
		return
	}
	r.RegisterDerivedCollector(func() []prefixreuse.DerivedItem {
		items := fn()
		out := make([]prefixreuse.DerivedItem, len(items))
		for i, item := range items {
			if !item.HasWatermark {
				continue
			}
			out[i] = prefixreuse.DerivedItem{
				Format: blobread.WatermarkSlotFormat, Exact: item.Frame,
				Values: prefixreuse.ItemValues{
					Watermark: prefixreuse.WatermarkValue{State: item.State, Sum: item.Sum}, HasWatermark: true,
				},
			}
		}
		return out
	})
}

func (r *prefixReuseRequest) RegisterDerivedCollector(fn func() []prefixreuse.DerivedItem) {
	if r == nil || fn == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.invalid {
		return
	}
	r.collectors = append(r.collectors, fn)
}

// DerivedItemSets harvests every registered collector in registration
// order for attachment to the turn's single decoded candidate at publish
// time. Each collector's slice keeps its own consumer index space.
// It implements prefixreuse.DerivedItemsSource.
func (r *prefixReuseRequest) DerivedItemSets() [][]prefixreuse.DerivedItem {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	fns := append([]func() []prefixreuse.DerivedItem(nil), r.collectors...)
	r.mu.Unlock()
	sets := make([][]prefixreuse.DerivedItem, 0, len(fns))
	for _, fn := range fns {
		if items := fn(); len(items) > 0 {
			sets = append(sets, items)
		}
	}
	return sets
}

func registerDerivedCollector(ctx context.Context, fn func() []prefixreuse.DerivedItem) {
	if r := prefixRequest(ctx); r != nil {
		r.RegisterDerivedCollector(fn)
	}
}

// stageDerivedItems stages post-decode derived values for this request. It
// requires the actual scope from the normal Begin barrier; publication
// still requires the confirmed successful-turn receipt at Publish time.
func (r *prefixReuseRequest) stageDerivedItems(ctx context.Context, items []prefixreuse.DerivedItem) (*prefixreuse.Candidate, bool) {
	if r == nil || prefixRequest(ctx) != r {
		return nil, false
	}
	r.mu.Lock()
	invalid, actual := r.invalid, r.actual
	store, probe := r.store, r.probeInput
	r.mu.Unlock()
	if invalid || actual == nil || store == nil || probe.Request == (prefixreuse.RequestID{}) {
		return nil, false
	}
	return store.StageDerived(ctx, probe, items)
}
