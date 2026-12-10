package checkpoint

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"strconv"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// BillableLeafMemoFormat is the slot format identity for billable v2 leaves
// staged by BillableLeafMemo collection. A staged slot is usable only under
// this format and an exact frame for the current leaf; the runtime adapter
// binds it to the leaf-1 prefixreuse memo slot.
const BillableLeafMemoFormat = "metering/checkpoint/billable-leaf/v2"

// BillableLeafLookup supplies staged billable leaf values by exact frame.
// The runtime binds the leaf-1 RequestMemo to this interface; checkpoint
// itself stays free of the prefixreuse import.
type BillableLeafLookup interface {
	// BillableLeaf returns the staged (length, sum) leaf for the billable
	// leaf at ordinal index with the given exact frame, and whether a
	// usable staged leaf exists.
	BillableLeaf(ctx context.Context, index int, frame []byte) (length int64, sum [32]byte, ok bool)
}

// DerivedBillableLeafItem is one collected billable leaf slot: the exact
// frame and, when derivable, its (length, sum) leaf value.
type DerivedBillableLeafItem struct {
	Frame   []byte
	Length  int64
	Sum     [32]byte
	HasLeaf bool
}

// BillableLeafMemo carries the request-local exact-input lookup into the
// billable v2 fingerprint. It supplies per-part leaf values only: message
// and part counts, roles, kinds, reasoning fields, the ordered-region sum,
// tools and options are framed fresh from the current call on every
// invocation, so a changed leading count invalidates nothing silently and
// needs no cumulative-state screening. A nil lookup (or a nil
// BillableLeafMemo) is the ordinary cold path. The memo is consulted only
// where a comparison fingerprint is actually consumed (FreezeBillableWithMemo
// and the exposed backend freeze); pure validation paths never receive one.
type BillableLeafMemo struct {
	ctx     context.Context
	lookup  BillableLeafLookup
	collect bool
	ordered *diag.OrderedLeafMemo
	items   []DerivedBillableLeafItem
}

// NewBillableLeafMemo binds lookup to ctx for billable freezes. With
// collect, every resolved leaf also records its frame and value in write
// order for later staging under the leaf-1 candidate contract; collection
// is a single-pass facility and records nothing when leaves arrive out of
// order.
func NewBillableLeafMemo(ctx context.Context, lookup BillableLeafLookup, collect bool) *BillableLeafMemo {
	return &BillableLeafMemo{ctx: ctx, lookup: lookup, collect: collect}
}

// WithOrderedMemo attaches the ordered-region memo used for the ordered
// sum embedded in the billable preimage, and returns the memo for chaining.
func (m *BillableLeafMemo) WithOrderedMemo(ordered *diag.OrderedLeafMemo) *BillableLeafMemo {
	if m != nil {
		m.ordered = ordered
	}
	return m
}

// DerivedItems returns the items recorded during collection, one per
// resolved leaf in write order. Elements without a derivable leaf carry no
// value, preserving alignment for later elements.
func (m *BillableLeafMemo) DerivedItems() []DerivedBillableLeafItem {
	if m == nil {
		return nil
	}
	out := make([]DerivedBillableLeafItem, len(m.items))
	for i, item := range m.items {
		out[i] = DerivedBillableLeafItem{
			Frame:   append([]byte(nil), item.Frame...),
			Length:  item.Length,
			Sum:     item.Sum,
			HasLeaf: item.HasLeaf,
		}
	}
	return out
}

func (m *BillableLeafMemo) record(index int, item DerivedBillableLeafItem) {
	if m == nil || !m.collect || index != len(m.items) {
		return
	}
	m.items = append(m.items, item)
}

type billableExactField struct {
	present bool
	data    []byte
}

// frameBillableExactFields length-frames fields so field order, presence
// and split points are part of the snapshot. The encoding matches the
// leaf-1 prefixreuse framed snapshot and the consumer-local copies in
// conversationprojection and canonicaljson.
func frameBillableExactFields(fields []billableExactField) []byte {
	var buf []byte
	var tmp [binary.MaxVarintLen64]byte
	for _, f := range fields {
		if f.present {
			buf = append(buf, 1)
		} else {
			buf = append(buf, 0)
		}
		n := binary.PutUvarint(tmp[:], uint64(len(f.data)))
		buf = append(buf, tmp[:n]...)
		buf = append(buf, f.data...)
	}
	return buf
}

// billableLeafFrame frames every input one billable leaf sum consumes: the
// leaf class (text or content), blob presence, the inline payload bytes, or
// for a blob the current extent length and its verified digest (via
// blobread, never the declared digest alone).
func billableLeafFrame(class string, blobPresent bool, inline []byte, blobLen int64, blobSum [32]byte) []byte {
	fields := []billableExactField{
		{present: true, data: []byte(class)},
		{present: blobPresent},
	}
	if blobPresent {
		fields = append(fields,
			billableExactField{},
			billableExactField{present: true, data: []byte(strconv.FormatInt(blobLen, 10))},
			billableExactField{present: true, data: blobSum[:]},
		)
	} else {
		fields = append(fields,
			billableExactField{present: true, data: inline},
			billableExactField{},
			billableExactField{},
		)
	}
	return frameBillableExactFields(fields)
}

// billableLeafState resolves billable v2 part leaves in write order. The
// ordinal advances once per leaf (text leaf, then content leaf, per part),
// binding each staged slot to its write position; the memo itself proves
// the exact payload behind the leaf.
type billableLeafState struct {
	memo *BillableLeafMemo
	next int
}

func (s *billableLeafState) resolve(index int, frame []byte, wantLen int64, cold func() (int64, [32]byte)) (int64, [32]byte) {
	if s.memo != nil && s.memo.lookup != nil && s.memo.ctx != nil {
		if gotLen, sum, ok := s.memo.lookup.BillableLeaf(s.memo.ctx, index, frame); ok && gotLen == wantLen {
			s.memo.record(index, DerivedBillableLeafItem{Frame: frame, Length: gotLen, Sum: sum, HasLeaf: true})
			return gotLen, sum
		}
	}
	coldLen, coldSum := cold()
	s.memo.record(index, DerivedBillableLeafItem{Frame: frame, Length: coldLen, Sum: coldSum, HasLeaf: true})
	return coldLen, coldSum
}

func (s *billableLeafState) textLeaf(p aipapi.Part) (int64, [32]byte, error) {
	index := s.next
	s.next++
	if p.TextBlob == nil {
		length := int64(len(p.Text))
		if s.memo == nil {
			return length, blobread.DigestText(p.Text), nil
		}
		frame := billableLeafFrame("text", false, []byte(p.Text), 0, [32]byte{})
		length, sum := s.resolve(index, frame, length, func() (int64, [32]byte) {
			return length, blobread.DigestText(p.Text)
		})
		return length, sum, nil
	}
	sum, err := blobread.Digest(p.TextBlob)
	if err != nil {
		s.memo.record(index, DerivedBillableLeafItem{})
		return 0, [32]byte{}, err
	}
	length := p.TextBlob.Len()
	if s.memo == nil {
		return length, sum, nil
	}
	frame := billableLeafFrame("text", true, nil, length, sum)
	length, sum = s.resolve(index, frame, length, func() (int64, [32]byte) { return length, sum })
	return length, sum, nil
}

func (s *billableLeafState) contentLeaf(p aipapi.Part) (int64, [32]byte, error) {
	index := s.next
	s.next++
	if p.ContentBlob == nil {
		length := int64(len(p.Content))
		if s.memo == nil {
			return length, sha256.Sum256(p.Content), nil
		}
		frame := billableLeafFrame("content", false, p.Content, 0, [32]byte{})
		length, sum := s.resolve(index, frame, length, func() (int64, [32]byte) {
			return length, sha256.Sum256(p.Content)
		})
		return length, sum, nil
	}
	sum, err := blobread.Digest(p.ContentBlob)
	if err != nil {
		s.memo.record(index, DerivedBillableLeafItem{})
		return 0, [32]byte{}, err
	}
	length := p.ContentBlob.Len()
	if s.memo == nil {
		return length, sum, nil
	}
	frame := billableLeafFrame("content", true, nil, length, sum)
	length, sum = s.resolve(index, frame, length, func() (int64, [32]byte) { return length, sum })
	return length, sum, nil
}
