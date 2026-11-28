package metering_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

// Public value-object validators wrap nested validators that own published
// sentinels. Formatting such a cause with %v kept the outer classification and
// dropped the cause: a caller could read "invalid observation" and could not
// tell a malformed component key from an unsupported decimal scale without
// matching message text. %w keeps the nested sentinel reachable through
// errors.Is and renders identical bytes, so no caller-visible message changes.

func meteringIdentityObservation(t *testing.T) metering.Observation {
	t.Helper()
	obs := phase193BaseObservation()
	obs.Measures = []metering.Measure{{
		Key:     metering.ComponentKey{Direction: metering.DirectionInput, Component: metering.ComponentInputToken, Unit: metering.UnitToken, SchemaID: metering.DefaultInclusionSchemaID},
		Value:   phase193Decimal(t, "1"),
		Quality: metering.QualityObserved,
	}}
	return obs
}

func TestObservationValidationPreservesNestedPublicCauses(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		mutate func(*metering.Observation)
		cause  error
	}{
		"measure key": {
			// A registered input-token component requires the input direction.
			mutate: func(o *metering.Observation) { o.Measures[0].Key.Direction = metering.DirectionNone },
			cause:  metering.ErrInvalidComponentKey,
		},
		"measure value": {
			mutate: func(o *metering.Observation) {
				o.Measures[0].Value = &metering.Decimal{Coefficient: "1", Scale: 255}
			},
			cause: metering.ErrInvalidDecimal,
		},
		"coverage edge relation": {
			mutate: func(o *metering.Observation) {
				o.Charges = []metering.ReportedCharge{{
					ChargeItemID: "charge-identity", Amount: phase193Decimal(t, "1"), Currency: "USD",
					Kind:  metering.ChargeKindAggregate,
					Payer: metering.PaymentParty{Kind: metering.PaymentPartyOperator},
					Covers: []metering.ChargeCoverageRef{{
						Ref:      metering.ChargeRef{StoreID: o.Subject.StoreID, ObservationID: "covered-observation", Revision: 1, ChargeItemID: "covered-charge"},
						Relation: "bogus",
					}},
				}}
			},
			cause: metering.ErrInvalidCoverage,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			obs := meteringIdentityObservation(t)
			tc.mutate(&obs)
			err := obs.Validate()
			if !errors.Is(err, metering.ErrInvalidObservation) {
				t.Fatalf("observation error = %v, want ErrInvalidObservation", err)
			}
			if !errors.Is(err, tc.cause) {
				t.Fatalf("observation error = %v, want %v in the chain", err, tc.cause)
			}
		})
	}
}

// TestObservationValidationKeepsRenderedCauseText pins that wrapping changes
// identity only: the message still starts with the outer class and carries the
// nested cause text.
func TestObservationValidationKeepsRenderedCauseText(t *testing.T) {
	t.Parallel()

	obs := meteringIdentityObservation(t)
	obs.Measures[0].Key.Direction = metering.DirectionNone
	err := obs.Validate()
	text := err.Error()
	if !strings.HasPrefix(text, metering.ErrInvalidObservation.Error()+": ") {
		t.Fatalf("rendered error = %q, want the invalid-observation prefix", text)
	}
	if !strings.Contains(text, "measure key: ") {
		t.Fatalf("rendered error = %q, want the nested location text", text)
	}
	if !strings.Contains(text, metering.ErrInvalidComponentKey.Error()) {
		t.Fatalf("rendered error = %q, want the nested cause text", text)
	}
}

func TestComponentSchemaValidationPreservesNestedKeyCause(t *testing.T) {
	t.Parallel()

	parent := schemaTestKey(metering.DirectionNone, metering.ComponentInputToken, metering.UnitToken, "schema:identity:v1")
	child := schemaTestKey(metering.DirectionInput, metering.ComponentCacheReadInputToken, metering.UnitToken, "schema:identity:v1")
	schemas := []metering.ComponentSchema{{
		ID:      "schema:identity:v1",
		Version: "1",
		Relationships: []metering.ComponentRelationship{
			schemaTestRelationship(metering.RelationshipSubset, parent, child),
		},
	}}
	err := metering.ValidateComponentSchemas(schemas)
	if !errors.Is(err, metering.ErrInvalidComponentSchema) {
		t.Fatalf("schema error = %v, want ErrInvalidComponentSchema", err)
	}
	if !errors.Is(err, metering.ErrInvalidComponentKey) {
		t.Fatalf("schema error = %v, want the component-key cause in the chain", err)
	}
}

func TestObservationFromFactPreservesComponentKeyCause(t *testing.T) {
	t.Parallel()

	fact := phase3CustomerIngressFact("req-identity", "fact-identity", 1)
	// A schema-qualified native image quantity is a valid V1 fact, but the V1
	// lift fixes the direction to none for an unregistered component, which the
	// component-key contract refuses.
	fact.Quantities[0] = metering.Quantity{Component: metering.ComponentImage, Unit: metering.UnitImage, Schema: "identity-image:v1", Value: 1, Present: true}
	if _, err := metering.ObservationFromFact(fact); !errors.Is(err, metering.ErrUnrepresentableV1) || !errors.Is(err, metering.ErrInvalidComponentKey) {
		t.Fatalf("legacy lift error = %v, want ErrUnrepresentableV1 and the component-key cause", err)
	}
}
