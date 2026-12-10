package runtime

import (
	"context"

	"github.com/aiproxer/aiproxer/internal/compactionfacts"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/compaction"
)

// compactionMemoDetector is the optional per-turn detector capability that
// binds per-item compaction-fact reuse to the turn's observation epoch. The
// concrete turn view lives in the infrastructure detector; core consumes it
// structurally, exactly like the ForTurn epoch capability. Detectors that
// do not implement it keep the ordinary cold observation.
type compactionMemoDetector interface {
	// CompactionMemoFormat returns the epoch-qualified slot format for this
	// turn, or empty when the epoch cannot prove memo reuse.
	CompactionMemoFormat() string
	// RequestOpenedWithMemo observes the opened request reusing verified
	// per-item facts from memo under the current epoch.
	RequestOpenedWithMemo(compaction.PreservationMeta, aipapi.Call, *compactionfacts.ItemMemo) []compaction.Event
}

// prefixCompactionMemoLookup binds the leaf-1 request memo to
// compactionfacts' lookup interface under the detector turn's
// epoch-qualified format. ValuesFor revalidates exact frame, position,
// format and current scope on every call; the memo supplies per-item pure
// facts only.
type prefixCompactionMemoLookup struct {
	memo   *prefixreuse.RequestMemo
	format string
}

func (l prefixCompactionMemoLookup) CompactionItem(ctx context.Context, index int, frame []byte) (compactionfacts.MemoFacts, bool) {
	vals, ok := l.memo.ValuesFor(ctx, prefixreuse.CurrentItemView{
		Index: index, Format: l.format, Exact: frame,
	})
	if !ok || !vals.HasCompaction {
		return compactionfacts.MemoFacts{}, false
	}
	c := vals.Compaction
	return compactionfacts.MemoFacts{
		Hash:            c.Hash,
		RuneCount:       c.RuneCount,
		ToolCallCount:   c.ToolCallCount,
		StartMarkerMask: c.StartMarkerMask,
	}, true
}

// compactionMemoOpen builds the post-open memo-backed request-open callback
// for an observer-only turn. It runs only after the upstream B-leg opened,
// when the final route scope is confirmed, and only for a detector turn
// view that proves a current observation epoch. Pre-open previews and
// preserver open callbacks never reach it: they keep the existing
// request-local snapshot reuse (cold at preview). The release func ends
// the memo lease pin; it is idempotent through the memo owner.
func compactionMemoOpen(ctx context.Context, detector CompactionDetector) (compactionRequestOpen, func(), bool) {
	md, ok := detector.(compactionMemoDetector)
	if !ok || md == nil {
		return nil, nil, false
	}
	format := md.CompactionMemoFormat()
	if format == "" {
		return nil, nil, false
	}
	memo, release, ok := prefixDerivedMemo(ctx)
	if !ok {
		if !prefixCollectOnlyEligible(ctx) {
			return nil, nil, false
		}
		// Cold-start seeding: a collect-only memo (nil lookup) resolves
		// every fact through the ordinary path while recording them for
		// attachment at publish; no staged fact can be consumed.
		itemMemo := compactionfacts.NewItemMemo(ctx, nil, format, true)
		registerCompactionCollector(ctx, itemMemo, format)
		open := func(meta compaction.PreservationMeta, call aipapi.Call) []compaction.Event {
			return md.RequestOpenedWithMemo(meta, call, itemMemo)
		}
		return open, func() {}, true
	}
	if memo == nil {
		return nil, nil, false
	}
	itemMemo := compactionfacts.NewItemMemo(ctx, prefixCompactionMemoLookup{memo: memo, format: format}, format, true)
	registerCompactionCollector(ctx, itemMemo, format)
	open := func(meta compaction.PreservationMeta, call aipapi.Call) []compaction.Event {
		return md.RequestOpenedWithMemo(meta, call, itemMemo)
	}
	return open, release, true
}

func registerCompactionCollector(ctx context.Context, itemMemo *compactionfacts.ItemMemo, format string) {
	registerDerivedCollector(ctx, func() []prefixreuse.DerivedItem {
		items := itemMemo.DerivedItems()
		out := make([]prefixreuse.DerivedItem, len(items))
		for i, item := range items {
			if !item.HasFacts {
				continue
			}
			facts := item.Facts
			out[i] = prefixreuse.DerivedItem{
				Format: format, Exact: item.Frame,
				Values: prefixreuse.ItemValues{
					Compaction: prefixreuse.CompactionValue{
						Hash: facts.Hash, RuneCount: facts.RuneCount,
						ToolCallCount: facts.ToolCallCount, StartMarkerMask: facts.StartMarkerMask,
					}, HasCompaction: true,
				},
			}
		}
		return out
	})
}
