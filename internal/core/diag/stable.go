package diag

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"strings"
	"time"

	"github.com/aiproxer/aiproxer/internal/canonicaljson"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

const stableTimestampBase = 1715620000

// StableCallToken returns a deterministic fingerprint for a canonical call.
// The token is stable across process runs for the same call content.
func StableCallToken(call *aipapi.Call) string {
	return StableCallTokenFromSum(StableCallSum(call))
}

// StableCallTokenFromSum returns a deterministic fingerprint for an already-computed
// canonical call sum.
func StableCallTokenFromSum(sum [32]byte) string {
	return hex.EncodeToString(sum[:8])
}

// RequestCallID preserves an explicit call ID or creates a correlation ID for a
// new logical request. It does not identify requests by their content.
func RequestCallID(explicit string) string {
	return requestCallID(explicit, func() [8]byte {
		var entropy [8]byte
		_, _ = rand.Read(entropy[:])
		return entropy
	})
}

func requestCallID(explicit string, random func() [8]byte) string {
	if id := strings.TrimSpace(explicit); id != "" {
		return id
	}
	entropy := random()
	return "call_" + hex.EncodeToString(entropy[:])
}

// StableCallID returns the caller-provided ID when present, otherwise a
// deterministic call-derived identifier. Use RequestCallID for request correlation.
func StableCallID(call *aipapi.Call) string {
	if call != nil {
		if id := strings.TrimSpace(call.ID); id != "" {
			return id
		}
	}
	return StableCallIDFromSum("", StableCallSum(call))
}

// StableCallIDFromSum returns explicitID when present, otherwise a deterministic
// call-derived identifier derived from sum.
func StableCallIDFromSum(explicitID string, sum [32]byte) string {
	if id := strings.TrimSpace(explicitID); id != "" {
		return id
	}
	return "call_" + StableCallTokenFromSum(sum)
}

// StableUnix returns a deterministic Unix timestamp derived from the call.
// It is intentionally stable across runs so wire fallbacks stay reproducible.
func StableUnix(call *aipapi.Call) int64 {
	return StableUnixFromSum(StableCallSum(call))
}

// StableUnixFromSum returns a deterministic Unix timestamp derived from an
// already-computed canonical call sum.
// It is intentionally stable across runs so wire fallbacks stay reproducible.
func StableUnixFromSum(sum [32]byte) int64 {
	// Keep the value in a recent-looking range while staying deterministic.
	offset := int64(binary.BigEndian.Uint32(sum[:4]) % 86_400)
	return stableTimestampBase + offset
}

// StableTime returns a deterministic UTC timestamp derived from the call.
func StableTime(call *aipapi.Call) time.Time {
	return StableTimeFromSum(StableCallSum(call))
}

// StableTimeFromSum returns a deterministic UTC timestamp derived from an
// already-computed canonical call sum.
func StableTimeFromSum(sum [32]byte) time.Time {
	return time.Unix(StableUnixFromSum(sum), 0).UTC()
}

// StableCallSum returns the canonical SHA-256 identity digest for call.
func StableCallSum(call *aipapi.Call) [32]byte {
	if call == nil {
		return [32]byte{}
	}
	sum, _ := canonicaljson.SumCall(call, false)
	return sum
}

// OrderedMeteringSum fingerprints the ordered content and continuation parent
// in the v2 internal metering domain, without requiring inline raw fields to be
// representable in canonical JSON.
// A false result means content could not be fingerprinted, e.g. a bad blob.
func OrderedMeteringSum(items []aipapi.Item, previousResponseID string) ([32]byte, bool) {
	return canonicaljson.SumCall(&aipapi.Call{Items: items, PreviousResponseID: previousResponseID}, true)
}

// OrderedLeafMemoFormat is the slot format identity for ordered metering
// text leaves staged by OrderedLeafMemo collection. A staged slot is usable
// only under this format and an exact frame for the current leaf encounter;
// the runtime adapter binds it to the leaf-1 prefixreuse memo slot.
const OrderedLeafMemoFormat = "metering/ordered-leaf/v2"

// OrderedLeafLookup supplies staged ordered metering leaf values by exact
// frame. The runtime binds the leaf-1 RequestMemo to this interface; diag
// itself stays free of the prefixreuse import.
type OrderedLeafLookup interface {
	// OrderedLeaf returns the staged (length, sum) leaf for the metering
	// text leaf at encounter index with the given exact frame, and whether
	// a usable staged leaf exists.
	OrderedLeaf(ctx context.Context, index int, frame []byte) (length int64, sum [32]byte, ok bool)
}

// DerivedOrderedLeafItem is one collected ordered leaf slot: the exact
// frame and, when derivable, its (length, sum) leaf value.
type DerivedOrderedLeafItem struct {
	Frame   []byte
	Length  int64
	Sum     [32]byte
	HasLeaf bool
}

// OrderedLeafMemo carries the request-local exact-input lookup into
// OrderedMeteringSumWithMemo. It supplies metering text-leaf values only:
// outer framing, raw carriers, counts and the continuation parent are
// encoded fresh from the current call on every invocation. A nil lookup
// (or a nil OrderedLeafMemo) is the ordinary cold path. Collection records
// every resolved leaf in encounter order for later staging; it records
// nothing during pure validation, which never receives a memo.
type OrderedLeafMemo struct {
	ctx     context.Context
	lookup  OrderedLeafLookup
	collect bool
	items   []DerivedOrderedLeafItem
}

// NewOrderedLeafMemo binds lookup to ctx for ordered metering sums. With
// collect, every resolved leaf also records its frame and value in
// encounter order for later staging under the leaf-1 candidate contract;
// collection is a single-pass facility and records nothing when leaves
// arrive out of order.
func NewOrderedLeafMemo(ctx context.Context, lookup OrderedLeafLookup, collect bool) *OrderedLeafMemo {
	return &OrderedLeafMemo{ctx: ctx, lookup: lookup, collect: collect}
}

// DerivedItems returns the items recorded during collection, one per
// resolved leaf in encounter order.
func (m *OrderedLeafMemo) DerivedItems() []DerivedOrderedLeafItem {
	if m == nil {
		return nil
	}
	out := make([]DerivedOrderedLeafItem, len(m.items))
	for i, item := range m.items {
		out[i] = DerivedOrderedLeafItem{
			Frame:   append([]byte(nil), item.Frame...),
			Length:  item.Length,
			Sum:     item.Sum,
			HasLeaf: item.HasLeaf,
		}
	}
	return out
}

// MeteringLeaf implements canonicaljson.MeteringLeafLookup for
// OrderedMeteringSumWithMemo.
func (m *OrderedLeafMemo) MeteringLeaf(ctx context.Context, index int, frame []byte) (int64, [32]byte, bool) {
	if m == nil || m.lookup == nil {
		return 0, [32]byte{}, false
	}
	if ctx == nil {
		ctx = m.ctx
	}
	if ctx == nil {
		return 0, [32]byte{}, false
	}
	return m.lookup.OrderedLeaf(ctx, index, frame)
}

// RecordMeteringLeaf implements canonicaljson.MeteringLeafRecorder.
func (m *OrderedLeafMemo) RecordMeteringLeaf(index int, frame []byte, length int64, sum [32]byte) {
	if m == nil || !m.collect || index != len(m.items) {
		return
	}
	m.items = append(m.items, DerivedOrderedLeafItem{
		Frame:   append([]byte(nil), frame...),
		Length:  length,
		Sum:     sum,
		HasLeaf: true,
	})
}

// OrderedMeteringSumWithMemo is OrderedMeteringSum with an optional
// exact-leaf memo. A nil memo is the ordinary cold computation and produces
// a bit-identical sum.
func OrderedMeteringSumWithMemo(items []aipapi.Item, previousResponseID string, memo *OrderedLeafMemo) ([32]byte, bool) {
	if memo == nil {
		return OrderedMeteringSum(items, previousResponseID)
	}
	return canonicaljson.SumCallWithMeteringLeaves(memo.ctx, &aipapi.Call{Items: items, PreviousResponseID: previousResponseID}, true, memo)
}

// ValidateOrderedMetering reports whether ordered content passes the same
// shape and blob-read validation as OrderedMeteringSum without producing a digest.
func ValidateOrderedMetering(items []aipapi.Item, previousResponseID string) bool {
	return canonicaljson.ValidateMeteringCall(&aipapi.Call{Items: items, PreviousResponseID: previousResponseID})
}
