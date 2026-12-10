package prefixreuse

import (
	"bytes"
	"context"
	"encoding/binary"
	"strings"
	"unsafe"
)

// LeafValue is one exact metering leaf: the length and sum of its original
// preimage frame.
type LeafValue struct {
	Length int64
	Sum    [32]byte
}

// AtomValue is one exact normalized atom identity.
type AtomValue struct{ Identity []byte }

// CompactionValue holds the exact per-item compaction facts.
type CompactionValue struct {
	Hash            [32]byte
	RuneCount       int64
	ToolCallCount   int64
	StartMarkerMask uint64
}

// WatermarkValue holds one serialized SHA-256 midstate at a verified complete
// item boundary plus the prefix sum at that boundary. State is sensitive.
type WatermarkValue struct {
	State []byte
	Sum   [32]byte
}

// ItemValues is the fixed set of consumer-typed pure values for one item.
// A slot is usable only when its Has flag is set.
type ItemValues struct {
	Leaf          LeafValue
	HasLeaf       bool
	Atom          AtomValue
	HasAtom       bool
	Compaction    CompactionValue
	HasCompaction bool
	Watermark     WatermarkValue
	HasWatermark  bool
}

// DerivedItem is one staged item: the format identity, the exact consumed
// input snapshot and the pure values derived from it.
type DerivedItem struct {
	Format string
	Exact  []byte
	Values ItemValues
}

// ExactField is one field of an exact consumed-input snapshot. Present
// distinguishes an absent field from a present empty one.
type ExactField struct {
	Present bool
	Data    []byte
}

// CurrentItemView is the consumer-owned current input for one item position.
// Exact is the framed exact snapshot (see FrameExactInput); a fingerprint,
// hash, client ID or slice identity is never a substitute.
type CurrentItemView struct {
	Index  int
	Format string
	Exact  []byte
}

type derivedSlot struct {
	format string
	exact  []byte
	values ItemValues
}

const derivedSlotBytes = int64(unsafe.Sizeof(derivedSlot{}))

// FrameExactInput length-frames fields so field order, presence and split
// points are all part of the snapshot. The result is privately owned.
func FrameExactInput(fields ...ExactField) []byte {
	var buf []byte
	var tmp [binary.MaxVarintLen64]byte
	for _, f := range fields {
		if f.Present {
			buf = append(buf, 1)
		} else {
			buf = append(buf, 0)
		}
		n := binary.PutUvarint(tmp[:], uint64(len(f.Data)))
		buf = append(buf, tmp[:n]...)
		buf = append(buf, f.Data...)
	}
	return buf
}

func cloneSlotBytes(b []byte) []byte {
	if b == nil {
		return nil
	}
	out := make([]byte, len(b))
	copy(out, b)
	return out
}

func cloneItemValues(v ItemValues) ItemValues {
	if v.HasAtom {
		v.Atom.Identity = cloneSlotBytes(v.Atom.Identity)
	} else {
		v.Atom.Identity = nil
	}
	if v.HasWatermark {
		v.Watermark.State = cloneSlotBytes(v.Watermark.State)
	} else {
		v.Watermark.State = nil
	}
	return v
}

func cloneDerived(item DerivedItem) derivedSlot {
	return derivedSlot{format: strings.Clone(item.Format), exact: cloneSlotBytes(item.Exact), values: cloneItemValues(item.Values)}
}

func cloneSlot(slot derivedSlot) derivedSlot {
	return derivedSlot{format: strings.Clone(slot.format), exact: cloneSlotBytes(slot.exact), values: cloneItemValues(slot.values)}
}

func derivedBytes(items []DerivedItem) (int64, bool) {
	var n int64
	for _, item := range items {
		add := derivedSlotBytes + int64(len(item.Format)) + int64(len(item.Exact))
		if item.Values.HasAtom {
			add += int64(len(item.Values.Atom.Identity))
		}
		if item.Values.HasWatermark {
			add += int64(len(item.Values.Watermark.State))
		}
		var ok bool
		if n, ok = checkedAdd(n, add); !ok {
			return 0, false
		}
	}
	return n, true
}

func scrubDerived(slots []derivedSlot) {
	for i := range slots {
		for j := range slots[i].exact {
			slots[i].exact[j] = 0
		}
		for j := range slots[i].values.Atom.Identity {
			slots[i].values.Atom.Identity[j] = 0
		}
		for j := range slots[i].values.Watermark.State {
			slots[i].values.Watermark.State[j] = 0
		}
	}
}

// derivedAt returns the slot for one flat item position across segments.
// Slots align exactly like history items: one per position, in order.
func (e *entry) derivedAt(index int) (derivedSlot, bool) {
	if index < 0 {
		return derivedSlot{}, false
	}
	for _, seg := range e.segs {
		if index < len(seg.derived) {
			return seg.derived[index], true
		}
		index -= len(seg.derived)
	}
	return derivedSlot{}, false
}

func setSegmentDerived(seg *segment, items []DerivedItem) {
	if items == nil {
		return
	}
	seg.derived = make([]derivedSlot, len(items))
	for i, item := range items {
		seg.derived[i] = cloneDerived(item)
	}
}

// VerifiedItem binds one request memo to one matched item position.
type VerifiedItem struct {
	memo     *RequestMemo
	index    int
	format   string
	attached bool
}

// RequestMemo is the request-local exact-input proof bound to one lease.
// It is valid only while its lease is live and its scope proof rechecks.
type RequestMemo struct {
	lease   *Lease
	request RequestID
	closed  bool
}

// RequestMemo binds a memo to this lease after rechecking current scope.
func (l *Lease) RequestMemo(ctx context.Context, in ProbeInput) (*RequestMemo, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.guard(ctx, in, false) {
		return nil, false
	}
	return &RequestMemo{lease: l, request: l.request}, true
}

// Close revokes the memo. The owning lease stays caller-managed.
func (m *RequestMemo) Close() {
	if m == nil || m.lease == nil {
		return
	}
	m.lease.mu.Lock()
	m.closed = true
	m.lease.mu.Unlock()
}

// MatchItem revalidates the actual current input snapshot against the
// stored snapshot for the item position, under current scope proof. The
// comparison is exact byte equality of the framed input plus format and
// position; never a fingerprint, hash, client ID or slice identity.
func (m *RequestMemo) MatchItem(ctx context.Context, current CurrentItemView) (VerifiedItem, bool) {
	if m == nil || m.lease == nil {
		return VerifiedItem{}, false
	}
	l := m.lease
	l.mu.Lock()
	defer l.mu.Unlock()
	if m.closed || !l.guard(ctx, ProbeInput{Request: m.request}, false) {
		return VerifiedItem{}, false
	}
	slot, ok := l.entry.derivedAt(current.Index)
	if ok && len(slot.exact) > 0 && slot.format == current.Format && bytes.Equal(slot.exact, current.Exact) {
		return VerifiedItem{memo: m, index: current.Index, format: current.Format}, true
	}
	if _, ok := l.entry.attachedSlot(current.Index, current.Format, current.Exact); ok {
		return VerifiedItem{memo: m, index: current.Index, format: current.Format, attached: true}, true
	}
	return VerifiedItem{}, false
}

// Values returns an independent copy of the values for a matched item, so
// caller mutation of the result cannot corrupt the stored slot.
func (m *RequestMemo) Values(item VerifiedItem) (ItemValues, bool) {
	if m == nil || m.lease == nil || item.memo != m {
		return ItemValues{}, false
	}
	l := m.lease
	l.mu.Lock()
	defer l.mu.Unlock()
	if m.closed || l.store == nil || l.entry == nil {
		return ItemValues{}, false
	}
	if item.attached {
		slot, ok := l.entry.attached[derivedKey{format: item.format, index: item.index}]
		if !ok {
			return ItemValues{}, false
		}
		return cloneItemValues(slot.values), true
	}
	slot, ok := l.entry.derivedAt(item.index)
	if !ok {
		return ItemValues{}, false
	}
	return cloneItemValues(slot.values), true
}

// ValuesFor matches the current view and returns its values in one step.
// Building the view from the actual current input at call time is the
// revalidation point for any mutation since decode.
func (m *RequestMemo) ValuesFor(ctx context.Context, current CurrentItemView) (ItemValues, bool) {
	item, ok := m.MatchItem(ctx, current)
	if !ok {
		return ItemValues{}, false
	}
	return m.Values(item)
}

func scrubBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// StageDerived stages post-decode canonical items with derived values. The
// entry carries no verified raw wire history and never authorizes decoder
// resume; publication still requires the host's successful-turn receipt.
func (s *Store) StageDerived(ctx context.Context, in ProbeInput, items []DerivedItem) (*Candidate, bool) {
	if ctx.Err() != nil || in.Request == (RequestID{}) || len(items) == 0 {
		return nil, false
	}
	n, ok := derivedBytes(items)
	if !ok {
		return nil, false
	}
	c, ok := s.stage(ctx, in, stageSpec{own: true, heapOnly: true, heapBytes: n})
	if !ok {
		return nil, false
	}
	complete := false
	defer func() {
		if !complete {
			c.Discard()
		}
	}()
	seg := c.entry.segs[len(c.entry.segs)-1]
	setSegmentDerived(seg, items)
	if ctx.Err() != nil || !seg.seal() {
		return nil, false
	}
	complete = true
	return c, true
}

// StageDecodedWithDerived is StageDecoded plus per-item derived values,
// reserved in the same single stage reservation.
func (s *Store) StageDecodedWithDerived(ctx context.Context, in ProbeInput, current HistoryView, decoded []DecodedItem, derived []DerivedItem) (*Candidate, bool) {
	if len(derived) != len(decoded) {
		return nil, false
	}
	return s.stageDecoded(ctx, in, current, decoded, derived)
}

// StageDecodedFromWithDerived is StageDecodedFrom plus per-item derived
// values. The verified prefix keeps its stored slots exactly; only the
// suffix slots are taken from derived.
func (s *Store) StageDecodedFromWithDerived(ctx context.Context, in ProbeInput, current HistoryView, decoded []DecodedItem, base *VerifiedBase, derived []DerivedItem) (*Candidate, bool) {
	if len(derived) != len(decoded) {
		return nil, false
	}
	return s.stageDecodedFrom(ctx, in, current, decoded, base, derived)
}
