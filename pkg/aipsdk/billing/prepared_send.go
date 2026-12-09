package billing

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/economics"
)

var (
	// ErrPreparedSendRefused is the base class of a financial refusal that
	// happens before any provider inference call. A supported adapter must make
	// zero SDK/HTTP inference calls after observing it.
	ErrPreparedSendRefused = errors.New("billing: prepared send refused")
	// ErrPreparedSendReplay identifies a second prepare for a send identity that
	// was already authorized (or is still being authorized) in this attempt.
	// Replay never mints a replacement permission to send.
	ErrPreparedSendReplay = errors.New("billing: prepared send already authorized")
	// ErrPreparedSendIdentity identifies a receipt or disposition that does not
	// name the send this attempt owner issued.
	ErrPreparedSendIdentity = errors.New("billing: prepared-send identity mismatch")
	// ErrPreparedSendNotDispatched is the positive no-send proof an adapter
	// issues at its own pre-send boundary. It is a strictly stronger claim than
	// ErrPreparedSendRefused: not merely "the proxy refused", but "this attempt
	// was refused before the code path that performs its provider POST, and no
	// POST can happen for this attempt afterwards".
	//
	// It remains inside the ErrPreparedSendRefused class, so an adapter that
	// returns it keeps the existing terminal prepared-send classification (a
	// failover would be a second attempt, not a replay of this refusal).
	//
	// Contract — fail-closed in the direction that matters:
	//   - An adapter MUST return it only from a check that provably precedes its
	//     inference POST, inside a branch that ends the attempt.
	//   - An adapter that cannot show that MUST NOT return it. Its refusal stays
	//     an ordinary ErrPreparedSendRefused, and the call is held.
	//   - The runtime never synthesizes it. An absent attestation, an unknown
	//     error, a non-conforming adapter that dispatched, and any error that
	//     does not carry this exact sentinel in its chain all count as a
	//     possible dispatch.
	//
	// `internal/archtest` allowlists the functions permitted to construct it.
	ErrPreparedSendNotDispatched = fmt.Errorf("%w: adapter refused before its provider send", ErrPreparedSendRefused)
)

// PreparedSendInput carries the bounded final request facts one supported
// adapter supplies immediately before a provider inference call. It contains no
// price, account balance, credential or canonical estimate; the runtime supplies
// and fixes every trusted financial identity around it.
type PreparedSendInput struct {
	Backend              string                     `json:"backend"`
	Model                string                     `json:"model"`
	EconomicProfileID    string                     `json:"economic_profile_id"`
	RequestDigest        string                     `json:"request_digest"`
	InputCeiling         economics.RouteOutputBound `json:"input_ceiling"`
	CatalogOutputCeiling economics.RouteOutputBound `json:"catalog_output_ceiling"`
	TransmittedOutputCap economics.RouteOutputBound `json:"transmitted_output_cap"`
	OutputCapEnforced    bool                       `json:"output_cap_enforced"`
	Multiplicity         int                        `json:"multiplicity"`
	ProviderAccountRef   string                     `json:"provider_account_ref"`
}

// Validate requires complete, finite final facts and refuses an unbounded shape.
func (in PreparedSendInput) Validate() error {
	if err := attemptRef("prepared-send backend", in.Backend); err != nil {
		return fmt.Errorf("%w: %w", ErrPreparedSendRefused, err)
	}
	if err := attemptRef("prepared-send model", in.Model); err != nil {
		return fmt.Errorf("%w: %w", ErrPreparedSendRefused, err)
	}
	if err := attemptRef("prepared-send economic profile", in.EconomicProfileID); err != nil {
		return fmt.Errorf("%w: %w", ErrPreparedSendRefused, err)
	}
	if err := validatePayloadHash("prepared-send request digest", in.RequestDigest); err != nil {
		return fmt.Errorf("%w: %v", ErrPreparedSendRefused, err)
	}
	if err := in.InputCeiling.Validate(); err != nil {
		return wrapValidationError(ErrPreparedSendRefused, "prepared-send input ceiling", err)
	}
	if !in.InputCeiling.Present {
		return fmt.Errorf("%w: a present input ceiling is required", ErrPreparedSendRefused)
	}
	if err := in.CatalogOutputCeiling.Validate(); err != nil {
		return wrapValidationError(ErrPreparedSendRefused, "prepared-send catalog output ceiling", err)
	}
	if err := in.TransmittedOutputCap.Validate(); err != nil {
		return wrapValidationError(ErrPreparedSendRefused, "prepared-send transmitted output cap", err)
	}
	if !in.CatalogOutputCeiling.Present && !in.TransmittedOutputCap.Present {
		return fmt.Errorf("%w: a catalog or transmitted output bound is required", ErrPreparedSendRefused)
	}
	if !in.TransmittedOutputCap.Present && in.OutputCapEnforced {
		return fmt.Errorf("%w: enforced status requires a transmitted cap", ErrPreparedSendRefused)
	}
	if in.Multiplicity != 1 {
		return fmt.Errorf("%w: multiplicity %d is unsupported", ErrPreparedSendRefused, in.Multiplicity)
	}
	if err := attemptRef("prepared-send provider account reference", in.ProviderAccountRef); err != nil {
		return fmt.Errorf("%w: %w", ErrPreparedSendRefused, err)
	}
	return nil
}

// PreparedSendReceipt is the owner-issued evidence that exactly one send
// identity was authorized. Token is an opaque owner-local identity, not a
// bearer credential, and it never authorizes another account, call or attempt.
type PreparedSendReceipt struct {
	StoreID       string `json:"store_id"`
	AccountID     string `json:"account_id"`
	CallID        string `json:"call_id"`
	BLegID        string `json:"b_leg_id"`
	SendOrdinal   int64  `json:"send_ordinal"`
	RequestDigest string `json:"request_digest"`
	Token         string `json:"token"`
}

// Validate requires complete store-scoped receipt identity.
func (r PreparedSendReceipt) Validate() error {
	for name, value := range map[string]string{
		"receipt store_id": r.StoreID, "receipt account_id": r.AccountID,
		"receipt call_id": r.CallID, "receipt b_leg_id": r.BLegID, "receipt token": r.Token,
	} {
		if err := attemptRef(name, value); err != nil {
			return fmt.Errorf("%w: %w", ErrPreparedSendIdentity, err)
		}
	}
	if r.SendOrdinal <= 0 {
		return fmt.Errorf("%w: receipt send ordinal must be positive", ErrPreparedSendIdentity)
	}
	if err := validatePayloadHash("receipt request digest", r.RequestDigest); err != nil {
		return fmt.Errorf("%w: %v", ErrPreparedSendIdentity, err)
	}
	return nil
}

// PreparedSendDisposition is one truthful terminal transition for the send a
// receipt names.
type PreparedSendDisposition struct {
	State       SendDispositionState `json:"state"`
	EvidenceKey string               `json:"evidence_key,omitempty"`
	ReasonCode  string               `json:"reason_code,omitempty"`
}

// Validate enforces the closed S03 terminal-send vocabulary and the proof
// required by the existing BF305 store authority: evidenced and proven_unpaid
// name immutable evidence, repair_required names its fixed reason.
func (d PreparedSendDisposition) Validate() error {
	switch d.State {
	case SendDispositionEvidencePending:
		// Liability remains; the terminal path lacks durable usable evidence.
	case SendDispositionEvidenced, SendDispositionProvenUnpaid:
		if strings.TrimSpace(d.EvidenceKey) == "" {
			return fmt.Errorf("%w: %s disposition requires immutable evidence", ErrPreparedSendRefused, d.State)
		}
	case SendDispositionRepairRequired:
		if strings.TrimSpace(d.ReasonCode) == "" {
			return fmt.Errorf("%w: a repair_required disposition requires a reason", ErrPreparedSendRefused)
		}
	default:
		return fmt.Errorf("%w: unsupported prepared-send disposition %q", ErrPreparedSendRefused, d.State)
	}
	for name, value := range map[string]string{"evidence key": d.EvidenceKey, "reason code": d.ReasonCode} {
		if value == "" {
			continue
		}
		if err := attemptRef("prepared-send "+name, value); err != nil {
			return fmt.Errorf("%w: %w", ErrPreparedSendRefused, err)
		}
	}
	return nil
}

// PreparedSendControl is the request-scoped owner the runtime installs beside
// the prepared-input observer. It is implemented behind the neutral
// billingport attempt-control seam; this package evaluates no money.
type PreparedSendControl interface {
	PrepareSend(context.Context, PreparedSendInput) (PreparedSendReceipt, error)
	RecordSendDisposition(context.Context, PreparedSendReceipt, PreparedSendDisposition) error
}

type preparedSendControlKey struct{}

// WithPreparedSendControl attaches the request-scoped prepared-send owner. A
// nil control is the legacy/no-FS1 value and leaves the context unchanged.
func WithPreparedSendControl(ctx context.Context, control PreparedSendControl) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if control == nil {
		return ctx
	}
	return context.WithValue(ctx, preparedSendControlKey{}, control)
}

func preparedSendControlFrom(ctx context.Context) (PreparedSendControl, bool) {
	if ctx == nil {
		return nil, false
	}
	control, ok := ctx.Value(preparedSendControlKey{}).(PreparedSendControl)
	return control, ok && control != nil
}

// BeforePreparedSend obtains the one permission for a physical send from the
// attached owner. Absence is the legacy/no-FS1 no-op; an FS1 runtime never opens
// a prepared-send backend without installing the owner.
func BeforePreparedSend(ctx context.Context, in PreparedSendInput) (PreparedSendReceipt, error) {
	control, ok := preparedSendControlFrom(ctx)
	if !ok {
		return PreparedSendReceipt{}, nil
	}
	if err := in.Validate(); err != nil {
		return PreparedSendReceipt{}, err
	}
	receipt, err := control.PrepareSend(ctx, in)
	if err != nil {
		return PreparedSendReceipt{}, err
	}
	if err := receipt.Validate(); err != nil {
		return PreparedSendReceipt{}, fmt.Errorf("%w: %w", ErrPreparedSendRefused, err)
	}
	return receipt, nil
}

// RecordPreparedSendDisposition records one truthful terminal transition through
// the same request-scoped owner that issued the receipt.
func RecordPreparedSendDisposition(ctx context.Context, receipt PreparedSendReceipt, disposition PreparedSendDisposition) error {
	control, ok := preparedSendControlFrom(ctx)
	if !ok {
		return nil
	}
	if err := receipt.Validate(); err != nil {
		return err
	}
	if err := disposition.Validate(); err != nil {
		return err
	}
	return control.RecordSendDisposition(ctx, receipt, disposition)
}
