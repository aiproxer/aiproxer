package prefixreuse

import (
	"bytes"
	"context"

	"github.com/aiproxer/aiproxer/internal/blobread"
)

// derivedKey identifies one attached consumer slot: the consumer format plus
// the consumer's own index space (atom trajectory position, metering leaf
// ordinal, normalized compaction item, or walked watermark item). Formats
// never collide across consumers, so index spaces stay independent.
type derivedKey struct {
	format string
	index  int
}

func derivedSlotCharge(slot derivedSlot) int64 {
	n := derivedSlotBytes + int64(len(slot.format)) + int64(len(slot.exact))
	if slot.values.HasAtom {
		n += int64(len(slot.values.Atom.Identity))
	}
	if slot.values.HasWatermark {
		n += int64(len(slot.values.Watermark.State))
	}
	return n
}

func scrubSlot(slot derivedSlot) {
	for i := range slot.exact {
		slot.exact[i] = 0
	}
	for i := range slot.values.Atom.Identity {
		slot.values.Atom.Identity[i] = 0
	}
	for i := range slot.values.Watermark.State {
		slot.values.Watermark.State[i] = 0
	}
}

// isCumulativeDerivedFormat reports whether a format's slot values
// describe the entire preceding stream rather than one item alone. A
// watermark state at index i is the hash after every frame up to i, so
// slots of a cumulative format are valid only as one contiguous
// trajectory rooted at index 0: merging a later collector set over an
// earlier one must replace the format's whole slot set, never leave
// trailing states from the earlier trajectory attached under indices
// the new trajectory does not rewrite. Per-item formats (leaf, atom,
// compaction) keep ordinary merge semantics.
func isCumulativeDerivedFormat(format string) bool {
	return format == blobread.WatermarkSlotFormat
}

// AttachDerived merges consumer-collected derived values into this staged
// candidate before publication, so the decoded candidate and its derived
// values publish as ONE entry through the ordinary successful-turn receipt.
// Items align by slice position within each consumer format (the collector's
// own index space); lookup still requires exact format, index and frame
// equality, so a misaligned or mutated item simply never matches. The
// candidate's borrowed segments are never mutated: attached slots live on
// the candidate entry itself. The additional retained charge is reserved
// before any slot is stored; refusal leaves the candidate publishable
// without derived values. Attaching after Publish or Discard refuses.
// A set carrying a cumulative format (see isCumulativeDerivedFormat)
// replaces that format's whole slot set, dropping any trailing slots a
// previous longer collector left behind; other formats merge per key.
func (c *Candidate) AttachDerived(ctx context.Context, items []DerivedItem) bool {
	if c == nil || ctx.Err() != nil || len(items) == 0 {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	s, e := c.store, c.entry
	if s == nil || e == nil || !e.staged {
		return false
	}
	cumulative := make(map[string]bool)
	for _, item := range items {
		if isCumulativeDerivedFormat(item.Format) {
			cumulative[item.Format] = true
		}
	}
	merged := make(map[derivedKey]derivedSlot, len(e.attached)+len(items))
	for key, slot := range e.attached {
		if cumulative[key.format] {
			scrubSlot(slot)
			continue
		}
		merged[key] = slot
	}
	for i, item := range items {
		if len(item.Format) == 0 || len(item.Exact) == 0 || !hasDerivedValues(item.Values) {
			continue
		}
		key := derivedKey{format: item.Format, index: i}
		if old, replaced := merged[key]; replaced {
			scrubSlot(old)
		}
		merged[key] = cloneDerived(item)
	}
	var total int64
	for _, slot := range merged {
		total += derivedSlotCharge(slot)
	}
	s.mu.Lock()
	defer s.unlockAndClose()
	if !s.active || s.closed || ctx.Err() != nil {
		return false
	}
	delta := total - e.attachedBytes
	if delta > 0 {
		if !s.reserve(delta, 0, 0, s.cfg.Now()) {
			return false
		}
	} else if delta < 0 {
		s.release(-delta, 0, 0)
	}
	e.attached, e.attachedBytes = merged, total
	return true
}

func hasDerivedValues(v ItemValues) bool {
	return v.HasLeaf || v.HasAtom || v.HasCompaction || v.HasWatermark
}

// attachedSlot returns the attached slot for one consumer view, requiring
// exact frame equality like the segment-aligned slots.
func (e *entry) attachedSlot(index int, format string, exact []byte) (derivedSlot, bool) {
	slot, ok := e.attached[derivedKey{format: format, index: index}]
	if !ok || len(slot.exact) == 0 || !bytes.Equal(slot.exact, exact) {
		return derivedSlot{}, false
	}
	return slot, true
}
