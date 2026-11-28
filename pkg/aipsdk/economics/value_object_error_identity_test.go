package economics_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/economics"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

// Economics value objects classify with their own published sentinel
// (ErrInvalidRating, ErrInvalidQuote, ErrInvalidValuation) and also embed
// metering value objects that own published sentinels of their own. Formatting
// the nested cause with %v kept the economics class and dropped the cause: a
// caller could read "invalid quote" and could not tell a malformed subject from
// an unsupported decimal scale without matching message text. %w keeps the
// nested sentinel reachable through errors.Is and renders identical bytes.

func identitySubject() metering.SubjectRef {
	return metering.SubjectRef{Kind: metering.SubjectBLeg, StoreID: "store-1", ALegID: "a-1", BillingCallID: "call-1", BLegID: "b-1"}
}

func TestRatingInputValidationPreservesMeteringCauses(t *testing.T) {
	t.Parallel()

	in := validRatingInput()
	in.ObservationRefs = []metering.ObservationRef{{StoreID: "store-1", ObservationID: "obs-1", Revision: 0, PayloadHash: "hash-1"}}
	err := in.Validate()
	if !errors.Is(err, economics.ErrInvalidRating) {
		t.Fatalf("rating error = %v, want ErrInvalidRating", err)
	}
	if !errors.Is(err, metering.ErrInvalidObservation) {
		t.Fatalf("rating error = %v, want the metering observation cause in the chain", err)
	}
}

func TestQuoteInputValidationPreservesMeteringCauses(t *testing.T) {
	t.Parallel()

	quote := validQuoteInput()
	quote.ObservationRefs = []metering.ObservationRef{{StoreID: "store-1", ObservationID: "obs-1", Revision: 0, PayloadHash: "hash-1"}}
	err := quote.Validate()
	if !errors.Is(err, economics.ErrInvalidQuote) {
		t.Fatalf("quote error = %v, want ErrInvalidQuote", err)
	}
	if !errors.Is(err, metering.ErrInvalidObservation) {
		t.Fatalf("quote error = %v, want the metering observation cause in the chain", err)
	}
}

// TestQuoteInputValidationKeepsUnclassifiedCauseText pins the boundary the
// repair leaves alone: EconomicPerspective.Validate publishes no sentinel, so
// its nesting stays message-only and the rendered text is unchanged.
func TestQuoteInputValidationKeepsUnclassifiedCauseText(t *testing.T) {
	t.Parallel()

	quote := validQuoteInput()
	quote.Perspective = "bogus"
	err := quote.Validate()
	if !errors.Is(err, economics.ErrInvalidQuote) {
		t.Fatalf("quote error = %v, want ErrInvalidQuote", err)
	}
	if !strings.Contains(err.Error(), "unknown economic perspective") {
		t.Fatalf("quote error = %v, want the perspective text preserved", err)
	}
}

func TestExposureQuotePreservesNestedDecimalCause(t *testing.T) {
	t.Parallel()

	quote := validExposureQuote()
	quote.CreditUnits = []economics.UnitBound{{
		Unit:    metering.UnitToken,
		Amount:  &metering.Decimal{Coefficient: "1", Scale: 255},
		Present: true,
	}}
	err := quote.Validate()
	if !errors.Is(err, economics.ErrInvalidQuote) {
		t.Fatalf("quote error = %v, want ErrInvalidQuote", err)
	}
	if !errors.Is(err, metering.ErrInvalidDecimal) {
		t.Fatalf("quote error = %v, want the decimal cause in the chain", err)
	}
}

func TestValuationValidationPreservesSubjectCause(t *testing.T) {
	t.Parallel()

	v := validValuation(economics.BasisProviderReported)
	// A B-leg subject rejects foreign lineage fields; dropping the kind is the
	// smallest subject mutation that the metering contract classifies.
	v.Subject.Kind = ""
	err := v.Validate()
	if !errors.Is(err, economics.ErrInvalidValuation) {
		t.Fatalf("valuation error = %v, want ErrInvalidValuation", err)
	}
	if !errors.Is(err, metering.ErrInvalidSubject) {
		t.Fatalf("valuation error = %v, want the subject cause in the chain", err)
	}
}

func TestValuationValidationPreservesLineDecimalCause(t *testing.T) {
	t.Parallel()

	invalid := metering.Decimal{Coefficient: "1", Scale: 255}
	v := validValuation(economics.BasisProviderReported)
	v.Lines[0].UnitPrice = &invalid
	// The unit price is also the only exact rate here, so removing the exact
	// amount keeps the line otherwise valid while exposing the decimal cause.
	v.Lines[0].Amount = nil
	v.Lines[0].AmountNumerator = "1"
	v.Lines[0].AmountDenominator = "1"
	err := v.Validate()
	if !errors.Is(err, economics.ErrInvalidValuation) {
		t.Fatalf("valuation error = %v, want ErrInvalidValuation", err)
	}
	if !errors.Is(err, metering.ErrInvalidDecimal) {
		t.Fatalf("valuation error = %v, want the decimal cause in the chain", err)
	}
}

func TestValuationValidationPreservesLineComponentCause(t *testing.T) {
	t.Parallel()

	v := validValuation(economics.BasisProviderReported)
	// An input-token component requires the input direction.
	v.Lines[0].Component.Direction = metering.DirectionNone
	v.Lines[0].Unit = metering.UnitSecond
	err := v.Validate()
	if !errors.Is(err, economics.ErrInvalidValuation) {
		t.Fatalf("valuation error = %v, want ErrInvalidValuation", err)
	}
	if !errors.Is(err, metering.ErrInvalidComponentKey) {
		t.Fatalf("valuation error = %v, want the component-key cause in the chain", err)
	}
}

func TestStatementValidationPreservesNestedCauses(t *testing.T) {
	t.Parallel()

	batch := statementIdentityFixture(t)
	batch.Subject.Kind = ""
	err := batch.Validate()
	if err == nil {
		t.Fatal("statement batch with no subject kind was accepted")
	}
	if !errors.Is(err, metering.ErrInvalidSubject) {
		t.Fatalf("statement error = %v, want the subject cause in the chain", err)
	}

	batch = statementIdentityFixture(t)
	batch.Observations[0].ID = ""
	err = batch.Validate()
	if err == nil {
		t.Fatal("statement batch with an unidentified observation was accepted")
	}
	if !errors.Is(err, metering.ErrInvalidObservation) {
		t.Fatalf("statement error = %v, want the observation cause in the chain", err)
	}
}

func TestReconciliationQueryPreservesSubjectCause(t *testing.T) {
	t.Parallel()

	subject := identitySubject()
	subject.Kind = ""
	err := (economics.ReconciliationQuery{StoreID: "store-1", Subject: &subject, Limit: 1}).Validate()
	if err == nil {
		t.Fatal("reconciliation query with an untyped subject was accepted")
	}
	if !errors.Is(err, metering.ErrInvalidSubject) {
		t.Fatalf("reconciliation error = %v, want the subject cause in the chain", err)
	}
}
