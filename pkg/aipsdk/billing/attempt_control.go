package billing

import (
	"context"
	"errors"
	"fmt"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/economics"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

var (
	// ErrInvalidAttemptControl identifies a malformed attempt attachment or DTO.
	ErrInvalidAttemptControl = errors.New("billing: invalid attempt control")
	// ErrMissingAttemptControl identifies a non-nil attachment with an absent callback.
	ErrMissingAttemptControl = errors.New("billing: attempt control callback is required")
	// ErrAttemptControlMismatch identifies an attempt whose trusted identity differs.
	ErrAttemptControlMismatch = errors.New("billing: attempt control identity does not match the trusted attempt")
	// ErrRegistrationContextEnded is the opt-in registration result for work
	// that ended solely because the supplied context ended. A conforming
	// producer returns this exact value, unwrapped, only when the same context
	// has a non-nil Err and no financial denial or independent failure needs
	// reporting. Wrappers forward only the exact sentinel while that context
	// remains ended; they never infer it from a bare context error or promote a
	// wrapped/joined value. An acquiring producer releases its registration
	// before returning an error, or transfers its idempotent unregister;
	// (nil, err) is valid when nothing was acquired or it was already released.
	ErrRegistrationContextEnded = errors.New("billing: registration context ended")
)

// AttemptControl is the optional FS1 attachment; nil keeps version-1 legacy behavior.
type AttemptControl struct {
	Authorize func(context.Context, AttemptAuthorizationInput) (AttemptAuthorizationResult, error)
	// RegisterWork registers request-scoped work and returns its idempotent
	// unregister. A producer may return ErrRegistrationContextEnded, unwrapped,
	// only when the supplied context ended and no financial or independent
	// failure needs reporting; it releases registration internally before an
	// error or transfers the unregister to the first receiver.
	RegisterWork      func(context.Context, AccountWorkInput, context.CancelCauseFunc) (func(), error)
	SealCall          func(context.Context, FundingCallSealInput) error
	RecordDisposition func(context.Context, SendDispositionInput) error
}

// Validate rejects an incomplete non-nil attachment; nil is the legacy value.
func (c *AttemptControl) Validate() error {
	if c == nil {
		return nil
	}
	for name, callback := range map[string]any{
		"authorize":          c.Authorize,
		"register work":      c.RegisterWork,
		"seal call":          c.SealCall,
		"record disposition": c.RecordDisposition,
	} {
		if isNilValue(callback) {
			return fmt.Errorf("%w: %w: %s", ErrInvalidAttemptControl, ErrMissingAttemptControl, name)
		}
	}
	return nil
}

// AttemptAuthorizationInput carries the neutral facts one physical send must bind.
type AttemptAuthorizationInput struct {
	Subject               metering.SubjectRef        `json:"subject"`
	AccountID             string                     `json:"account_id"`
	SendOrdinal           int64                      `json:"send_ordinal"`
	RootExposure          ExposureHandle             `json:"root_exposure"`
	ExpectedRootAdmission string                     `json:"expected_root_admission"`
	Scope                 scope.PrincipalScopeView   `json:"scope"`
	Backend               string                     `json:"backend"`
	Model                 string                     `json:"model"`
	RequestDigest         string                     `json:"request_digest"`
	InputCeiling          economics.RouteOutputBound `json:"input_ceiling"`
	CatalogOutputCeiling  economics.RouteOutputBound `json:"catalog_output_ceiling"`
	TransmittedOutputCap  economics.RouteOutputBound `json:"transmitted_output_cap"`
	OutputCapEnforced     bool                       `json:"output_cap_enforced"`
	Multiplicity          int                        `json:"multiplicity"`
	EconomicProfileID     string                     `json:"economic_profile_id"`
	ProviderAccountRef    string                     `json:"provider_account_ref"`
}

// Validate requires complete identity, a final digest and finite token facts.
func (in AttemptAuthorizationInput) Validate() error {
	if in.Subject.Kind != metering.SubjectBLeg {
		return fmt.Errorf("%w: attempt subject must be a b-leg", ErrInvalidAttemptControl)
	}
	if err := in.Subject.Validate(); err != nil {
		return wrapValidationError(ErrInvalidAttemptControl, "subject", err)
	}
	if err := attemptRef("attempt account_id", in.AccountID); err != nil {
		return err
	}
	if in.SendOrdinal <= 0 {
		return fmt.Errorf("%w: send ordinal must be positive", ErrInvalidAttemptControl)
	}
	if err := in.RootExposure.Validate(); err != nil {
		return wrapValidationError(ErrInvalidAttemptControl, "root exposure", err)
	}
	if in.RootExposure.StoreID != in.Subject.StoreID || in.RootExposure.BillingCallID != in.Subject.BillingCallID {
		return fmt.Errorf("%w: root exposure does not name the attempt store/call", ErrInvalidAttemptControl)
	}
	if err := attemptRef("expected root admission", in.ExpectedRootAdmission); err != nil {
		return err
	}
	if in.ExpectedRootAdmission != in.RootExposure.ExposureID {
		return fmt.Errorf("%w: expected root admission differs from the supplied exposure handle", ErrInvalidAttemptControl)
	}
	if !in.Scope.PrincipalID.IsKnown() {
		return fmt.Errorf("%w: trusted customer scope with known principal required", ErrInvalidAttemptControl)
	}
	if err := attemptRef("attempt backend", in.Backend); err != nil {
		return err
	}
	if err := attemptRef("attempt model", in.Model); err != nil {
		return err
	}
	if err := validatePayloadHash("attempt request digest", in.RequestDigest); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidAttemptControl, err)
	}
	if err := in.InputCeiling.Validate(); err != nil {
		return wrapValidationError(ErrInvalidAttemptControl, "input ceiling", err)
	}
	if !in.InputCeiling.Present {
		return fmt.Errorf("%w: a present input ceiling is required", ErrInvalidAttemptControl)
	}
	if err := in.CatalogOutputCeiling.Validate(); err != nil {
		return wrapValidationError(ErrInvalidAttemptControl, "catalog output ceiling", err)
	}
	if err := in.TransmittedOutputCap.Validate(); err != nil {
		return wrapValidationError(ErrInvalidAttemptControl, "transmitted output cap", err)
	}
	if !in.CatalogOutputCeiling.Present && !in.TransmittedOutputCap.Present {
		return fmt.Errorf("%w: a catalog or transmitted output bound is required", ErrInvalidAttemptControl)
	}
	if !in.TransmittedOutputCap.Present && in.OutputCapEnforced {
		return fmt.Errorf("%w: enforced status requires a transmitted cap", ErrInvalidAttemptControl)
	}
	if in.Multiplicity != 1 {
		return fmt.Errorf("%w: multiplicity %d is unsupported", ErrInvalidAttemptControl, in.Multiplicity)
	}
	if err := attemptRef("economic profile id", in.EconomicProfileID); err != nil {
		return err
	}
	if err := attemptRef("provider account reference", in.ProviderAccountRef); err != nil {
		return err
	}
	return nil
}

// AttemptSendIdentity is the retained physical-send identity; amounts stay private.
type AttemptSendIdentity struct {
	StoreID            string `json:"store_id"`
	AccountID          string `json:"account_id"`
	CallID             string `json:"call_id"`
	BLegID             string `json:"b_leg_id"`
	SendOrdinal        int64  `json:"send_ordinal"`
	MaterialID         string `json:"material_id"`
	RequestDigest      string `json:"request_digest"`
	GrantID            string `json:"grant_id"`
	State              string `json:"state"`
	ProviderAccountRef string `json:"provider_account_ref"`
}

// AttemptAuthorizationResult is one first-commit verdict with its retained send.
type AttemptAuthorizationResult struct {
	GrantID        string              `json:"grant_id"`
	Fresh          bool                `json:"fresh"`
	Epoch          int64               `json:"epoch"`
	FundingVersion int64               `json:"funding_version"`
	Send           AttemptSendIdentity `json:"send"`
}

// MatchesInput proves the result retains exactly the trusted attempt identity.
func (r AttemptAuthorizationResult) MatchesInput(in AttemptAuthorizationInput) bool {
	return r.GrantID != "" && r.Send.GrantID == r.GrantID &&
		r.Send.StoreID == in.Subject.StoreID &&
		r.Send.AccountID == in.AccountID &&
		r.Send.CallID == in.Subject.BillingCallID &&
		r.Send.BLegID == in.Subject.BLegID &&
		r.Send.SendOrdinal == in.SendOrdinal &&
		r.Send.RequestDigest == in.RequestDigest &&
		r.Send.ProviderAccountRef == in.ProviderAccountRef
}

// AccountWorkInput registers request-scoped cancellation under trusted identity.
type AccountWorkInput struct {
	StoreID       string                   `json:"store_id"`
	AccountID     string                   `json:"account_id"`
	Scope         scope.PrincipalScopeView `json:"scope"`
	BillingCallID string                   `json:"billing_call_id,omitempty"`
	BLegID        string                   `json:"b_leg_id,omitempty"`
}

// FundingCallSealInput freezes one call's terminal outcome and expected B-leg set.
type FundingCallSealInput struct {
	StoreID         string          `json:"store_id"`
	AccountID       string          `json:"account_id"`
	CallID          string          `json:"call_id"`
	Outcome         TerminalOutcome `json:"outcome"`
	ExpectedBLegIDs []string        `json:"expected_b_leg_ids"`
}

// SendDispositionState is the closed S03 terminal-send vocabulary.
type SendDispositionState string

const (
	SendDispositionEvidencePending SendDispositionState = "evidence_pending"
	SendDispositionEvidenced       SendDispositionState = "evidenced"
	SendDispositionProvenUnpaid    SendDispositionState = "proven_unpaid"
	SendDispositionRepairRequired  SendDispositionState = "repair_required"
)

// SendDispositionInput records one truthful terminal transition for a physical send.
type SendDispositionInput struct {
	StoreID     string               `json:"store_id"`
	AccountID   string               `json:"account_id"`
	CallID      string               `json:"call_id"`
	BLegID      string               `json:"b_leg_id"`
	SendOrdinal int64                `json:"send_ordinal"`
	State       SendDispositionState `json:"state"`
	EvidenceKey string               `json:"evidence_key,omitempty"`
	ReasonCode  string               `json:"reason_code,omitempty"`
}

func attemptRef(name, value string) error {
	if err := validateRef(name, value, MaxIdentityBytes); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidAttemptControl, err)
	}
	return nil
}
