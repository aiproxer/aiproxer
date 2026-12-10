package compactiondetect

import (
	"strconv"
	"strings"

	"github.com/aiproxer/aiproxer/internal/compactionfacts"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/compaction"
)

// ForTurn returns the observation epoch for one logical turn on aLegID.
//
// The return value is deliberately opaque: this infrastructure package must
// not import internal/core, so the runtime asserts the value back to its
// detector port. A nil A-leg, a nil receiver, or active=false returns nil.
//
// active=false records an observation gap without reading request facts:
// only the current per-A-leg epoch reference is cleared (a constant map
// delete). The epoch object itself is untouched, so an in-flight turn that was
// admitted earlier keeps observing against its pinned epoch. The next active
// turn creates a fresh epoch, so it cannot compare against pre-gap history.
func (d *Detector) ForTurn(aLegID string, active bool) any {
	if d == nil || strings.TrimSpace(aLegID) == "" {
		return nil
	}
	if !active {
		d.mu.Lock()
		if ls := d.legs[aLegID]; ls != nil {
			ls.detached = true
			delete(d.legs, aLegID)
		}
		d.mu.Unlock()
		return nil
	}
	now := d.now()
	d.mu.Lock()
	d.sweepLocked(now)
	ls := d.leg(aLegID, now)
	d.mu.Unlock()
	return &turnDetector{detector: d, leg: ls}
}

// turnDetector is one logical turn's pinned view of a detector epoch. It is a
// value owned by the turn binding; it is not shared between turns and holds no
// lock of its own. All state mutation still happens under Detector.mu.
type turnDetector struct {
	detector *Detector
	leg      *legState
}

func (t *turnDetector) scope() legScope {
	if t == nil {
		return legScope{}
	}
	return legScope{pinned: t.leg}
}

func (t *turnDetector) PreviewRequest(meta compaction.PreservationMeta, call aipapi.Call) RequestPreview {
	if t == nil {
		return RequestPreview{Kind: PreviewNone}
	}
	facts, err := compactionfacts.ReadDetectorFactsFromCall(call)
	if err != nil {
		return RequestPreview{Kind: PreviewNone}
	}
	return t.detector.previewRequestFacts(t.scope(), meta, facts.Summary(), facts.Hashes)
}

// PreviewRequestWithReuse returns a request-local open callback that keeps the
// same pinned epoch and still re-checks the request before reusing facts.
func (t *turnDetector) PreviewRequestWithReuse(meta compaction.PreservationMeta, call aipapi.Call) (RequestPreview, func(compaction.PreservationMeta, aipapi.Call) []compaction.Event) {
	if t == nil {
		return RequestPreview{Kind: PreviewNone}, nil
	}
	facts, matches, err := compactionfacts.ReadReusableDetectorFactsFromCall(call)
	if err != nil {
		return RequestPreview{Kind: PreviewNone}, nil
	}
	return t.detector.previewRequestFacts(t.scope(), meta, facts.Summary(), facts.Hashes),
		func(meta compaction.PreservationMeta, current aipapi.Call) []compaction.Event {
			if matches(current) {
				return t.detector.requestOpenedFacts(t.scope(), meta, facts.Summary(), facts.Hashes)
			}
			return t.RequestOpened(meta, current)
		}
}

// CompactionMemoFormat returns the derived-value slot format qualified by
// this turn's observation epoch, or empty when the epoch is detached (a
// policy gap removed it from the current reference) or unavailable. A
// memo built under any other epoch's format is refused by
// RequestOpenedWithMemo, so staged facts never cross a disabled-to-enabled
// transition.
func (t *turnDetector) CompactionMemoFormat() string {
	if t == nil || t.detector == nil || t.leg == nil {
		return ""
	}
	t.detector.mu.Lock()
	defer t.detector.mu.Unlock()
	if t.leg.detached {
		return ""
	}
	return compactionfacts.CompactionMemoFormat + "@" + strconv.FormatUint(t.leg.epoch, 10)
}

// RequestOpenedWithMemo observes one logical request like RequestOpened,
// reusing verified per-item compaction facts from memo. The memo is
// consulted only when it was built under this turn's current epoch format;
// a detached epoch, a mismatched format, or nil memo falls back to the
// ordinary cold facts read. Either way the detector transaction (history
// fingerprint, active transaction, events) is computed fresh for this turn
// against this turn's pinned epoch: the memo supplies per-item pure facts
// only, never a prior preview, decision or event.
func (t *turnDetector) RequestOpenedWithMemo(meta compaction.PreservationMeta, call aipapi.Call, memo *compactionfacts.ItemMemo) []compaction.Event {
	if t == nil || t.detector == nil {
		return nil
	}
	if memo != nil {
		if format := t.CompactionMemoFormat(); format != "" && memo.Format() == format {
			if facts, err := compactionfacts.ReadDetectorFactsWithMemo(call, memo); err == nil {
				return t.detector.requestOpenedFacts(t.scope(), meta, facts.Summary(), facts.Hashes)
			}
		}
	}
	return t.RequestOpened(meta, call)
}

func (t *turnDetector) RequestOpened(meta compaction.PreservationMeta, call aipapi.Call) []compaction.Event {
	if t == nil {
		return nil
	}
	facts, err := compactionfacts.ReadDetectorFactsFromCall(call)
	if err != nil {
		return nil
	}
	return t.detector.requestOpenedFacts(t.scope(), meta, facts.Summary(), facts.Hashes)
}

func (t *turnDetector) PreviewResponse(meta compaction.PreservationMeta, ev aipapi.Event) ResponsePreview {
	if t == nil {
		return ResponsePreview{Kind: PreviewNone}
	}
	return t.detector.previewResponse(t.scope(), meta, ev)
}

func (t *turnDetector) ResponseReleased(meta compaction.PreservationMeta, ev aipapi.Event) []compaction.Event {
	if t == nil {
		return nil
	}
	return t.detector.responseReleased(t.scope(), meta, ev)
}
