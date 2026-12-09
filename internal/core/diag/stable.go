package diag

import (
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

// ValidateOrderedMetering reports whether ordered content passes the same
// shape and blob-read validation as OrderedMeteringSum without producing a digest.
func ValidateOrderedMetering(items []aipapi.Item, previousResponseID string) bool {
	return canonicaljson.ValidateMeteringCall(&aipapi.Call{Items: items, PreviousResponseID: previousResponseID})
}
