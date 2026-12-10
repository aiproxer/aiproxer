package runtime

import (
	"context"
	"errors"
	"fmt"

	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// conversationViewReader returns the optional narrow reader.
func (e *Executor) conversationViewReader() conversationprojection.Reader {
	if e == nil {
		return nil
	}
	return e.ConversationViewReader
}

// conversationViewTagger returns the optional narrow tagger.
func (e *Executor) conversationViewTagger() ConversationViewTagger {
	if e == nil {
		return nil
	}
	return e.ConversationViewTagger
}

// conversationProjectionSummary is the bounded observable diagnostic for
// the 3.2 seam. It contains only counts/revisions/placement classes and
// StateRevision, never OverlayID, message identity/digest, or plaintext.
// Full ProjectionEvidence is retained internally for D14 final reassertion.
type conversationProjectionSummary struct {
	StateRevision uint64 `json:"state_revision"`
	FilteredCount int    `json:"filtered_count"`
	InjectedCount int    `json:"injected_count"`
	// Bounded placement/revision slot summaries (counts only, no IDs).
	StablePrefixCount  int    `json:"stable_prefix_count"`
	AfterMessageCount  int    `json:"after_message_count"`
	FallbackCount      int    `json:"fallback_count"`
	MaxOverlayRevision uint64 `json:"max_overlay_revision"`
	MaxSlotOrdinal     uint64 `json:"max_slot_ordinal"`
}

func newConversationProjectionSummary(snap conversationprojection.Snapshot, ev *conversationprojection.ProjectionEvidence) conversationProjectionSummary {
	if ev == nil {
		return conversationProjectionSummary{StateRevision: snap.StateRevision}
	}
	s := conversationProjectionSummary{
		StateRevision: snap.StateRevision,
		FilteredCount: ev.FilteredCount,
		InjectedCount: ev.InjectedCount,
		FallbackCount: len(ev.Fallbacks),
	}
	for _, p := range ev.Provenance {
		switch p.ResolvedKind {
		case conversationprojection.PlacementStablePrefix:
			s.StablePrefixCount++
		case conversationprojection.PlacementAfterMessage:
			s.AfterMessageCount++
		}
		if p.Revision > s.MaxOverlayRevision {
			s.MaxOverlayRevision = p.Revision
		}
		if p.SlotOrdinal > s.MaxSlotOrdinal {
			s.MaxSlotOrdinal = p.SlotOrdinal
		}
	}
	return s
}

// snapshotAndProject performs the single coherent per-turn snapshot read
// and pure projection. It is the 3.2 seam: after authoritative A-leg
// resolution (seal 3.1) and before backend request/pre-request transforms,
// context estimation, billing, routing/capability/baseline.
// Fail-closed on lookup or projection errors; evidence is bounded
// content-free (counts/revisions/placement only).
func (e *Executor) snapshotAndProject(ctx context.Context, aLegID string, call aipapi.Call) (conversationprojection.Snapshot, *conversationprojection.ProjectionEvidence, aipapi.Call, error) {
	return e.snapshotAndProjectViews(ctx, aLegID, call, nil)
}

func (e *Executor) snapshotAndProjectViews(ctx context.Context, aLegID string, call aipapi.Call, baseline *aipapi.Call) (conversationprojection.Snapshot, *conversationprojection.ProjectionEvidence, aipapi.Call, error) {
	var snap conversationprojection.Snapshot
	var err error
	if reader := e.conversationViewReader(); reader != nil {
		snap, err = reader.Snapshot(ctx, aLegID)
		if err != nil {
			if obs := e.conversationViewObserver(); obs != nil {
				safeObserver{obs: obs}.OnProjectionFailure(conversationprojection.StageEarly)
			}
			return conversationprojection.Snapshot{}, nil, aipapi.Call{}, fmt.Errorf("executor: conversation view snapshot: %w", err)
		}
	}

	// Empty projection stays identity-preserving, even when a baseline is requested.
	if len(snap.NeverBackend) == 0 && len(snap.Steering) == 0 {
		if baseline != nil {
			*baseline, err = conversationprojection.FilterNeverBackend(call, snap)
		}
		return snap, &conversationprojection.ProjectionEvidence{}, call, err
	}
	var out aipapi.Call
	var ev *conversationprojection.ProjectionEvidence
	var baselineErr error
	if im, release, ok := prefixIdentityMemoForSnap(ctx, snap); ok {
		if baseline == nil {
			out, ev, err = conversationprojection.ProjectWithMemo(im, call, snap)
		} else {
			out, ev, *baseline, baselineErr, err = conversationprojection.ProjectWithFilteredBaselineWithMemo(im, call, snap)
		}
		release()
	} else if baseline == nil {
		out, ev, err = conversationprojection.Project(call, snap)
	} else {
		out, ev, *baseline, baselineErr, err = conversationprojection.ProjectWithFilteredBaseline(call, snap)
	}
	if err != nil {
		if obs := e.conversationViewObserver(); obs != nil {
			safe := safeObserver{obs: obs}
			safe.OnProjectionFailure(conversationprojection.StageEarly)
			if errors.Is(err, conversationprojection.ErrAnchorMissing) || errors.Is(err, conversationprojection.ErrAnchorNotFound) {
				safe.OnAnchorFailure(conversationprojection.AnchorFailClosed)
			}
		}
		return conversationprojection.Snapshot{}, nil, aipapi.Call{}, fmt.Errorf("executor: conversation view projection: %w", err)
	}
	// Emit bounded diagnostics via narrow observer seam.
	if obs := e.conversationViewObserver(); obs != nil {
		safe := safeObserver{obs: obs}
		summary := conversationprojection.NewProjectionSummary(snap, ev)
		safe.OnProjection(conversationprojection.StageEarly, summary)
		for range ev.Fallbacks {
			safe.OnAnchorFallback(conversationprojection.StageEarly, conversationprojection.AnchorStablePrefixFallback)
		}
	}
	// Evidence already bounded: counts, revisions, placement classes, no plaintext
	return snap, ev, out, baselineErr
}

// reassertConversationView uses the frozen turn snapshot and baseline at the
// candidate-open boundary; it does not reread the conversation store.
func (e *Executor) reassertConversationView(ctx context.Context, facts *requestFacts, call aipapi.Call) (aipapi.Call, []conversationprojection.OverlayProvenance, error) {
	if !facts.conversationViewNeedsReassertion() {
		return call, facts.conversationProvenance, nil
	}
	var reasserted aipapi.Call
	var ev *conversationprojection.ProjectionEvidence
	var err error
	if im, release, ok := prefixIdentityMemo(ctx); ok {
		reasserted, ev, err = conversationprojection.ReassertWithMemo(im, call, facts.conversationSnapshot, facts.conversationProvenance, facts.conversationFilteredBaseline)
		release()
	} else {
		reasserted, ev, err = conversationprojection.Reassert(call, facts.conversationSnapshot, facts.conversationProvenance, facts.conversationFilteredBaseline)
	}
	if err != nil {
		if obs := e.conversationViewObserver(); obs != nil {
			safe := safeObserver{obs: obs}
			safe.OnProjectionFailure(conversationprojection.StageFinal)
			if errors.Is(err, conversationprojection.ErrAnchorMissing) || errors.Is(err, conversationprojection.ErrAnchorNotFound) {
				safe.OnAnchorFailure(conversationprojection.AnchorFailClosed)
			}
		}
		return aipapi.Call{}, nil, err
	}
	conversationprojection.ApplyDirectiveProjection(ctx, call, reasserted, ev, true)
	if obs := e.conversationViewObserver(); obs != nil {
		safe := safeObserver{obs: obs}
		summary := conversationprojection.NewProjectionSummary(facts.conversationSnapshot, ev)
		safe.OnProjection(conversationprojection.StageFinal, summary)
		if ev != nil {
			for range ev.Fallbacks {
				safe.OnAnchorFallback(conversationprojection.StageFinal, conversationprojection.AnchorStablePrefixFallback)
			}
		}
	}
	if ev != nil && len(ev.Provenance) > 0 {
		return reasserted, ev.Provenance, nil
	}
	return reasserted, facts.conversationProvenance, nil
}

// conversationViewObserver returns the optional narrow observer (nil is no-op).
func (e *Executor) conversationViewObserver() ConversationViewObserver {
	if e == nil {
		return nil
	}
	return e.ConversationViewObserver
}

type safeObserver struct {
	obs ConversationViewObserver
}

func (s safeObserver) OnProjection(stage string, summary conversationprojection.ProjectionSummary) {
	if s.obs == nil {
		return
	}
	defer func() { _ = recover() }()
	s.obs.OnProjection(stage, summary)
}

func (s safeObserver) OnProjectionFailure(stage string) {
	if s.obs == nil {
		return
	}
	defer func() { _ = recover() }()
	s.obs.OnProjectionFailure(stage)
}

func (s safeObserver) OnAnchorFallback(stage string, policy conversationprojection.AnchorMissingPolicy) {
	if s.obs == nil {
		return
	}
	defer func() { _ = recover() }()
	s.obs.OnAnchorFallback(stage, policy)
}

func (s safeObserver) OnAnchorFailure(policy conversationprojection.AnchorMissingPolicy) {
	if s.obs == nil {
		return
	}
	defer func() { _ = recover() }()
	s.obs.OnAnchorFailure(policy)
}
