package billing

import "errors"

// FinancialDenialCode is a closed, content-free financial refusal category.
type FinancialDenialCode string

const (
	FinancialInsufficientFunds     FinancialDenialCode = "insufficient_funds"
	FinancialAccountingUnavailable FinancialDenialCode = "accounting_unavailable"
	FinancialUnsupportedEconomics  FinancialDenialCode = "unsupported_economics"
	FinancialAccountFrozen         FinancialDenialCode = "account_frozen"
	// FinancialSpendLimitExceeded is a scoped spend-limit refusal. It is a
	// distinct neutral category because frontends map it to their
	// protocol-legal payment-required error, not to a balance denial.
	FinancialSpendLimitExceeded FinancialDenialCode = "spend_limit_exceeded"
)

var (
	ErrInsufficientFunds     = errors.New("billing: insufficient funds")
	ErrAccountingUnavailable = errors.New("billing: accounting unavailable")
	ErrUnsupportedEconomics  = errors.New("billing: unsupported economics")
	ErrAccountFrozen         = errors.New("billing: account frozen")
	// ErrSpendLimitExceeded preserves the spend-limit refusal identity through
	// the neutral category boundary. It carries no scope value.
	ErrSpendLimitExceeded = errors.New("billing: spend limit exceeded")
)

// FinancialDenial carries a safe category while retaining a private diagnostic
// cause for errors.Is/As. Frontends must select fixed messages by identity, not
// render Cause or a caller-supplied Code. It contains no account identity or
// raw balance; optional affordability facts require an authoritative admission
// transaction and trusted request scope, not a subsequent read.
type FinancialDenial struct {
	Code  FinancialDenialCode
	Cause error
	// Detail is optional advisory data for the trusted request scope only.
	// It is not spending authority and is never appended to Error or wire text.
	Detail *FinancialDenialDetail
}

// ReservationCatalogFirst explains that reducing a client cap need not reduce
// the catalog-first commitment. The optional token allowance is advisory only.
const ReservationCatalogFirst = "catalog_first"

// FinancialDenialDetail carries safe, detached facts from the failed admission.
// Raw balance/floor, account identities and private tariffs are not disclosed.
type FinancialDenialDetail struct {
	Currency                   string `json:"currency"`
	AvailableNano              int64  `json:"available_nano"`
	CommitmentsNano            int64  `json:"commitments_nano"`
	RequiredNano               int64  `json:"required_nano"`
	AffordableCompletionTokens *int64 `json:"affordable_completion_tokens,omitempty"`
	Reservation                string `json:"reservation,omitempty"`
}

func (e *FinancialDenial) Error() string {
	if e != nil {
		switch e.Code {
		case FinancialInsufficientFunds:
			return ErrInsufficientFunds.Error()
		case FinancialAccountingUnavailable:
			return ErrAccountingUnavailable.Error()
		case FinancialUnsupportedEconomics:
			return ErrUnsupportedEconomics.Error()
		case FinancialAccountFrozen:
			return ErrAccountFrozen.Error()
		case FinancialSpendLimitExceeded:
			return ErrSpendLimitExceeded.Error()
		}
	}
	return "billing: financial operation denied"
}

func (e *FinancialDenial) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// Is matches only the documented reason identities. Unknown codes never
// become a client-facing message or a recognized financial refusal.
func (e *FinancialDenial) Is(target error) bool {
	if e == nil {
		return false
	}
	switch e.Code {
	case FinancialInsufficientFunds:
		return target == ErrInsufficientFunds
	case FinancialAccountingUnavailable:
		return target == ErrAccountingUnavailable
	case FinancialUnsupportedEconomics:
		return target == ErrUnsupportedEconomics
	case FinancialAccountFrozen:
		return target == ErrAccountFrozen
	case FinancialSpendLimitExceeded:
		return target == ErrSpendLimitExceeded
	default:
		return false
	}
}
