// V2 economics contracts: valuation references, JSON decode, and snapshot material.

package economics_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/economics"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

func TestEconomicsRepair_V2ReferencesRejectInvalidUTF8BeforeCanonicalization(t *testing.T) {
	t.Parallel()

	invalid := string([]byte{0xff})
	v := validValuation(economics.BasisProviderReported)
	v.ID = invalid
	if err := v.Validate(); err == nil {
		t.Fatal("valuation V2 identity accepted invalid UTF-8")
	}
	if _, err := v.CanonicalJSON(); err == nil {
		t.Fatal("valuation canonicalization accepted invalid UTF-8")
	}

	input := validRatingInput()
	input.Scope = invalid
	if err := input.Validate(); err == nil {
		t.Fatal("rating V2 scope accepted invalid UTF-8")
	}

	quote := validQuoteInput()
	quote.Scope = invalid
	if err := quote.Validate(); err == nil {
		t.Fatal("quote V2 scope accepted invalid UTF-8")
	}
}

func TestEconomicsRepair_LineItemRejectsFractionalTokenAndCountQuantity(t *testing.T) {
	t.Parallel()

	for _, unit := range []string{metering.UnitToken, metering.UnitCount} {
		t.Run(unit, func(t *testing.T) {
			t.Parallel()
			v := validValuation(economics.BasisProviderReported)
			component := &metering.ComponentKey{
				Direction: metering.DirectionInput,
				Component: "custom:" + unit,
				Unit:      unit,
				SchemaID:  "custom:economics-repair:v1",
			}
			v.Lines[0].Component = component
			v.Lines[0].Unit = unit
			v.Lines[0].Quantity = decimalPtr("1.5")
			if err := v.Validate(); err == nil {
				t.Fatalf("fractional %s quantity accepted", unit)
			}
		})
	}
}

func TestEconomicsRepair_UnitBoundRejectsFractionalTokenAndCount(t *testing.T) {
	t.Parallel()

	for _, unit := range []string{metering.UnitToken, metering.UnitCount} {
		t.Run(unit, func(t *testing.T) {
			t.Parallel()
			bound := economics.UnitBound{Unit: unit, Amount: decimalPtr("1.5"), Present: true}
			if err := bound.Validate(); err == nil {
				t.Fatalf("fractional %s unit bound accepted", unit)
			}
		})
	}

	seconds := economics.UnitBound{Unit: metering.UnitSecond, Amount: decimalPtr("1.5"), Present: true}
	if err := seconds.Validate(); err != nil {
		t.Fatalf("fractional native seconds bound must remain supported: %v", err)
	}
}

func TestEconomicsRepair_ObservationRefsRejectConflictingHashesAndDuplicates(t *testing.T) {
	t.Parallel()

	conflicting := metering.ObservationRef{StoreID: "store-1", ObservationID: "obs-1", Revision: 1, PayloadHash: "different"}
	duplicate := metering.ObservationRef{StoreID: "store-1", ObservationID: "obs-1", Revision: 1, PayloadHash: "hash-1"}

	for _, tc := range []struct {
		name string
		make func([]metering.ObservationRef) error
	}{
		{
			name: "valuation input observations",
			make: func(refs []metering.ObservationRef) error {
				v := validValuation(economics.BasisProviderReported)
				v.InputObservations = refs
				return v.Validate()
			},
		},
		{
			name: "valuation line source observations",
			make: func(refs []metering.ObservationRef) error {
				v := validValuation(economics.BasisProviderReported)
				v.Lines[0].SourceObservationRefs = refs
				return v.Validate()
			},
		},
		{
			name: "rating input observations",
			make: func(refs []metering.ObservationRef) error {
				in := validRatingInput()
				in.ObservationRefs = refs
				in.Observations = nil
				return in.Validate()
			},
		},
		{
			name: "quote input observations",
			make: func(refs []metering.ObservationRef) error {
				in := validQuoteInput()
				in.ObservationRefs = refs
				return in.Validate()
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, invalid := range [][]metering.ObservationRef{
				{{StoreID: "store-1", ObservationID: "obs-1", Revision: 1, PayloadHash: "hash-1"}, conflicting},
				{{StoreID: "store-1", ObservationID: "obs-1", Revision: 1, PayloadHash: "hash-1"}, duplicate},
			} {
				if err := tc.make(invalid); err == nil {
					t.Fatalf("observation-ref collection accepted %v", invalid)
				}
			}
		})
	}
}

func TestEconomicsRepair_ValuationRejectsCrossStoreAndDuplicateAdjustmentRefs(t *testing.T) {
	t.Parallel()

	base := economics.AdjustmentRef{StoreID: "store-1", ValuationID: "valuation-1", Revision: 1, OperationID: "op-1"}
	for _, tc := range []struct {
		name string
		refs []economics.AdjustmentRef
	}{
		{name: "cross store", refs: []economics.AdjustmentRef{{StoreID: "other-store", ValuationID: base.ValuationID, Revision: base.Revision, OperationID: base.OperationID}}},
		{name: "duplicate", refs: []economics.AdjustmentRef{base, base}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			v := validValuation(economics.BasisProviderReported)
			v.Lines[0].AdjustmentRefs = tc.refs
			if err := v.Validate(); err == nil {
				t.Fatalf("valuation accepted %s adjustment refs", tc.name)
			}
		})
	}
}

func TestEconomicsRepair_ValuationCoverageRefsRejectDuplicateOrContradictoryEdges(t *testing.T) {
	t.Parallel()

	ref := metering.ChargeRef{StoreID: "store-1", ObservationID: "unresolved-charge-observation", Revision: 1, ChargeItemID: "charge-1"}
	for _, relation := range []metering.CoverageRelation{metering.CoverageInclusive, metering.CoverageAdditive} {
		t.Run(string(relation), func(t *testing.T) {
			t.Parallel()
			v := validValuation(economics.BasisProviderReported)
			v.CoverageRefs = []metering.ChargeCoverageRef{{Ref: ref, Relation: relation}, {Ref: ref, Relation: relation}}
			if err := v.Validate(); err == nil {
				t.Fatalf("duplicate %s coverage edge accepted", relation)
			}
		})
	}

	contradictory := validValuation(economics.BasisProviderReported)
	contradictory.CoverageRefs = []metering.ChargeCoverageRef{
		{Ref: ref, Relation: metering.CoverageInclusive},
		{Ref: ref, Relation: metering.CoverageAdditive},
	}
	if err := contradictory.Validate(); err == nil {
		t.Fatal("contradictory coverage edges accepted")
	}
}

func TestEconomicsRepair_ValuationAllowsUnresolvedCoverageRefsForResolver(t *testing.T) {
	t.Parallel()

	v := validValuation(economics.BasisProviderReported)
	v.CoverageRefs = []metering.ChargeCoverageRef{{
		Ref: metering.ChargeRef{
			StoreID:       "store-1",
			ObservationID: "observation-that-arrives-later",
			Revision:      1,
			ChargeItemID:  "charge-1",
		},
		Relation: metering.CoverageInclusive,
	}}
	if err := v.Validate(); err != nil {
		t.Fatalf("refs-only valuation must defer external graph resolution: %v", err)
	}
}

func TestEconomicsRepair_V2AbsentMoneyCannotCarryMetadata(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		check func() error
	}{
		{
			name: "line rounded amount",
			check: func() error {
				v := validValuation(economics.BasisProviderReported)
				v.Lines[0].RoundedAmount = &economics.Money{NanoUnits: 1, Currency: "USD"}
				return v.Validate()
			},
		},
		{
			name: "total rounded amount",
			check: func() error {
				v := validValuation(economics.BasisProviderReported)
				v.Totals = []economics.CurrencyTotal{{Currency: "USD", Amount: decimalPtr("1"), RoundedAmount: economics.Money{NanoUnits: 1, Currency: "USD"}}}
				return v.Validate()
			},
		},
		{
			name: "quote minimum",
			check: func() error {
				q := validExposureQuote()
				q.Minimum = economics.Money{NanoUnits: 1, Currency: "USD"}
				return q.Validate()
			},
		},
		{
			name: "quote maximum",
			check: func() error {
				q := validExposureQuote()
				q.Maximum = economics.Money{NanoUnits: 1, Currency: "USD"}
				return q.Validate()
			},
		},
		{
			name: "quote credit bound",
			check: func() error {
				q := validExposureQuote()
				q.CreditBound = economics.Money{NanoUnits: 1, Currency: "USD"}
				return q.Validate()
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := tc.check(); err == nil {
				t.Fatalf("absent V2 money with metadata accepted for %s", tc.name)
			}
		})
	}
}

func TestEconomicsRepair_ExposureQuoteRequiresKnownCompleteness(t *testing.T) {
	t.Parallel()

	q := validExposureQuote()
	q.Completeness = ""
	if err := q.Validate(); err == nil {
		t.Fatal("exposure quote accepted unknown completeness")
	}

	q.Completeness = economics.CompletenessUnknown
	if err := q.Validate(); err != nil {
		t.Fatalf("known unknown completeness should validate: %v", err)
	}
}

func TestEconomicsRepair_QuoteInputObservationRefsAreBounded(t *testing.T) {
	t.Parallel()

	in := validQuoteInput()
	in.ObservationRefs = make([]metering.ObservationRef, economics.MaxQuoteObservationRefs+1)
	for i := range in.ObservationRefs {
		in.ObservationRefs[i] = metering.ObservationRef{
			StoreID:       "store-1",
			ObservationID: "observation-" + strings.Repeat("x", i%3) + string(rune('a'+i%26)),
			Revision:      1,
			PayloadHash:   "hash-" + string(rune('a'+i%26)),
		}
	}
	if err := in.Validate(); err == nil {
		t.Fatal("quote input accepted observation refs above its bound")
	}
}

func validRatingInput() economics.RatingInput {
	return economics.RatingInput{
		Version: 1, Perspective: metering.PerspectiveOperator, Basis: economics.BasisProviderReported,
		Subject:         validSubject(),
		ObservationRefs: []metering.ObservationRef{{StoreID: "store-1", ObservationID: "obs-1", Revision: 1, PayloadHash: "hash-1"}},
		Rater:           economics.RatingSnapshotRef{VersionRef: economics.VersionRef{ID: "rater", Version: "v1"}, RaterID: "reference"},
		Tariff:          economics.RatingSnapshotRef{VersionRef: economics.VersionRef{ID: "tariff", Version: "v1"}, RaterID: "provider"},
		Policy:          economics.PolicySnapshotRef{VersionRef: economics.VersionRef{ID: "policy", Version: "v1"}, PolicyID: "operator"},
	}
}

func validQuoteInput() economics.QuoteInput {
	return economics.QuoteInput{
		Version: 1, Perspective: metering.PerspectiveCustomer, Basis: economics.BasisCustomerPolicy,
		Subject:              validSubject(),
		ObservationRefs:      []metering.ObservationRef{{StoreID: "store-1", ObservationID: "obs-1", Revision: 1, PayloadHash: "hash-1"}},
		InputSetHash:         statementHash('1'),
		QualifierSnapshotRef: &economics.SnapshotContentRef{ContentRef: "store://snapshots/qualifiers/v1", ContentHash: statementHash('3')},
		CandidateLimits:      []economics.Limit{{Name: "output_tokens", Unit: metering.UnitToken, Value: 10}},
		Tariff:               economics.RatingSnapshotRef{VersionRef: economics.VersionRef{ID: "tariff", Version: "v1"}}, TariffContent: &economics.SnapshotContentRef{ContentRef: "store://snapshots/tariff/v1", ContentHash: statementHash('4')},
		Policy: economics.PolicySnapshotRef{VersionRef: economics.VersionRef{ID: "policy", Version: "v1"}, PolicyID: "customer"}, PolicyContent: &economics.SnapshotContentRef{ContentRef: "store://snapshots/policy/v1", ContentHash: statementHash('2')},
	}
}

func validExposureQuote() economics.ExposureQuote {
	return economics.ExposureQuote{
		Version: 1, Subject: validSubject(),
		Policy:       economics.PolicySnapshotRef{VersionRef: economics.VersionRef{ID: "policy", Version: "v1"}, PolicyID: "customer"},
		Completeness: economics.CompletenessUnknown,
	}
}

func TestFinalV2JSONDecodeRejectsMalformedUTF8BeforeReplacement(t *testing.T) {
	t.Parallel()

	malformed := func(field string, bad byte) []byte {
		wire := append([]byte(`{"`+field+`":"`), bad)
		return append(wire, []byte(`"}`)...)
	}

	tests := []struct {
		name   string
		field  string
		decode func([]byte) error
	}{
		{name: "rating input", field: "scope", decode: func(wire []byte) error {
			var value economics.RatingInput
			return json.Unmarshal(wire, &value)
		}},
		{name: "quote input", field: "scope", decode: func(wire []byte) error {
			var value economics.QuoteInput
			return json.Unmarshal(wire, &value)
		}},
		{name: "exposure quote", field: "id", decode: func(wire []byte) error {
			var value economics.ExposureQuote
			return json.Unmarshal(wire, &value)
		}},
		{name: "valuation", field: "id", decode: func(wire []byte) error {
			var value economics.Valuation
			return json.Unmarshal(wire, &value)
		}},
		{name: "statement batch", field: "statement_id", decode: func(wire []byte) error {
			var value economics.StatementBatch
			return json.Unmarshal(wire, &value)
		}},
		{name: "snapshot content ref", field: "content_ref", decode: func(wire []byte) error {
			var value economics.SnapshotContentRef
			return json.Unmarshal(wire, &value)
		}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			for _, bad := range []byte{0xff, 0xfe} {
				if err := test.decode(malformed(test.field, bad)); err == nil {
					t.Fatalf("malformed UTF-8 byte 0x%02x must be rejected before encoding/json replacement", bad)
				}
			}
		})
	}
}

func TestFinalV2JSONDecodeAllowsValidReplacementRune(t *testing.T) {
	t.Parallel()

	wire, err := json.Marshal(economics.SnapshotContentRef{
		ContentRef:  "store://phase2/�",
		ContentHash: "0000000000000000000000000000000000000000000000000000000000000000",
	})
	if err != nil {
		t.Fatal(err)
	}
	var decoded economics.SnapshotContentRef
	if err := json.Unmarshal(wire, &decoded); err != nil {
		t.Fatalf("valid U+FFFD reference must remain decodable: %v", err)
	}
	if err := decoded.Validate(); err != nil {
		t.Fatalf("valid U+FFFD reference must remain valid: %v", err)
	}
}

func TestV2_ValuationPreservesEQUIPSRLineageAndPresence(t *testing.T) {
	t.Parallel()
	input := metering.ComponentKey{Direction: metering.DirectionInput, Component: "image", Unit: metering.UnitImage, SchemaID: "provider:image:v1", Dimensions: []metering.Dimension{{Name: "quality", Value: "high"}}}
	quantity := decimal("2")
	amount := decimal("0.250")
	line := economics.LineItem{
		ID: "line-image", RuleID: "rule-image-input", ItemID: "obs-1:measure-1", Component: &input,
		Quantity: &quantity, Unit: metering.UnitImage, UnitPrice: decimalPtr("0.125"), Amount: &amount,
		RoundedAmount: &economics.Money{NanoUnits: 250_000_000, Currency: "USD", Present: true},
		RoundingScope: economics.RoundingScopeLine, RoundingPolicy: economics.RoundingHalfEven,
		IncludedUnit: true, SourceObservationRefs: []metering.ObservationRef{{StoreID: "store-1", ObservationID: "obs-1", Revision: 1, PayloadHash: "hash-1"}},
	}
	now := time.Unix(1_700_000_000, 0).UTC()
	v := economics.Valuation{
		ID: "valuation-1", Version: 1, Perspective: metering.PerspectiveOperator,
		Basis: economics.BasisProviderQuantityLocal, Subject: validSubject(),
		InputObservations: []metering.ObservationRef{{StoreID: "store-1", ObservationID: "obs-1", Revision: 1, PayloadHash: "hash-1"}},
		InputSetHash:      statementHash('1'),
		Rater:             economics.RatingSnapshotRef{VersionRef: economics.VersionRef{ID: "rater", Version: "v1"}, RaterID: "reference"}, RaterContent: &economics.SnapshotContentRef{ContentRef: "store://snapshots/rater/v1", ContentHash: statementHash('2')},
		Tariff: economics.RatingSnapshotRef{VersionRef: economics.VersionRef{ID: "tariff", Version: "v2"}, RaterID: "provider"}, TariffContent: &economics.SnapshotContentRef{ContentRef: "store://snapshots/tariff/v2", ContentHash: statementHash('3')},
		Policy: economics.PolicySnapshotRef{VersionRef: economics.VersionRef{ID: "policy", Version: "v3"}, PolicyID: "operator"}, PolicyContent: &economics.SnapshotContentRef{ContentRef: "store://snapshots/policy/v3", ContentHash: statementHash('4')},
		QualifierSnapshot: statementHash('5'), QualifierSnapshotRef: &economics.SnapshotContentRef{ContentRef: "store://snapshots/qualifiers/v1", ContentHash: statementHash('5')}, Lines: []economics.LineItem{line},
		Totals:       []economics.CurrencyTotal{{Currency: "USD", Amount: decimalPtr("0.250"), RoundedAmount: economics.Money{NanoUnits: 250_000_000, Currency: "USD", Present: true}}},
		Completeness: economics.CompletenessComplete, CreatedAt: now,
	}
	if err := v.Validate(); err != nil {
		t.Fatal(err)
	}
	clone := v.Clone()
	clone.Lines[0].Component.Dimensions[0].Value = "low"
	clone.Lines[0].Quantity.Coefficient = "99"
	clone.InputObservations[0].PayloadHash = "changed"
	if v.Lines[0].Component.Dimensions[0].Value != "high" || v.Lines[0].Quantity.Coefficient != "2" || v.InputObservations[0].PayloadHash != "hash-1" {
		t.Fatal("Valuation.Clone must deep-copy nested values")
	}
	canonical, err := v.CanonicalJSON()
	if err != nil {
		t.Fatal(err)
	}
	clone.Lines[0].ID = "other"
	canonicalAgain, err := v.CanonicalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(canonical, canonicalAgain) {
		t.Fatal("valuation canonical JSON must be deterministic")
	}
	if bytes.Contains(canonical, []byte("raw")) || bytes.Contains(canonical, []byte("prompt")) {
		t.Fatal("valuation must contain only safe economic metadata")
	}
	var decoded economics.Valuation
	if err := json.Unmarshal(canonical, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Basis != economics.BasisProviderQuantityLocal || decoded.Lines[0].Unit != metering.UnitImage {
		t.Fatalf("canonical round-trip lost valuation detail: %+v", decoded)
	}
}

func TestV2_ValuationBasisKeepsProviderMoneySeparateFromDerivedQ(t *testing.T) {
	t.Parallel()
	for _, basis := range []economics.ValuationBasis{
		economics.BasisLocalExpected, economics.BasisProviderQuantityLocal, economics.BasisProviderReported,
		economics.BasisStatementReported, economics.BasisCustomerPolicy,
	} {
		if !basis.IsKnown() {
			t.Fatalf("basis %q must be known", basis)
		}
	}
	q := validValuation(economics.BasisProviderQuantityLocal)
	p := validValuation(economics.BasisProviderReported)
	q.Lines[0].Amount = decimalPtr("1.10")
	p.Lines[0].Amount = decimalPtr("1.32")
	if q.Basis == p.Basis || q.CanonicalKey() == p.CanonicalKey() {
		t.Fatal("Q and P valuations must remain distinct even with related amounts")
	}
	if err := validValuation(economics.BasisProviderReported).Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestV2_ValuationReferencesAreBoundedAndCanonical(t *testing.T) {
	t.Parallel()
	withSpace := validValuation(economics.BasisProviderReported)
	withSpace.ID = " valuation-1 "
	if err := withSpace.Validate(); err == nil {
		t.Fatal("valuation identity with surrounding whitespace must be rejected")
	}
	tooLong := validValuation(economics.BasisProviderReported)
	tooLong.ID = strings.Repeat("x", 513)
	if err := tooLong.Validate(); err == nil {
		t.Fatal("valuation identity above the public reference bound must be rejected")
	}
}

func validValuation(basis economics.ValuationBasis) economics.Valuation {
	return economics.Valuation{
		ID: "valuation-" + string(basis), Version: 1, Perspective: metering.PerspectiveOperator, Basis: basis, Subject: validSubject(),
		InputObservations: []metering.ObservationRef{{StoreID: "store-1", ObservationID: "obs-1", Revision: 1, PayloadHash: "hash-1"}},
		InputSetHash:      statementHash('1'),
		Rater:             economics.RatingSnapshotRef{VersionRef: economics.VersionRef{ID: "rater", Version: "v1"}, RaterID: "reference"}, RaterContent: &economics.SnapshotContentRef{ContentRef: "store://snapshots/rater/v1", ContentHash: statementHash('2')},
		Tariff: economics.RatingSnapshotRef{VersionRef: economics.VersionRef{ID: "tariff", Version: "v1"}, RaterID: "provider"}, TariffContent: &economics.SnapshotContentRef{ContentRef: "store://snapshots/tariff/v1", ContentHash: statementHash('3')},
		Policy: economics.PolicySnapshotRef{VersionRef: economics.VersionRef{ID: "policy", Version: "v1"}, PolicyID: "operator"}, PolicyContent: &economics.SnapshotContentRef{ContentRef: "store://snapshots/policy/v1", ContentHash: statementHash('4')},
		QualifierSnapshot: statementHash('5'), QualifierSnapshotRef: &economics.SnapshotContentRef{ContentRef: "store://snapshots/qualifiers/v1", ContentHash: statementHash('5')},
		Lines:        []economics.LineItem{{ID: "line-1", RuleID: "rule-1", ItemID: "obs-1:measure-1", Component: &metering.ComponentKey{Direction: metering.DirectionOutput, Component: "audio", Unit: metering.UnitSecond, SchemaID: "audio:v1"}, Quantity: decimalPtr("8"), Unit: metering.UnitSecond, Amount: decimalPtr("1.32"), RoundedAmount: &economics.Money{NanoUnits: 1_320_000_000, Currency: "USD", Present: true}, RoundingScope: economics.RoundingScopeLine, RoundingPolicy: economics.RoundingHalfEven, SourceObservationRefs: []metering.ObservationRef{{StoreID: "store-1", ObservationID: "obs-1", Revision: 1, PayloadHash: "hash-1"}}}},
		Completeness: economics.CompletenessPartial, CreatedAt: time.Unix(1_700_000_000, 0).UTC(),
	}
}

func validSubject() metering.SubjectRef {
	return metering.SubjectRef{Kind: metering.SubjectBLeg, StoreID: "store-1", ALegID: "a-1", BillingCallID: "call-1", BLegID: "b-1"}
}

func decimal(raw string) metering.Decimal {
	d, err := metering.ParseDecimal(raw)
	if err != nil {
		panic(err)
	}
	return d
}

func decimalPtr(raw string) *metering.Decimal {
	d := decimal(raw)
	return &d
}
