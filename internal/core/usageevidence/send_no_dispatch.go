package usageevidence

import (
	"fmt"
	"strings"
	"time"
)

// SendNoDispatchVersionV1 is the only carrier encoding this build understands.
// An unknown version is never treated as provenance.
const SendNoDispatchVersionV1 = 1

// SendNoDispatchReasonPreparedSendRefused is the only refusal the runtime may
// attest: the attempt was refused before the code path that performs its
// provider send.
const SendNoDispatchReasonPreparedSendRefused = "prepared_send_refused"

// SendNoDispatchRecord is the immutable, append-only proof that one B-leg was
// refused before any provider I/O.
//
// Two shapes are indistinguishable in the durable usage evidence today: a B-leg
// the runtime really refused before its provider send, and the synthetic
// never_started placeholder the admin no-charge repair appends for an expected
// B-leg it cannot find. Both are usage_leg_records rows with
// Outcome=never_started, Surfaced=no and an unavailable-evidence projection, and
// the call-scoped DispatchAttestation names no B-leg at all, so neither the leg
// content nor the attestation can separate them.
//
// This record is the separate carrier that does. Only the runtime refusal path
// writes it, at the moment the adapter issues its positive pre-send refusal; no
// operator command constructs one, so the placeholder cannot forge it. It is
// identity-bound to (store, call, B-leg, send ordinal), carries its own proof
// identity so it cannot be transplanted onto another send, and moves no money by
// itself.
type SendNoDispatchRecord struct {
	StoreID, AccountID string
	CallID             BillingCallID
	ALegID, BLegID     string
	// SendOrdinal is the owner-issued send ordinal this refusal ended, or 0 when
	// the B-leg was refused before any send identity existed. It is part of the
	// key: a B-leg can never accumulate a second independent record.
	SendOrdinal int64
	// BackendID, ProviderID and ModelID are the runtime's own attempt identity,
	// so a record always names the adapter that refused.
	BackendID, ProviderID, ModelID string
	// ReasonCode is the closed refusal vocabulary, never operator text.
	ReasonCode string
	// RecordedAt is the runtime observation time, not an operator opinion.
	RecordedAt time.Time
	// Version is the carrier encoding.
	Version int
	// ProofID binds this record to its exact frozen identity.
	ProofID string
}

// SendNoDispatchReason reports whether code is the closed runtime vocabulary.
func SendNoDispatchReason(code string) bool {
	return code == SendNoDispatchReasonPreparedSendRefused
}

// SendNoDispatchProofID is the domain-separated digest binding one record to its
// frozen store/account/call/A-leg/B-leg/backend/provider/model/reason identity and
// its send ordinal. It is not a signature: authenticity comes from the
// runtime-only writer.
func SendNoDispatchProofID(record SendNoDispatchRecord) string {
	var c canonicalWriter
	c.string("send-no-dispatch:v1")
	c.string(record.StoreID)
	c.string(record.AccountID)
	c.string(record.CallID.String())
	c.string(record.ALegID)
	c.string(record.BLegID)
	c.string(record.BackendID)
	c.string(record.ProviderID)
	c.string(record.ModelID)
	c.string(record.ReasonCode)
	c.u64(uint64(record.SendOrdinal))
	return digest(c.bytes())
}

// SealSendNoDispatch fixes the version and proof identity of one runtime record.
// The runtime refusal path is the only producer; no operator repair path calls it.
func SealSendNoDispatch(record SendNoDispatchRecord) (SendNoDispatchRecord, error) {
	record.BLegID = strings.TrimSpace(record.BLegID)
	record.ALegID = strings.TrimSpace(record.ALegID)
	record.Version = SendNoDispatchVersionV1
	record.ProofID = SendNoDispatchProofID(record)
	if err := record.Validate(); err != nil {
		return SendNoDispatchRecord{}, err
	}
	return record, nil
}

// Validate fails closed on any shape that cannot prove one B-leg refusal.
func (r SendNoDispatchRecord) Validate() error {
	if strings.TrimSpace(r.StoreID) == "" || strings.TrimSpace(r.AccountID) == "" {
		return fmt.Errorf("%w: send no-dispatch store and account identity are required", ErrInvalidRecord)
	}
	if err := r.CallID.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidRecord, err)
	}
	if strings.TrimSpace(r.ALegID) == "" || strings.TrimSpace(r.BLegID) == "" {
		return fmt.Errorf("%w: send no-dispatch A-leg and B-leg identity are required", ErrInvalidRecord)
	}
	if strings.Contains(r.BLegID, ":") {
		return fmt.Errorf("%w: B-leg identity must not contain ':'", ErrInvalidRecord)
	}
	if strings.TrimSpace(r.BackendID) == "" || strings.TrimSpace(r.ProviderID) == "" || strings.TrimSpace(r.ModelID) == "" {
		return fmt.Errorf("%w: send no-dispatch attempt identity is required", ErrInvalidRecord)
	}
	if r.SendOrdinal < 0 {
		return fmt.Errorf("%w: send ordinal cannot be negative", ErrInvalidRecord)
	}
	if !SendNoDispatchReason(r.ReasonCode) {
		return fmt.Errorf("%w: send no-dispatch reason %q is outside the runtime vocabulary", ErrInvalidRecord, r.ReasonCode)
	}
	if r.RecordedAt.IsZero() {
		return fmt.Errorf("%w: send no-dispatch observation time is required", ErrInvalidRecord)
	}
	if r.Version != SendNoDispatchVersionV1 {
		return fmt.Errorf("%w: unsupported send no-dispatch version %d", ErrInvalidRecord, r.Version)
	}
	if r.ProofID != SendNoDispatchProofID(r) {
		return fmt.Errorf("%w: send no-dispatch proof names another observation", ErrInvalidRecord)
	}
	return nil
}
