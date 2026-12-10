package source

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"hash"
	"io"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// WatermarkMemoFormat is the slot format identity for length-framed SHA-256
// midstates staged by source.Prepare. A staged slot is usable only under
// this format and an exact frame for the current item; the runtime adapter
// binds it to the leaf-1 prefixreuse memo slot.
const WatermarkMemoFormat = blobread.WatermarkSlotFormat

// WatermarkMemoLookup supplies staged watermark midstate bytes by exact
// frame. The runtime binds the leaf-1 RequestMemo to this interface;
// source itself stays free of runtime scope authority and never persists
// midstate bytes. The interface and its context carrier live in
// prefixreuse so core runtime can attach a lookup without importing this
// concrete feature package.
type WatermarkMemoLookup = blobread.WatermarkMemoLookup

// DerivedWatermarkItem is one collected watermark slot: the exact hashed
// frame for one item plus, when derivable, the serialized hash state and
// prefix sum immediately after that item's frame.
type DerivedWatermarkItem struct {
	Frame        []byte
	State        []byte
	Sum          [32]byte
	HasWatermark bool
}

// WatermarkMemo carries the request-local exact-input lookup into Prepare's
// watermark computation. It supplies hash midstates only: branch selection
// always comes from the actual persisted watermark, recomputed fresh, and
// capsule or branch decisions are never cached. A nil lookup (or a nil
// WatermarkMemo) is the ordinary cold path.
type WatermarkMemo struct {
	ctx     context.Context
	lookup  WatermarkMemoLookup
	collect bool
	closed  bool
	items   []DerivedWatermarkItem
}

// NewWatermarkMemo binds lookup to ctx for watermark preparation. With
// collect, every hashed item also records its frame and post-item midstate
// in item order for later staging under the leaf-1 candidate contract;
// collection is a single-trajectory-pass facility and records nothing when
// items arrive out of order.
func NewWatermarkMemo(ctx context.Context, lookup WatermarkMemoLookup, collect bool) *WatermarkMemo {
	return &WatermarkMemo{ctx: ctx, lookup: lookup, collect: collect}
}

// DerivedItems returns independent copies of the items recorded during
// collection, one per walked item in order. Elements without a derivable
// midstate carry no value, preserving alignment for later elements.
func (m *WatermarkMemo) DerivedItems() []DerivedWatermarkItem {
	if m == nil {
		return nil
	}
	out := make([]DerivedWatermarkItem, len(m.items))
	for i, item := range m.items {
		out[i] = DerivedWatermarkItem{
			Frame:        append([]byte(nil), item.Frame...),
			State:        append([]byte(nil), item.State...),
			Sum:          item.Sum,
			HasWatermark: item.HasWatermark,
		}
	}
	return out
}

// Close revokes the memo and closes the lookup when it implements
// io.Closer, dropping any runtime lease pin the lookup acquired.
func (m *WatermarkMemo) Close() {
	if m == nil {
		return
	}
	m.closed = true
	if c, ok := m.lookup.(io.Closer); ok {
		_ = c.Close()
	}
}

func (m *WatermarkMemo) lookupState(index int, frame []byte) (state []byte, sum [32]byte, ok bool) {
	if m == nil || m.closed || m.lookup == nil || m.ctx == nil {
		return nil, [32]byte{}, false
	}
	return m.lookup.WatermarkState(m.ctx, index, frame)
}

func (m *WatermarkMemo) recordItem(index int, item DerivedWatermarkItem) {
	if m == nil || !m.collect || m.closed || index != len(m.items) {
		return
	}
	m.items = append(m.items, item)
}

func (m *WatermarkMemo) resetItems() {
	if m == nil {
		return
	}
	m.items = nil
}

func marshalHashState(h hash.Hash) ([]byte, bool) {
	return blobread.MarshalHashState(h)
}

// resumeWatermarkMemo exact-matches every prefix item against a staged
// slot and, only when all frames match, the slots form one cumulative
// chain (each state is the hash after its own frame, chained from the
// empty hash), and the last slot's prefix sum equals the actual
// persisted watermark digest, restores an independent clone of that
// slot's hash state. Any mismatch, corrupt state, broken linkage, or
// sum disagreement reports miss so the caller recomputes the full
// watermark. Frame equality alone is never sufficient: a frame matches
// one item, while a midstate describes the entire preceding stream, so
// slots merged from different trajectories would otherwise validate
// individually yet resume a state for a prefix that never occurred.
func resumeWatermarkMemo(memo *WatermarkMemo, prefixItems []aipapi.Item, persistedDigest string) (hash.Hash, []DerivedWatermarkItem, bool) {
	if len(prefixItems) == 0 {
		return nil, nil, false
	}
	var collected []DerivedWatermarkItem
	if memo.collect {
		collected = make([]DerivedWatermarkItem, 0, len(prefixItems))
	}
	var lastState []byte
	var lastSum [32]byte
	for i, item := range prefixItems {
		frame, err := itemDigestFrame(item)
		if err != nil {
			return nil, nil, false
		}
		state, sum, ok := memo.lookupState(i, frame)
		if !ok {
			return nil, nil, false
		}
		if !verifyWatermarkLinkage(i, lastState, frame, state, sum) {
			return nil, nil, false
		}
		if memo.collect {
			collected = append(collected, DerivedWatermarkItem{
				Frame:        frame,
				State:        append([]byte(nil), state...),
				Sum:          sum,
				HasWatermark: true,
			})
		}
		lastState, lastSum = state, sum
	}
	if hex.EncodeToString(lastSum[:]) != persistedDigest {
		return nil, nil, false
	}
	h, ok := blobread.RestoreHashState(lastState)
	if !ok {
		return nil, nil, false
	}
	var restoredSum [32]byte
	copy(restoredSum[:], h.Sum(nil))
	if restoredSum != lastSum {
		return nil, nil, false
	}
	return h, collected, true
}

// verifyWatermarkLinkage proves one staged slot continues the cumulative
// chain: restoring the previous slot's state (or the empty hash for slot
// 0), feeding this item's exact frame, must reproduce this slot's sum
// and serialized state byte for byte. The hashed bytes are the frame
// already materialized for exact matching, so verification reads no
// additional input. Stored state bytes are never mutated: restoration
// clones through blobread.RestoreHashState.
func verifyWatermarkLinkage(index int, prevState, frame, state []byte, sum [32]byte) bool {
	var h hash.Hash
	if index == 0 {
		h = sha256.New()
	} else {
		restored, ok := blobread.RestoreHashState(prevState)
		if !ok {
			return false
		}
		h = restored
	}
	_, _ = h.Write(frame)
	var gotSum [32]byte
	copy(gotSum[:], h.Sum(nil))
	if gotSum != sum {
		return false
	}
	marshaled, ok := marshalHashState(h)
	return ok && bytes.Equal(marshaled, state)
}

// WithWatermarkMemoLookup returns a child context carrying the
// request-scoped watermark lookup. A nil parent is treated as
// [context.TODO]. The lookup is acquired lazily by its owner under current
// authoritative scope; attaching it never authorizes reuse by itself.
func WithWatermarkMemoLookup(ctx context.Context, lookup WatermarkMemoLookup) context.Context {
	return blobread.WithWatermarkMemoLookup(ctx, lookup)
}

// WatermarkMemoLookupFromContext returns the lookup attached with
// [WithWatermarkMemoLookup], if any. A nil ctx is tolerated.
func WatermarkMemoLookupFromContext(ctx context.Context) (WatermarkMemoLookup, bool) {
	return blobread.WatermarkMemoLookupFromContext(ctx)
}
