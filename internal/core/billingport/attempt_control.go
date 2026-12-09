package billingport

import (
	"context"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/economics"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

// AttemptControl is the logic-free runtime seam for the optional FS1 attempt
// attachment. The binding adapter supplies one complete implementation or nil.
type AttemptControl interface {
	Authorize(context.Context, AttemptAuthorizationInput) (AttemptAuthorizationResult, error)
	RegisterWork(context.Context, AccountWorkInput, context.CancelCauseFunc) (func(), error)
	SealCall(context.Context, FundingCallSealInput) error
	RecordDisposition(context.Context, SendDispositionInput) error
}

// AttemptExposureHandle is the neutral admitted root exposure identity.
type AttemptExposureHandle struct {
	StoreID, BillingCallID, ExposureID, QuoteID string
}

// AttemptAuthorizationInput carries the runtime's trusted attempt facts.
type AttemptAuthorizationInput struct {
	Subject               metering.SubjectRef
	AccountID             string
	SendOrdinal           int64
	RootExposure          AttemptExposureHandle
	ExpectedRootAdmission string
	Scope                 scope.PrincipalScopeView
	Backend, Model        string
	RequestDigest         string
	InputCeiling          economics.RouteOutputBound
	CatalogOutputCeiling  economics.RouteOutputBound
	TransmittedOutputCap  economics.RouteOutputBound
	OutputCapEnforced     bool
	Multiplicity          int
	EconomicProfileID     string
	ProviderAccountRef    string
}

// AttemptSendIdentity is the retained physical-send identity; amounts stay private.
type AttemptSendIdentity struct {
	StoreID, AccountID, CallID, BLegID string
	SendOrdinal                        int64
	MaterialID, RequestDigest          string
	GrantID, State, ProviderAccountRef string
}

// AttemptAuthorizationResult is one first-commit verdict with its retained send.
type AttemptAuthorizationResult struct {
	GrantID        string
	Fresh          bool
	Epoch          int64
	FundingVersion int64
	Send           AttemptSendIdentity
}

// AccountWorkInput registers request-scoped cancellation under trusted identity.
type AccountWorkInput struct {
	StoreID, AccountID string
	Scope              scope.PrincipalScopeView
	BillingCallID      string
	BLegID             string
}

// FundingCallSealInput freezes one call's terminal outcome and expected B-legs.
type FundingCallSealInput struct {
	StoreID, AccountID, CallID string
	Outcome                    string
	ExpectedBLegIDs            []string
}

// SendDispositionInput is one terminal physical-send transition.
type SendDispositionInput struct {
	StoreID, AccountID, CallID, BLegID string
	SendOrdinal                        int64
	State, EvidenceKey, ReasonCode     string
}
