package billing_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/economics"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

// validAttemptAuthorizationInput is one complete, accepted physical-send
// authorization input; the cases below plant a single offending field.
func validAttemptAuthorizationInput(t *testing.T) billing.AttemptAuthorizationInput {
	t.Helper()
	in := billing.AttemptAuthorizationInput{
		Subject:               validBLegSubject(),
		AccountID:             "acct-1",
		SendOrdinal:           1,
		RootExposure:          billing.ExposureHandle{StoreID: testStore, BillingCallID: testCall, ExposureID: "exp-1", QuoteID: "q-1"},
		ExpectedRootAdmission: "exp-1",
		Scope:                 validScope(),
		Backend:               "backend-a",
		Model:                 "model-a",
		RequestDigest:         strings.Repeat("a", 64),
		InputCeiling:          economics.RouteOutputBound{Tokens: 900, Present: true},
		CatalogOutputCeiling:  economics.RouteOutputBound{Tokens: 128, Present: true},
		TransmittedOutputCap:  economics.RouteOutputBound{Tokens: 64, Present: true},
		OutputCapEnforced:     true,
		Multiplicity:          1,
		EconomicProfileID:     "profile-a",
		ProviderAccountRef:    "provider-acct",
	}
	if err := in.Validate(); err != nil {
		t.Fatalf("fixture attempt authorization input: %v", err)
	}
	return in
}

func TestBillingValueObjectsPreserveNestedPublicCauses(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		validate func(t *testing.T) error
		outer    error
		cause    error
	}{
		"admission subject": {
			validate: func(t *testing.T) error {
				admission := identityAdmissionInput()
				admission.Subject = metering.SubjectRef{}
				return admission.Validate()
			},
			outer: billing.ErrInvalidAdmission,
			cause: metering.ErrInvalidSubject,
		},
		"admission quote": {
			validate: func(t *testing.T) error {
				admission := identityAdmissionInput()
				admission.Quote.Version = 0
				return admission.Validate()
			},
			outer: billing.ErrInvalidAdmission,
			cause: economics.ErrInvalidQuote,
		},
		"admission execution limit": {
			validate: func(t *testing.T) error {
				admission := identityAdmissionInput()
				admission.ExecutionLimits = []economics.Limit{{Name: "max-output", Value: 100, Unit: " token"}}
				return admission.Validate()
			},
			outer: billing.ErrInvalidAdmission,
			cause: economics.ErrInvalidQuote,
		},
		"admission unit reservation": {
			validate: func(t *testing.T) error {
				admission := identityAdmissionInput()
				admission.UnitReservations = []economics.UnitBound{{
					Unit:    metering.UnitToken,
					Amount:  &metering.Decimal{Coefficient: "1", Scale: 255},
					Present: true,
				}}
				return admission.Validate()
			},
			outer: billing.ErrInvalidAdmission,
			cause: metering.ErrInvalidDecimal,
		},
		"attempt control subject": {
			validate: func(t *testing.T) error {
				in := validAttemptAuthorizationInput(t)
				in.Subject = metering.SubjectRef{Kind: metering.SubjectBLeg}
				return in.Validate()
			},
			outer: billing.ErrInvalidAttemptControl,
			cause: metering.ErrInvalidSubject,
		},
		"attempt control root exposure": {
			validate: func(t *testing.T) error {
				in := validAttemptAuthorizationInput(t)
				in.RootExposure.ExposureID = ""
				return in.Validate()
			},
			outer: billing.ErrInvalidAttemptControl,
			cause: billing.ErrInvalidAdmission,
		},
		"terminal subject": {
			validate: func(t *testing.T) error {
				env := validEnvelope(t)
				env.Subject = metering.SubjectRef{Kind: metering.SubjectBLeg, StoreID: testStore}
				return env.Validate()
			},
			outer: billing.ErrInvalidTerminal,
			cause: metering.ErrInvalidSubject,
		},
		"terminal correlation": {
			validate: func(t *testing.T) error {
				env := validEnvelope(t)
				env.Correlation.StoreID = ""
				return env.Validate()
			},
			outer: billing.ErrInvalidTerminal,
			cause: metering.ErrInvalidObservation,
		},
		"terminal observation": {
			validate: func(t *testing.T) error {
				env := validEnvelope(t)
				observation := validObservation(t)
				observation.Measures[0].Value = &metering.Decimal{Coefficient: "1", Scale: 255}
				env.Observations = []metering.Observation{observation}
				return env.Validate()
			},
			outer: billing.ErrInvalidTerminal,
			cause: metering.ErrInvalidDecimal,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assertValidationErrorIdentity(t, tc.validate(t), tc.outer, tc.cause)
		})
	}
}

func TestBillingCeilingValidationPreservesNestedPublicCauses(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		bounds func(*billing.AttemptAuthorizationInput, *billing.PreparedSendInput) (*economics.RouteOutputBound, *economics.RouteOutputBound)
	}{
		{"input ceiling", func(a *billing.AttemptAuthorizationInput, p *billing.PreparedSendInput) (*economics.RouteOutputBound, *economics.RouteOutputBound) {
			return &a.InputCeiling, &p.InputCeiling
		}},
		{"catalog output ceiling", func(a *billing.AttemptAuthorizationInput, p *billing.PreparedSendInput) (*economics.RouteOutputBound, *economics.RouteOutputBound) {
			return &a.CatalogOutputCeiling, &p.CatalogOutputCeiling
		}},
		{"transmitted output cap", func(a *billing.AttemptAuthorizationInput, p *billing.PreparedSendInput) (*economics.RouteOutputBound, *economics.RouteOutputBound) {
			return &a.TransmittedOutputCap, &p.TransmittedOutputCap
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			attempt := validAttemptAuthorizationInput(t)
			prepared := bf402ValidInput()
			if err := prepared.Validate(); err != nil {
				t.Fatalf("fixture prepared-send input: %v", err)
			}
			attemptBound, preparedBound := tc.bounds(&attempt, &prepared)
			invalid := economics.RouteOutputBound{Tokens: 1}
			*attemptBound = invalid
			*preparedBound = invalid

			t.Run("attempt control", func(t *testing.T) {
				assertValidationErrorIdentity(t, attempt.Validate(), billing.ErrInvalidAttemptControl, economics.ErrInvalidQuote)
			})
			t.Run("prepared send", func(t *testing.T) {
				assertValidationErrorIdentity(t, prepared.Validate(), billing.ErrPreparedSendRefused, economics.ErrInvalidQuote)
			})
		})
	}
}

func assertValidationErrorIdentity(t *testing.T, err, outer, cause error) {
	t.Helper()
	if !errors.Is(err, outer) {
		t.Errorf("error = %v, want outer class %v", err, outer)
	}
	if got := errors.Unwrap(err); got != outer {
		t.Errorf("errors.Unwrap(%v) = %v, want %v", err, got, outer)
	}
	if !errors.Is(err, cause) {
		t.Errorf("error = %v, want nested cause %v", err, cause)
	}
}

func TestBillingValueObjectsPinRenderedText(t *testing.T) {
	t.Parallel()

	admission := identityAdmissionInput()
	admission.Subject = metering.SubjectRef{}
	err := admission.Validate()
	if !strings.HasPrefix(err.Error(), billing.ErrInvalidAdmission.Error()+": subject: ") {
		t.Fatalf("admission error = %q, want the unchanged class prefix", err)
	}
	if !strings.Contains(err.Error(), metering.ErrInvalidSubject.Error()) {
		t.Fatalf("admission error = %q, want the nested cause text preserved", err)
	}
}

func TestBillingValueObjectsPreserveNestedCausesThroughWrapping(t *testing.T) {
	t.Parallel()

	admission := identityAdmissionInput()
	admission.Subject = metering.SubjectRef{}
	wrapped := fmt.Errorf("handoff: %w", admission.Validate())
	if !errors.Is(wrapped, billing.ErrInvalidAdmission) || !errors.Is(wrapped, metering.ErrInvalidSubject) {
		t.Fatalf("wrapped admission error = %v, want both classes through the outer wrap", wrapped)
	}
}
