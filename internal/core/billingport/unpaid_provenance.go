package billingport

import (
	"context"
	"errors"
	"strconv"
)

// UnpaidProvenance is the opaque claim that an approved producer positively
// proved one physical funded send accrued no provider charge.
//
// Every field is unexported, so no package outside this one can name a non-zero
// value: the only way to obtain one is the single mint below, which the
// repository's architecture tests restrict to the one owner-approved producer.
// A reconstructed literal therefore proves nothing, and the zero value is
// always "no claim".
//
// The value carries identity, never money. It names one send and one producer
// label; it holds no provider, price, account, credential or outcome fact, and
// it authorizes nothing on its own. Whether a given producer label is approved
// is a financial-policy decision that belongs to the money implementation, not
// to this port.
type UnpaidProvenance struct {
	// producer is the closed label of the source that made the claim.
	producer string
	// callID, bLegID and sendOrdinal bind the claim to exactly one physical send,
	// so a claim for another send can never be read as proof for this one.
	callID, bLegID string
	sendOrdinal    int64
}

// UnpaidProducerPreGenerationAuthRejection labels the one approved unpaid
// source: an explicit provider authentication/authorization rejection observed
// before generation, at the adapter's own pre-send boundary.
const UnpaidProducerPreGenerationAuthRejection = "pre_generation_auth_rejection"

// preGenerationAuthRejectionKeyPrefix is the durable evidence-key prefix that
// source writes. The key is rejection class plus send ordinal, and carries no
// credential identity.
const preGenerationAuthRejectionKeyPrefix = "provider_auth_invalid:v1:"

// errUnpaidProvenanceIdentity refuses a claim or key that cannot name one send.
var errUnpaidProvenanceIdentity = errors.New("billingport: unpaid provenance requires call, b-leg and a positive send ordinal")

// PreGenerationAuthRejectionProvenance mints the claim for one physical send.
//
// internal/archtest allowlists every production reference to this function to
// the approved producer, so a new caller is a reviewed decision rather than a
// silent second unpaid source.
func PreGenerationAuthRejectionProvenance(callID, bLegID string, sendOrdinal int64) (UnpaidProvenance, error) {
	if callID == "" || bLegID == "" || sendOrdinal <= 0 {
		return UnpaidProvenance{}, errUnpaidProvenanceIdentity
	}
	return UnpaidProvenance{
		producer:    UnpaidProducerPreGenerationAuthRejection,
		callID:      callID,
		bLegID:      bLegID,
		sendOrdinal: sendOrdinal,
	}, nil
}

// PreGenerationAuthRejectionEvidenceKey is the durable evidence key that source
// writes for one send ordinal. The producer and the financial seam both read the
// canonical value here, so the two cannot drift into different spellings.
func PreGenerationAuthRejectionEvidenceKey(sendOrdinal int64) (string, error) {
	if sendOrdinal <= 0 {
		return "", errUnpaidProvenanceIdentity
	}
	return preGenerationAuthRejectionKeyPrefix + strconv.FormatInt(sendOrdinal, 10), nil
}

// Present reports whether the value carries any claim at all.
func (p UnpaidProvenance) Present() bool { return p.producer != "" }

// Producer returns the source label, empty when there is no claim.
func (p UnpaidProvenance) Producer() string { return p.producer }

// Names reports whether the claim is about exactly this physical send. It
// compares identity only and decides nothing about whether the source is
// approved.
func (p UnpaidProvenance) Names(callID, bLegID string, sendOrdinal int64) bool {
	return p.callID == callID && p.bLegID == bLegID && p.sendOrdinal == sendOrdinal
}

type unpaidProvenanceContextKey struct{}

// WithUnpaidProvenance carries one claim on the context the disposition travels
// on, using the same request-scoped pattern as the prepared-input observer. A
// nil context and an absent claim both leave the claim unset.
func WithUnpaidProvenance(ctx context.Context, claim UnpaidProvenance) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if !claim.Present() {
		return ctx
	}
	return context.WithValue(ctx, unpaidProvenanceContextKey{}, claim)
}

// UnpaidProvenanceFrom returns the carried claim, and false when none is set.
func UnpaidProvenanceFrom(ctx context.Context) (UnpaidProvenance, bool) {
	if ctx == nil {
		return UnpaidProvenance{}, false
	}
	claim, ok := ctx.Value(unpaidProvenanceContextKey{}).(UnpaidProvenance)
	return claim, ok && claim.Present()
}
