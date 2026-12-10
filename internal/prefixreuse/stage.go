package prefixreuse

import (
	"bytes"
	"context"
	"errors"
	"io"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/jsonshape"
)

// VerifiedBase is an accounting-owned pin over the verified prefix segments for
// one staging call. It holds no entry, lease, reader or authority reference; it
// reserves verifiedBaseBytes like a lease and must be released.
type VerifiedBase struct {
	store     *Store
	segs      []*segment
	items     int
	raw       int64
	dataBytes int64
	request   RequestID
	size      int64
	spans     int
	present   bool
}

// maxSegments bounds immutable segment chaining per entry. A candidate staged
// at the bound is flattened into one owned copy, so chain depth, lookup cost
// and retained metadata stay bounded while full copies stay amortized.
const maxSegments = 8

var errSegmentRange = errors.New("prefix reuse: segment range out of bounds")

// segment is an immutable run of complete history items shared by entries
// staged from the same verified prefix. base is the entry-logical raw offset of
// raw[0]; appended candidates never move existing bytes, so item spans stay
// exact. A segment is freed when its last referencing entry drops it.
//
// Raw bytes are heap-backed (raw) unless the owning store binds cache-owned
// slab extents, in which case group holds the sealed extent group and raw
// stays nil. bytes is the process charge for the segment payload (decoded
// heap metadata plus the raw charge); retained is the portion of bytes also
// charged against the retained sub-ceiling, zero on the heap path.
type segment struct {
	base     int64
	raw      []byte
	group    *spill.RetainedGroup
	items    []historyItem
	derived  []derivedSlot
	bytes    int64
	retained int64
	refs     int
}

func (e *entry) itemCount() int {
	n := 0
	for _, seg := range e.segs {
		n += len(seg.items)
	}
	return n
}

func (b *VerifiedBase) itemAt(i int) (historyItem, bool) { return itemAt(b.segs, i) }

func (b *VerifiedBase) decodedBytes() int64 {
	var n int64
	for _, seg := range b.segs {
		n += seg.decodedPortion()
	}
	return n
}

func itemAt(segs []*segment, i int) (historyItem, bool) {
	for _, seg := range segs {
		if i < len(seg.items) {
			return seg.items[i], true
		}
		i -= len(seg.items)
	}
	return historyItem{}, false
}

func (e *entry) rawSize() int64 {
	if n := len(e.segs); n > 0 {
		return e.segs[n-1].base + e.segs[n-1].rawLen()
	}
	return 0
}

func (seg *segment) rawLen() int64 {
	if seg.group != nil {
		return seg.group.Len()
	}
	return int64(len(seg.raw))
}

// rawPortion is the process charge carried by the raw bytes alone: the logical
// length on the heap path, the slab-rounded group charge when backed.
func (seg *segment) rawPortion() int64 {
	if seg.group != nil {
		return seg.retained
	}
	return int64(len(seg.raw))
}

func (seg *segment) decodedPortion() int64 { return seg.bytes - seg.rawPortion() }

func (seg *segment) bounds(off, length int64) bool {
	return off >= 0 && length >= 0 && off <= seg.rawLen() && length <= seg.rawLen()-off
}

// forEachSpan visits borrowed raw spans covering [off, off+length) without
// copying. The visitor must not retain the spans.
func (seg *segment) forEachSpan(off, length int64, visit func([]byte) error) error {
	if !seg.bounds(off, length) {
		return errSegmentRange
	}
	if length == 0 {
		return nil
	}
	if seg.group != nil {
		return seg.group.WithSpan(off, length, visit)
	}
	return visit(seg.raw[off : off+length])
}

func (seg *segment) writeAt(p []byte, off int64) (int, error) {
	if !seg.bounds(off, int64(len(p))) {
		return 0, errSegmentRange
	}
	if seg.group != nil {
		return seg.group.WriteAt(p, off)
	}
	return copy(seg.raw[off:], p), nil
}

// fillFrom copies exactly length bytes from src at srcOff into the segment at
// seg-relative dstOff, writing slab spans in place when backed so no heap
// copy of the retained bytes is made.
func (seg *segment) fillFrom(ctx context.Context, src io.ReaderAt, srcOff, dstOff, length int64) bool {
	if ctx.Err() != nil || src == nil || srcOff < 0 || !seg.bounds(dstOff, length) {
		return false
	}
	if seg.group == nil {
		_, err := io.ReadFull(io.NewSectionReader(src, srcOff, length), seg.raw[dstOff:dstOff+length])
		return err == nil
	}
	next := srcOff
	err := seg.group.WithWritableSpan(dstOff, length, func(span []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, err := io.ReadFull(io.NewSectionReader(src, next, int64(len(span))), span)
		if err == nil {
			next += int64(len(span))
		}
		return err
	})
	return err == nil
}

func (seg *segment) seal() bool {
	if seg.group == nil {
		return true
	}
	return seg.group.Seal() == nil
}

var errEqualMismatch = errors.New("prefix reuse: item mismatch")

// equalAt reports whether the current-request span byte-equals the segment
// range at seg-relative off, comparing borrowed spans without copying the
// retained bytes.
func (seg *segment) equalAt(ctx context.Context, src io.ReaderAt, span jsonshape.Span, off int64, scratch []byte) (bool, error) {
	if seg.group == nil {
		return equalItem(ctx, src, span, seg.raw[off:off+span.Length], scratch)
	}
	consumed := int64(0)
	err := seg.forEachSpan(off, span.Length, func(chunk []byte) error {
		for len(chunk) > 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			n := min(int64(len(scratch)), int64(len(chunk)))
			if _, err := io.ReadFull(io.NewSectionReader(src, span.Offset+consumed, n), scratch[:n]); err != nil {
				return err
			}
			if !bytes.Equal(scratch[:n], chunk[:n]) {
				return errEqualMismatch
			}
			consumed += n
			chunk = chunk[n:]
		}
		return nil
	})
	if errors.Is(err, errEqualMismatch) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// leadingPrefix reports how many whole segments cover the first limit items,
// the item count they cover and the entry-logical raw end of that prefix. A
// partially matched segment is never shared.
func (e *entry) leadingPrefix(limit int) (segs, items int, raw int64) {
	for _, seg := range e.segs {
		if items+len(seg.items) > limit {
			break
		}
		segs++
		items += len(seg.items)
		raw = seg.base + seg.rawLen()
	}
	return segs, items, raw
}

func (e *entry) cloneRaw() []byte {
	out := make([]byte, e.rawSize())
	for _, seg := range e.segs {
		offset := seg.base
		// Bounds were reserved at staging; a range failure cannot occur.
		_ = seg.forEachSpan(0, seg.rawLen(), func(span []byte) error {
			copy(out[offset:], span)
			offset += int64(len(span))
			return nil
		})
	}
	return out
}

// dropRefs withdraws one reference to every segment and returns the process
// and retained charges freed by the segments whose last reference dropped,
// plus the extent groups to close once the caller releases the store lock.
// Shared segments stay charged until their last reference drops them.
func dropRefs(segs []*segment) (processFreed, retainedFreed int64, groups []*spill.RetainedGroup) {
	for _, seg := range segs {
		seg.refs--
		if seg.refs > 0 {
			continue
		}
		processFreed += segmentBytes + seg.bytes
		retainedFreed += seg.retained
		scrubDerived(seg.derived)
		if seg.group != nil {
			groups = append(groups, seg.group)
		}
		seg.raw, seg.group, seg.items, seg.derived, seg.bytes, seg.retained = nil, nil, nil, nil, 0, 0
	}
	return processFreed, retainedFreed, groups
}

// dropSegments withdraws this entry's references to its immutable segments and
// returns the bytes actually released, including the entry's pointer slots.
// Shared segments stay charged until their last referencing entry drops them.
func dropSegments(e *entry) (processFreed, retainedFreed int64, groups []*spill.RetainedGroup) {
	processFreed, retainedFreed, groups = dropRefs(e.segs)
	processFreed += int64(len(e.segs)) * segmentPtrBytes
	processFreed += e.attachedBytes
	for _, slot := range e.attached {
		scrubSlot(slot)
	}
	e.attached, e.attachedBytes = nil, 0
	e.segs, e.dataBytes = nil, 0
	return processFreed, retainedFreed, groups
}

func spanBytes(spans []jsonshape.Span) (int64, bool) {
	var n int64
	for _, span := range spans {
		var ok bool
		n, ok = checkedAdd(n, span.Length)
		if !ok {
			return 0, false
		}
	}
	return n, true
}
