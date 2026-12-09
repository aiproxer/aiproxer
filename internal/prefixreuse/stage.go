package prefixreuse

import "github.com/aiproxer/aiproxer/internal/jsonshape"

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

// segment is an immutable run of complete history items shared by entries
// staged from the same verified prefix. base is the entry-logical raw offset of
// raw[0]; appended candidates never move existing bytes, so item spans stay
// exact. A segment is freed when its last referencing entry drops it.
type segment struct {
	base  int64
	raw   []byte
	items []historyItem
	bytes int64
	refs  int
}

func (e *entry) itemCount() int {
	n := 0
	for _, seg := range e.segs {
		n += len(seg.items)
	}
	return n
}

func (b *VerifiedBase) itemAt(i int) (historyItem, bool) { return itemAt(b.segs, i) }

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
		return e.segs[n-1].base + int64(len(e.segs[n-1].raw))
	}
	return 0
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
		raw = seg.base + int64(len(seg.raw))
	}
	return segs, items, raw
}

func (e *entry) cloneRaw() []byte {
	out := make([]byte, e.rawSize())
	for _, seg := range e.segs {
		copy(out[seg.base:], seg.raw)
	}
	return out
}

// segmentCharge covers a segment's retained header and payload.
func segmentCharge(seg *segment) int64 { return segmentBytes + seg.bytes }

// dropRefs withdraws one reference to every segment and returns the charge
// freed by the segments whose last reference dropped. Callers hold the store
// lock; shared segments stay charged until their last reference drops them.
func dropRefs(segs []*segment) int64 {
	var freed int64
	for _, seg := range segs {
		seg.refs--
		if seg.refs > 0 {
			continue
		}
		freed += segmentCharge(seg)
		seg.raw, seg.items, seg.bytes = nil, nil, 0
	}
	return freed
}

// dropSegments withdraws this entry's references to its immutable segments and
// returns the bytes actually released, including the entry's pointer slots.
// Shared segments stay charged until their last referencing entry drops them.
func dropSegments(e *entry) int64 {
	freed := int64(len(e.segs))*segmentPtrBytes + dropRefs(e.segs)
	e.segs, e.dataBytes = nil, 0
	return freed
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
