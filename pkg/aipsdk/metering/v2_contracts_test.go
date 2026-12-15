// V2 metering contracts: JSON decode, component schema graph, and observation semantics.

package metering_test

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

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
		{name: "decimal", field: "coefficient", decode: func(wire []byte) error {
			var value metering.Decimal
			return json.Unmarshal(wire, &value)
		}},
		{name: "dimension", field: "name", decode: func(wire []byte) error {
			var value metering.Dimension
			return json.Unmarshal(wire, &value)
		}},
		{name: "component key", field: "component", decode: func(wire []byte) error {
			var value metering.ComponentKey
			return json.Unmarshal(wire, &value)
		}},
		{name: "component relationship", field: "kind", decode: func(wire []byte) error {
			var value metering.ComponentRelationship
			return json.Unmarshal(wire, &value)
		}},
		{name: "component schema", field: "id", decode: func(wire []byte) error {
			var value metering.ComponentSchema
			return json.Unmarshal(wire, &value)
		}},
		{name: "subject", field: "store_id", decode: func(wire []byte) error {
			var value metering.SubjectRef
			return json.Unmarshal(wire, &value)
		}},
		{name: "correlation", field: "store_id", decode: func(wire []byte) error {
			var value metering.CorrelationV2
			return json.Unmarshal(wire, &value)
		}},
		{name: "observation ref", field: "store_id", decode: func(wire []byte) error {
			var value metering.ObservationRef
			return json.Unmarshal(wire, &value)
		}},
		{name: "measure", field: "quality", decode: func(wire []byte) error {
			var value metering.Measure
			return json.Unmarshal(wire, &value)
		}},
		{name: "charge ref", field: "store_id", decode: func(wire []byte) error {
			var value metering.ChargeRef
			return json.Unmarshal(wire, &value)
		}},
		{name: "charge coverage", field: "relation", decode: func(wire []byte) error {
			var value metering.ChargeCoverageRef
			return json.Unmarshal(wire, &value)
		}},
		{name: "reported charge", field: "charge_item_id", decode: func(wire []byte) error {
			var value metering.ReportedCharge
			return json.Unmarshal(wire, &value)
		}},
		{name: "payment party", field: "id", decode: func(wire []byte) error {
			var value metering.PaymentParty
			return json.Unmarshal(wire, &value)
		}},
		{name: "observation", field: "id", decode: func(wire []byte) error {
			var value metering.Observation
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

	wire, err := json.Marshal(metering.ComponentKey{
		Direction: metering.DirectionInput,
		Component: "custom:�",
		Unit:      metering.UnitByte,
		SchemaID:  "phase2:v2",
	})
	if err != nil {
		t.Fatal(err)
	}
	var decoded metering.ComponentKey
	if err := json.Unmarshal(wire, &decoded); err != nil {
		t.Fatalf("valid U+FFFD identity must remain decodable: %v", err)
	}
	if err := decoded.Validate(); err != nil {
		t.Fatalf("valid U+FFFD identity must remain valid: %v", err)
	}
}

func TestRepair_ComponentSchemaRelationshipCountIsBounded(t *testing.T) {
	t.Parallel()

	relationships := make([]metering.ComponentRelationship, metering.MaxComponentSchemaRelationships+1)
	for i := range relationships {
		relationships[i] = metering.ComponentRelationship{
			Kind: metering.RelationshipSubset,
			Parent: metering.ComponentKey{
				Direction: metering.DirectionInput,
				Component: fmt.Sprintf("provider_parent_%d", i),
				Unit:      metering.UnitToken,
				SchemaID:  "provider:bounded:v1",
			},
			Child: metering.ComponentKey{
				Direction: metering.DirectionInput,
				Component: fmt.Sprintf("provider_child_%d", i),
				Unit:      metering.UnitToken,
				SchemaID:  "provider:bounded:v1",
			},
		}
	}
	schema := metering.ComponentSchema{ID: "provider:bounded:v1", Version: "1", Relationships: relationships}
	if err := schema.Validate(); err == nil {
		t.Fatalf("schema with %d relationships must exceed the explicit bound", len(relationships))
	}
	withinBound := schema
	withinBound.Relationships = relationships[:metering.MaxComponentSchemaRelationships]
	if err := withinBound.Validate(); err != nil {
		t.Fatalf("schema at the explicit relationship bound must remain valid: %v", err)
	}
}

func TestRepair_CoverageGraphRejectsDuplicateRevisionNodes(t *testing.T) {
	t.Parallel()

	base := validV2Observation(t)
	for _, tc := range []struct {
		name string
		make func() metering.Observation
	}{
		{
			name: "identical duplicate",
			make: func() metering.Observation { return base.Clone() },
		},
		{
			name: "conflicting payload",
			make: func() metering.Observation {
				candidate := base.Clone()
				candidate.SourceEventKey = "event-conflict"
				return candidate
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := metering.ValidateCoverageGraph([]metering.Observation{base, tc.make()}); err == nil {
				t.Fatal("coverage graph must reject duplicate store/observation/revision nodes")
			}
		})
	}
}

func TestRepair_CoverageGraphPreservesLateUnresolvedReferences(t *testing.T) {
	t.Parallel()

	observation := validV2Observation(t)
	observation.Charges = []metering.ReportedCharge{{
		ChargeItemID: "aggregate",
		Amount:       decimalPtr("2"),
		Currency:     "USD",
		Kind:         metering.ChargeKindAggregate,
		Covers: []metering.ChargeCoverageRef{{
			Ref: metering.ChargeRef{
				StoreID:       "store-1",
				ObservationID: "late-child",
				Revision:      1,
				ChargeItemID:  "child",
			},
			Relation: metering.CoverageInclusive,
		}},
	}}
	if err := metering.ValidateCoverageGraph([]metering.Observation{observation}); err != nil {
		t.Fatalf("unresolved late coverage reference must remain pending: %v", err)
	}

	correction := validV2Observation(t)
	correction.ID = "correction"
	correction.SourceEventKey = "correction-event"
	correction.Semantics = metering.SemanticsCorrection
	correction.Supersedes = []metering.ObservationRef{{
		StoreID:       "store-1",
		ObservationID: "late-prior",
		Revision:      1,
		PayloadHash:   "exact-hash-pending-resolution",
	}}
	if err := metering.ValidateSupersessionGraph([]metering.Observation{correction}); err != nil {
		t.Fatalf("unresolved exact supersession reference must remain pending: %v", err)
	}
}

func TestRepair_SupersessionUnknownHashRequiresTrustedLegacyTuple(t *testing.T) {
	t.Parallel()

	prior := validV2Observation(t)
	prior.ID = "v2-prior"
	prior.SourceEventKey = "v2-prior-event"
	correction := validV2Observation(t)
	correction.ID = "v2-correction"
	correction.SourceEventKey = "v2-correction-event"
	correction.Semantics = metering.SemanticsCorrection
	correction.Supersedes = []metering.ObservationRef{{
		StoreID:       "store-1",
		ObservationID: prior.ID,
		Revision:      prior.Revision,
		PayloadHash:   metering.LegacyV1UnknownHash,
	}}
	if err := metering.ValidateSupersessionGraph([]metering.Observation{prior, correction}); err == nil {
		t.Fatal("generic V2 correction must not use the legacy unknown-hash escape")
	}

	priorWire, err := json.Marshal(prior)
	if err != nil {
		t.Fatal(err)
	}
	var genericPrior metering.Observation
	if err := json.Unmarshal(priorWire, &genericPrior); err != nil {
		t.Fatal(err)
	}
	if err := genericPrior.Validate(); err != nil {
		t.Fatalf("generic V2 prior should remain inspectable: %v", err)
	}
	if err := correction.Validate(); err == nil {
		t.Fatal("generic V2 correction must reject the unknown hash before graph resolution")
	}
}

func TestRepair_SupersessionRequiresExactHashForV2AndPreservesTrustedV1Hash(t *testing.T) {
	t.Parallel()

	prior := validV2Observation(t)
	prior.ID = "exact-prior"
	prior.SourceEventKey = "exact-prior-event"
	correction := validV2Observation(t)
	correction.ID = "exact-correction"
	correction.SourceEventKey = "exact-correction-event"
	correction.Semantics = metering.SemanticsCorrection
	correction.Supersedes = []metering.ObservationRef{{
		StoreID:       "store-1",
		ObservationID: prior.ID,
		Revision:      prior.Revision,
		PayloadHash:   prior.Fingerprint(),
	}}
	if err := metering.ValidateSupersessionGraph([]metering.Observation{prior, correction}); err != nil {
		t.Fatalf("exact V2 supersession hash must resolve: %v", err)
	}

	legacyPrior, legacyCorrection := trustedLegacyCorrectionPair(t)
	if err := metering.ValidateSupersessionGraph([]metering.Observation{legacyPrior, legacyCorrection}); err != nil {
		t.Fatalf("trusted V1 unknown-hash supersession must remain replayable: %v", err)
	}

	legacyPriorWire, err := json.Marshal(legacyPrior)
	if err != nil {
		t.Fatal(err)
	}
	var genericLegacyPrior metering.Observation
	if err := json.Unmarshal(legacyPriorWire, &genericLegacyPrior); err != nil {
		t.Fatal(err)
	}
	if err := metering.ValidateSupersessionGraph([]metering.Observation{genericLegacyPrior, legacyCorrection}); err == nil {
		t.Fatal("generic JSON decoding must not prove a legacy referenced prior record")
	}
}

func TestRepair_SupersessionRejectsMixedUnknownAndExactHashes(t *testing.T) {
	t.Parallel()

	prior := validV2Observation(t)
	correction := validV2Observation(t)
	correction.ID = "mixed-hash-correction"
	correction.SourceEventKey = "mixed-hash-event"
	correction.Semantics = metering.SemanticsCorrection
	correction.Supersedes = []metering.ObservationRef{
		{
			StoreID:       "store-1",
			ObservationID: prior.ID,
			Revision:      prior.Revision,
			PayloadHash:   metering.LegacyV1UnknownHash,
		},
		{
			StoreID:       "store-1",
			ObservationID: prior.ID,
			Revision:      prior.Revision,
			PayloadHash:   prior.Fingerprint(),
		},
	}
	if err := correction.Validate(); err == nil {
		t.Fatal("one V2 revision cannot be referenced with both unknown and exact hashes")
	}
}

func trustedLegacyCorrectionPair(t *testing.T) (metering.Observation, metering.Observation) {
	t.Helper()
	base := metering.Fact{
		StreamID: "legacy-stream", Perspective: metering.PerspectiveOperator,
		Boundary: metering.BoundaryBackendIngress, Lifecycle: metering.LifecycleBackendAttempt,
		Correlation: metering.Correlation{RequestID: "legacy-request", ALegID: "legacy-a", BLegID: "legacy-b", AttemptID: "legacy-attempt"},
		Source:      metering.SourceProviderReported, Authority: metering.AuthorityAuthoritative,
		Presence: metering.PresencePresent, Quantities: []metering.Quantity{{
			Component: metering.ComponentOutputToken, Unit: metering.UnitToken, Value: 2, Present: true,
		}},
	}
	priorFact := base
	priorFact.FactID = "legacy-prior"
	priorFact.Sequence = 1
	priorFact.Kind = metering.FactKindDelta
	correctionFact := base
	correctionFact.FactID = "legacy-correction"
	correctionFact.Sequence = 2
	correctionFact.Kind = metering.FactKindCorrection
	correctionFact.Supersedes = []string{priorFact.FactID}
	prior, err := metering.ObservationFromFact(priorFact)
	if err != nil {
		t.Fatal(err)
	}
	correction, err := metering.ObservationFromFact(correctionFact)
	if err != nil {
		t.Fatal(err)
	}
	return prior, correction
}

//go:embed testdata/multimodal_vectors.json
var multimodalVectorsFixture []byte

func TestV2_DecimalNormalizesAndConvertsCheckedNanos(t *testing.T) {
	t.Parallel()
	cases := []struct {
		raw       string
		canonical string
		nanos     int64
	}{
		{raw: "001.2300", canonical: "123/2", nanos: 1_230_000_000},
		{raw: "1.25e-1", canonical: "125/3", nanos: 125_000_000},
		{raw: "-0.000", canonical: "0/0", nanos: 0},
		{raw: "0.000000001", canonical: "1/9", nanos: 1},
	}
	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			d, err := metering.ParseDecimal(tc.raw)
			if err != nil {
				t.Fatal(err)
			}
			if got := d.CanonicalString(); got != tc.canonical {
				t.Fatalf("canonical=%q want %q", got, tc.canonical)
			}
			got, err := d.ToNanoUnits()
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.nanos {
				t.Fatalf("nanos=%d want %d", got, tc.nanos)
			}
		})
	}
	if got := (metering.Decimal{Coefficient: "1000", Scale: 2}).CanonicalString(); got != "10/0" {
		t.Fatalf("fractional scale normalization changed value: got %q want %q", got, "10/0")
	}
	for _, raw := range []string{"1e-19", "1e39", "NaN", "Infinity", " 1", "1 "} {
		if _, err := metering.ParseDecimal(raw); err == nil {
			t.Fatalf("ParseDecimal(%q) must reject out-of-contract value", raw)
		}
	}
	fine, err := metering.ParseDecimal("1.0000000001")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fine.ToNanoUnits(); err == nil {
		t.Fatal("sub-nano precision must be rejected at the checked ledger boundary")
	}
}

func TestV2_DecimalBoundsAndPresence(t *testing.T) {
	t.Parallel()
	if err := (metering.Decimal{Coefficient: "0001", Scale: 2}).Validate(); err == nil {
		t.Fatal("noncanonical coefficient must be rejected by Validate")
	}
	if err := (metering.Decimal{Coefficient: "1", Scale: 19}).Validate(); err == nil {
		t.Fatal("scale above 18 must be rejected")
	}
	if _, err := (metering.Decimal{Coefficient: "1", Scale: 10}).ToNanoUnits(); err == nil {
		t.Fatal("fractional ledger nano must not be rounded silently")
	}
	if _, err := (metering.Decimal{Coefficient: strings.Repeat("9", 39)}).Normalize(); err == nil {
		t.Fatal("coefficient above 38 digits must be rejected")
	}
}

func TestV2_ComponentKeyDirectionQualifiersAndCanonicalBytes(t *testing.T) {
	t.Parallel()
	input := metering.ComponentKey{
		Direction: metering.DirectionInput,
		Component: "image",
		Unit:      metering.UnitImage,
		SchemaID:  "provider:image:v1",
		Dimensions: []metering.Dimension{
			{Name: "quality", Value: "high"},
			{Name: "width", Value: "1024"},
		},
	}
	output := input
	output.Direction = metering.DirectionOutput
	if input.Equal(output) || input.CanonicalKey() == output.CanonicalKey() || input.Fingerprint() == output.Fingerprint() {
		t.Fatal("input and output keys must remain distinct")
	}
	reordered := input
	reordered.Dimensions = []metering.Dimension{{Name: "width", Value: "1024"}, {Name: "quality", Value: "high"}}
	if !input.Equal(reordered) || input.CanonicalKey() != reordered.CanonicalKey() {
		t.Fatal("dimension order must not affect canonical identity")
	}
	inputJSON, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	reorderedJSON, err := json.Marshal(reordered)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(inputJSON, reorderedJSON) {
		t.Fatal("direct ComponentKey JSON must use canonical dimension order")
	}
	if err := (metering.ComponentKey{Direction: metering.DirectionInput, Component: "image", Unit: metering.UnitImage, Dimensions: []metering.Dimension{{Name: "quality", Value: "high"}, {Name: "quality", Value: "low"}}}).Validate(); err == nil {
		t.Fatal("duplicate dimension names must be rejected")
	}
	unknown := metering.ComponentKey{Direction: metering.DirectionNone, Component: "vendor:credits", Unit: "credit", SchemaID: "vendor:credits:v1"}
	if err := unknown.Validate(); err != nil {
		t.Fatalf("schema-qualified unknown component should be retainable: %v", err)
	}
	if err := (metering.ComponentKey{Direction: metering.FlowDirection("resource"), Component: "storage", Unit: metering.UnitByteSecond, SchemaID: "resource:v1"}).Validate(); err == nil {
		t.Fatal("resource must remain a subject, not a flow direction")
	}
	if err := (metering.ComponentKey{Direction: metering.DirectionInput, Component: metering.ComponentStorage, Unit: metering.UnitByteSecond}).Validate(); err == nil {
		t.Fatal("resource storage must use direction none")
	}
}

func TestV2_MultimodalNativeUnitsRoundTripFromFixture(t *testing.T) {
	t.Parallel()
	var vectors []struct {
		Media      string            `json:"media"`
		Direction  string            `json:"direction"`
		Unit       string            `json:"unit"`
		Qualifiers map[string]string `json:"qualifiers"`
	}
	if err := json.Unmarshal(multimodalVectorsFixture, &vectors); err != nil {
		t.Fatal(err)
	}
	for i, vector := range vectors {
		direction := metering.DirectionNone
		switch vector.Direction {
		case "input":
			direction = metering.DirectionInput
		case "output":
			direction = metering.DirectionOutput
		case "none":
		default:
			t.Fatalf("vector %d has unknown direction %q", i, vector.Direction)
		}
		dimensions := make([]metering.Dimension, 0, len(vector.Qualifiers))
		for name, value := range vector.Qualifiers {
			dimensions = append(dimensions, metering.Dimension{Name: name, Value: value})
		}
		key := metering.ComponentKey{Direction: direction, Component: vector.Media, Unit: vector.Unit, SchemaID: "fixture:multimodal:v1", Dimensions: dimensions}
		if err := key.Validate(); err != nil {
			t.Fatalf("vector %d (%s/%s/%s): %v", i, vector.Media, vector.Direction, vector.Unit, err)
		}
		wire, err := json.Marshal(key)
		if err != nil {
			t.Fatal(err)
		}
		var roundTrip metering.ComponentKey
		if err := json.Unmarshal(wire, &roundTrip); err != nil {
			t.Fatal(err)
		}
		if !roundTrip.Equal(key) {
			t.Fatalf("vector %d key changed across JSON round-trip: %#v != %#v", i, roundTrip, key)
		}
	}
}

func TestV2_ComponentSchemaRequiresExplicitRelationshipSemantics(t *testing.T) {
	t.Parallel()
	parent := metering.ComponentKey{Direction: metering.DirectionInput, Component: metering.ComponentInputToken, Unit: metering.UnitToken, SchemaID: "token:v1"}
	child := metering.ComponentKey{Direction: metering.DirectionInput, Component: metering.ComponentCacheReadInputToken, Unit: metering.UnitToken, SchemaID: "token:v1"}
	schema := metering.ComponentSchema{ID: "token:v1", Version: "1", Relationships: []metering.ComponentRelationship{{Kind: metering.RelationshipSubset, Parent: parent, Child: child}}}
	if err := schema.Validate(); err != nil {
		t.Fatal(err)
	}
	transformChild := metering.ComponentKey{Direction: metering.DirectionOutput, Component: metering.ComponentAudio, Unit: metering.UnitSecond, SchemaID: "token:v1"}
	transform := metering.ComponentSchema{ID: "token:v1", Version: "1", Relationships: []metering.ComponentRelationship{{Kind: metering.RelationshipTransform, Parent: parent, Child: transformChild}}}
	if err := transform.Validate(); err != nil {
		t.Fatal(err)
	}
	invalid := metering.ComponentSchema{ID: "token:v1", Version: "1", Relationships: []metering.ComponentRelationship{{Kind: metering.RelationshipAggregate, Parent: parent, Child: transformChild}}}
	if err := invalid.Validate(); err == nil {
		t.Fatal("non-transform relationships must not silently convert units")
	}
}

func TestV2_ObservationPreservesPresenceProvenanceAndDeepClone(t *testing.T) {
	t.Parallel()
	n := metering.Decimal{Coefficient: "125", Scale: 1}
	obs := validV2Observation(t)
	obs.Measures = []metering.Measure{
		{Key: mediaKey(metering.DirectionInput, metering.UnitSecond), Value: &n, Quality: metering.QualityObserved, MethodRef: "adapter:duration"},
		{Key: mediaKey(metering.DirectionOutput, metering.UnitSecond), Value: nil, Quality: metering.QualityUnavailable, Reason: "provider omitted"},
	}
	obs.Evidence = []metering.SafeEvidenceField{{Path: "$.usage.audio_seconds", Lexeme: "12.5", Present: true, Acquisition: "provider_response"}}
	if err := obs.Validate(); err != nil {
		t.Fatal(err)
	}
	clone := obs.Clone()
	clone.Measures[0].Key.Dimensions[0].Value = "changed"
	clone.Measures[0].Value.Coefficient = "999"
	clone.Evidence[0].Lexeme = "0"
	if obs.Measures[0].Key.Dimensions[0].Value == "changed" || obs.Measures[0].Value.Coefficient == "999" || obs.Evidence[0].Lexeme == "0" {
		t.Fatal("Clone must deep-copy nested slices and decimal pointers")
	}
	first, err := obs.CanonicalJSON()
	if err != nil {
		t.Fatal(err)
	}
	clone.Measures[0].Key.Dimensions = append(clone.Measures[0].Key.Dimensions, metering.Dimension{Name: "extra", Value: "x"})
	second, err := obs.CanonicalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("canonical serialization must be deterministic")
	}
	wire, err := json.Marshal(obs)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(wire, []byte("prompt")) || bytes.Contains(wire, []byte("secret")) {
		t.Fatal("observation wire shape must not expose raw sensitive payload fields")
	}
}

func TestV2_ObservationRejectsContradictoryProvenance(t *testing.T) {
	t.Parallel()
	obs := validV2Observation(t)
	obs.Origin = metering.OriginLocal
	if err := obs.Validate(); err == nil {
		t.Fatal("provider-response acquisition must not be labelled local origin")
	}
	obs = validV2Observation(t)
	obs.Origin = metering.OriginProvider
	obs.Acquisition = metering.AcquisitionStatementImporter
	if err := obs.Validate(); err == nil {
		t.Fatal("statement-import acquisition must not be labelled provider origin")
	}
	obs = validV2Observation(t)
	obs.Authority = metering.AuthorityVerifiedStatement
	if err := obs.Validate(); err == nil {
		t.Fatal("verified statement authority must retain statement origin")
	}
}

func TestV2_SubjectUnionAndCorrelationRejectForeignCombinations(t *testing.T) {
	t.Parallel()
	base := validV2Observation(t)
	base.Subject = metering.SubjectRef{Kind: metering.SubjectBLeg, StoreID: "store-1", ALegID: "a-1", BillingCallID: "call-1", BLegID: "b-1"}
	base.Correlation.BLegID = "b-1"
	if err := base.Validate(); err != nil {
		t.Fatal(err)
	}
	foreign := base
	foreign.Subject.Kind = metering.SubjectAccountWindow
	foreign.Subject.BLegID = "b-1"
	foreign.Subject.ProviderAccountKey = "acct-1"
	foreign.Subject.PoolID = "primary"
	foreign.Subject.WindowID = "minute"
	if err := foreign.Validate(); err == nil {
		t.Fatal("account-window subject must reject B-leg lineage fields")
	}
	foreign = base
	foreign.Correlation.BLegID = "other-b-leg"
	if err := foreign.Validate(); err == nil {
		t.Fatal("subject/correlation B-leg mismatch must be rejected")
	}
}

func TestV2_ChargeCoverageStoreScopeAndCycles(t *testing.T) {
	t.Parallel()
	base := validV2Observation(t)
	base.Charges = []metering.ReportedCharge{
		{
			ChargeItemID: "aggregate", Amount: decimalPtr("12"), Currency: "USD", Kind: metering.ChargeKindAggregate,
			Covers: []metering.ChargeCoverageRef{{Ref: metering.ChargeRef{StoreID: "store-1", ObservationID: "obs-1", Revision: 1, ChargeItemID: "input"}, Relation: metering.CoverageInclusive}},
		},
	}
	if err := base.Validate(); err != nil {
		t.Fatal(err)
	}
	badStore := base
	badStore.Charges[0].Covers[0].Ref.StoreID = "other-store"
	if err := badStore.Validate(); err == nil {
		t.Fatal("cross-store charge coverage must be rejected")
	}
	cycleA := base
	cycleB := base
	cycleA.ID, cycleB.ID = "obs-a", "obs-b"
	cycleA.SourceEventKey, cycleB.SourceEventKey = "event-a", "event-b"
	cycleA.Charges[0].Covers[0].Ref.ObservationID = "obs-b"
	cycleA.Charges[0].Covers[0].Ref.ChargeItemID = "child"
	cycleB.Charges = []metering.ReportedCharge{{
		ChargeItemID: "child", Amount: decimalPtr("1"), Currency: "USD", Kind: metering.ChargeKindComponent,
		Covers: []metering.ChargeCoverageRef{{Ref: metering.ChargeRef{StoreID: "store-1", ObservationID: "obs-a", Revision: 1, ChargeItemID: "aggregate"}, Relation: metering.CoverageInclusive}},
	}}
	if err := metering.ValidateCoverageGraph([]metering.Observation{cycleA, cycleB}); err == nil {
		t.Fatal("coverage cycle must be rejected")
	}
	contradictory := base
	contradictory.Charges[0].Covers = append(contradictory.Charges[0].Covers, metering.ChargeCoverageRef{Ref: metering.ChargeRef{StoreID: "store-1", ObservationID: "obs-1", Revision: 1, ChargeItemID: "input"}, Relation: metering.CoverageAdditive})
	if err := contradictory.Validate(); err == nil {
		t.Fatal("inclusive/additive duplicate edge must be rejected")
	}
}

func TestV2_SupersessionGraphRejectsCyclesAndCrossSubjectCorrections(t *testing.T) {
	t.Parallel()
	a := validV2Observation(t)
	a.ID, a.SourceEventKey, a.Semantics = "revision-a", "event-a", metering.SemanticsCorrection
	a.Supersedes = []metering.ObservationRef{{StoreID: "store-1", ObservationID: "revision-b", Revision: 1, PayloadHash: metering.LegacyV1UnknownHash}}
	b := validV2Observation(t)
	b.ID, b.SourceEventKey, b.Semantics = "revision-b", "event-b", metering.SemanticsCorrection
	b.Supersedes = []metering.ObservationRef{{StoreID: "store-1", ObservationID: "revision-a", Revision: 1, PayloadHash: metering.LegacyV1UnknownHash}}
	if err := metering.ValidateSupersessionGraph([]metering.Observation{a, b}); err == nil {
		t.Fatal("supersession cycle must be rejected")
	}
	prior := validV2Observation(t)
	prior.ID, prior.SourceEventKey = "prior", "prior-event"
	current := validV2Observation(t)
	current.ID, current.SourceEventKey, current.Semantics = "correction", "correction-event", metering.SemanticsCorrection
	current.Subject.BLegID, current.Correlation.BLegID = "other-b-leg", "other-b-leg"
	current.Supersedes = []metering.ObservationRef{{StoreID: "store-1", ObservationID: prior.ID, Revision: prior.Revision, PayloadHash: prior.Fingerprint()}}
	if err := metering.ValidateSupersessionGraph([]metering.Observation{prior, current}); err == nil {
		t.Fatal("correction across B-leg subjects must be rejected")
	}
}

func TestV2_ObservationRejectsDuplicateRevisionAndEvidenceReferences(t *testing.T) {
	t.Parallel()
	obs := validV2Observation(t)
	obs.Semantics = metering.SemanticsCorrection
	obs.Supersedes = []metering.ObservationRef{
		{StoreID: "store-1", ObservationID: "prior", Revision: 1, PayloadHash: "hash-a"},
		{StoreID: "store-1", ObservationID: "prior", Revision: 1, PayloadHash: "hash-b"},
	}
	if err := obs.Validate(); err == nil {
		t.Fatal("contradictory supersession payload hashes must be rejected")
	}
	obs = validV2Observation(t)
	obs.Evidence = []metering.SafeEvidenceField{
		{Path: "$.usage.audio_seconds", Lexeme: "1", Present: true, Acquisition: metering.AcquisitionProviderResponse},
		{Name: "$.usage.audio_seconds", Value: "1", Present: true, Acquisition: metering.AcquisitionProviderResponse},
	}
	if err := obs.Validate(); err == nil {
		t.Fatal("duplicate safe evidence identity must be rejected")
	}
}

func TestV2_V1ProjectionPreservesLegacyIdentityAndRejectsNonRepresentable(t *testing.T) {
	t.Parallel()
	f := metering.Fact{
		FactID: "fact-1", StreamID: "stream-1", Sequence: 3, Kind: metering.FactKindCumulative,
		Perspective: metering.PerspectiveOperator, Boundary: metering.BoundaryBackendIngress,
		Lifecycle:   metering.LifecycleBackendAttempt,
		Correlation: metering.Correlation{RequestID: "req-1", ALegID: "a-1", BLegID: "b-1", AttemptID: "attempt-1"},
		Source:      metering.SourceProviderReported, Authority: metering.AuthorityAuthoritative, Presence: metering.PresencePresent,
		Quantities: []metering.Quantity{{Component: metering.ComponentOutputToken, Unit: metering.UnitToken, Value: 12, Present: true}},
	}
	if err := f.Validate(); err != nil {
		t.Fatal(err)
	}
	obs, err := metering.ObservationFromFact(f)
	if err != nil {
		t.Fatal(err)
	}
	if obs.SourceEventKey != f.SourceEventKey() || obs.MappingRef != metering.LegacyV1MappingRef {
		t.Fatalf("legacy identity/mapping changed: obs=%+v factkey=%q", obs, f.SourceEventKey())
	}
	projected, err := metering.ProjectObservationToFact(obs)
	if err != nil {
		t.Fatal(err)
	}
	if projected.FactID != f.FactID || projected.StreamID != f.StreamID || projected.Quantities[0].Value != 12 {
		t.Fatalf("lossless projection=%+v", projected)
	}
	if _, err := metering.ObservationFromFact(projected); !errors.Is(err, metering.ErrV1Projection) {
		t.Fatalf("V1 projection must not re-enter V2 authority, err=%v", err)
	}
	nonInteger := obs
	nonInteger.Measures = []metering.Measure{{Key: mediaKey(metering.DirectionInput, metering.UnitSecond), Value: decimalPtr("1.5"), Quality: metering.QualityObserved}}
	if _, err := metering.ProjectObservationToFact(nonInteger); err == nil {
		t.Fatal("non-integer native measure must not be projected to V1 token/count DTO")
	}
	f.Money = &metering.MoneyObservation{Present: false}
	obs, err = metering.ObservationFromFact(f)
	if err != nil {
		t.Fatal(err)
	}
	projected, err = metering.ProjectObservationToFact(obs)
	if err != nil || projected.Money == nil || projected.Money.Present {
		t.Fatalf("absent V1 money changed across bridge: money=%+v err=%v", projected.Money, err)
	}
	f.Money = &metering.MoneyObservation{NanoUnits: 0, Currency: "USD", Present: true}
	obs, err = metering.ObservationFromFact(f)
	if err != nil {
		t.Fatal(err)
	}
	projected, err = metering.ProjectObservationToFact(obs)
	if err != nil || projected.Money == nil || !projected.Money.Present || projected.Money.NanoUnits != 0 {
		t.Fatalf("explicit V1 zero money changed across bridge: money=%+v err=%v", projected.Money, err)
	}
}

func validV2Observation(t *testing.T) metering.Observation {
	t.Helper()
	now := time.Unix(1_700_000_000, 0).UTC()
	return metering.Observation{
		Version: 2, ID: "obs-1", SourceEventKey: "event-1", Revision: 1, StreamID: "stream-1", Sequence: 1,
		Origin: metering.OriginProvider, Acquisition: metering.AcquisitionProviderResponse, Authority: metering.AuthorityObservedClaim,
		Perspective: metering.PerspectiveOperator, Boundary: metering.BoundaryBackendIngress, Lifecycle: metering.LifecycleBackendAttempt,
		Subject:     metering.SubjectRef{Kind: metering.SubjectBLeg, StoreID: "store-1", ALegID: "a-1", BillingCallID: "call-1", BLegID: "b-1"},
		Correlation: metering.CorrelationV2{StoreID: "store-1", RequestID: "req-1", CallID: "call-1", BillingCallID: "call-1", ALegID: "a-1", BLegID: "b-1", AttemptID: "attempt-1"},
		Semantics:   metering.SemanticsDelta, ObservedAt: now, ReceivedAt: now, MappingRef: "provider:test:v1",
		Measures: []metering.Measure{{Key: mediaKey(metering.DirectionInput, metering.UnitSecond), Value: decimalPtr("1"), Quality: metering.QualityObserved}},
	}
}

func mediaKey(direction metering.FlowDirection, unit string) metering.ComponentKey {
	return metering.ComponentKey{Direction: direction, Component: "audio", Unit: unit, SchemaID: "provider:audio:v1", Dimensions: []metering.Dimension{{Name: "channels", Value: "1"}}}
}

func decimalPtr(raw string) *metering.Decimal {
	d, err := metering.ParseDecimal(raw)
	if err != nil {
		panic(err)
	}
	return &d
}

func TestRepairSafeEvidenceUsesEconomicLocationsAndValidLexemes(t *testing.T) {
	t.Parallel()

	accepted := []metering.SafeEvidenceField{
		{Path: "$.usage.audio_seconds", Lexeme: "12.5", Present: true, Acquisition: metering.AcquisitionProviderResponse},
		{Path: "$.provider_schema.custom_cost", Lexeme: "0.25", Present: true, Acquisition: metering.AcquisitionProviderResponse},
		{Name: "X-Usage-Output-Tokens", Value: "42", Present: true, Acquisition: metering.AcquisitionProviderHeader},
		{Name: "x-request-id", Value: "request-1", Present: true, Acquisition: metering.AcquisitionProviderHeader},
	}
	for _, field := range accepted {
		if err := field.Validate(); err != nil {
			t.Errorf("safe economic evidence rejected: %+v: %v", field, err)
		}
	}

	rejected := []metering.SafeEvidenceField{
		{Path: "$.provider.payload", Lexeme: "value", Present: true, Acquisition: metering.AcquisitionProviderResponse},
		{Path: "$.arbitrary.tokens", Lexeme: "42", Present: true, Acquisition: metering.AcquisitionProviderResponse},
		{Path: "$.provider_schema.payload_bytes", Lexeme: "42", Present: true, Acquisition: metering.AcquisitionProviderResponse},
		{Path: "$.prompt.text", Lexeme: "do not retain", Present: true, Acquisition: metering.AcquisitionProviderResponse},
		{Path: "$.tool_args.query", Lexeme: "secret query", Present: true, Acquisition: metering.AcquisitionProviderResponse},
		{Path: "$.ciphertext", Lexeme: "opaque", Present: true, Acquisition: metering.AcquisitionProviderResponse},
		{Path: "$.output.text", Lexeme: "model output", Present: true, Acquisition: metering.AcquisitionProviderResponse},
		{Name: "Authorization", Value: "Bearer secret", Present: true, Acquisition: metering.AcquisitionProviderHeader},
		{Name: "Cookie", Value: "session=secret", Present: true, Acquisition: metering.AcquisitionProviderHeader},
		{Name: "X-Api-Key", Value: "secret", Present: true, Acquisition: metering.AcquisitionProviderHeader},
		{Name: "x-provider-custom-field", Value: "value", Present: true, Acquisition: metering.AcquisitionProviderHeader},
		{Name: "X-Usage-Anything-Bytes", Value: "42", Present: true, Acquisition: metering.AcquisitionProviderHeader},
		{Name: "X-Usage-Output-Tokens-Anything", Value: "42", Present: true, Acquisition: metering.AcquisitionProviderHeader},
		{Name: "X-Usage-Output-Text", Value: "model output", Present: true, Acquisition: metering.AcquisitionProviderHeader},
		{Path: "$.usage.audio_seconds", Lexeme: string([]byte{0xff}), Present: true, Acquisition: metering.AcquisitionProviderResponse},
		{Path: "$.usage.audio_seconds", Lexeme: "value", Present: true, Acquisition: "provider_custom"},
	}
	for _, field := range rejected {
		if err := field.Validate(); err == nil {
			t.Errorf("unsafe or unbounded evidence accepted: %+v", field)
		}
	}
	malformedJSON := append([]byte(`{"path":"$.usage.audio_seconds","lexeme":"`), 0xff)
	malformedJSON = append(malformedJSON, []byte(`","present":true,"acquisition":"provider_response"}`)...)
	var malformed metering.SafeEvidenceField
	if err := json.Unmarshal(malformedJSON, &malformed); err == nil {
		t.Fatal("malformed UTF-8 evidence JSON must be rejected before replacement decoding")
	}
}

func TestRepairObservationRetainsExplicitAxesAndV1Scope(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0).UTC()
	wantScope := scope.PrincipalScopeView{
		SubjectKind: scope.SubjectService,
		PrincipalID: scope.Known("principal-1"),
		TenantID:    scope.Known("tenant-1"),
		Roles:       []string{"operator"},
		SafeClaims:  map[string]string{"tier": "gold"},
		Origin:      scope.OriginClient,
	}
	fact := metering.Fact{
		FactID: "fact-scope", StreamID: "stream-1", Sequence: 3,
		Kind: metering.FactKindDelta, Perspective: metering.PerspectiveOperator,
		Boundary: metering.BoundaryBackendEgress, Lifecycle: metering.LifecycleBackendAttempt,
		Correlation: metering.Correlation{RequestID: "request-1", ALegID: "a-1", BLegID: "b-1", AttemptID: "attempt-1"},
		Scope:       wantScope,
		Source:      metering.SourceProviderReported, Authority: metering.AuthorityAuthoritative,
		Presence: metering.PresencePresent, RecordedAt: now,
		Quantities: []metering.Quantity{{Component: metering.ComponentOutputToken, Unit: metering.UnitToken, Value: 12, Present: true}},
	}
	observation, err := metering.ObservationFromFact(fact)
	if err != nil {
		t.Fatal(err)
	}
	if observation.Perspective != fact.Perspective || observation.Boundary != fact.Boundary || observation.Lifecycle != fact.Lifecycle {
		t.Fatalf("V1 axes were not retained: got perspective=%q boundary=%q lifecycle=%q", observation.Perspective, observation.Boundary, observation.Lifecycle)
	}
	if !reflect.DeepEqual(observation.Scope, fact.Scope) {
		t.Fatalf("V1 scope was not retained: got=%+v want=%+v", observation.Scope, fact.Scope)
	}

	projectedInput := validV2Observation(t)
	projectedInput.Origin = metering.OriginLocal
	projectedInput.Acquisition = metering.AcquisitionLocalEstimator
	projectedInput.Authority = metering.AuthorityEstimatedClaim
	projectedInput.Perspective = metering.PerspectiveCustomer
	projectedInput.Boundary = metering.BoundaryFrontendEgress
	projectedInput.Lifecycle = metering.LifecycleLogicalRequest
	projectedInput.Subject = metering.SubjectRef{Kind: metering.SubjectRequest, StoreID: "store-1", RequestID: "request-1"}
	projectedInput.Correlation = metering.CorrelationV2{StoreID: "store-1", RequestID: "request-1"}
	projectedInput.Scope = wantScope
	projectedInput.Measures = []metering.Measure{{
		Key:   metering.ComponentKey{Direction: metering.DirectionOutput, Component: metering.ComponentOutputToken, Unit: metering.UnitToken, SchemaID: metering.DefaultInclusionSchemaID},
		Value: decimalPtr("12"), Quality: metering.QualityObserved,
	}}

	projected, err := metering.ProjectObservationToFact(projectedInput)
	if err != nil {
		t.Fatal(err)
	}
	if projected.Perspective != projectedInput.Perspective || projected.Boundary != projectedInput.Boundary || projected.Lifecycle != projectedInput.Lifecycle {
		t.Fatalf("V2 explicit axes were inferred/replaced: got perspective=%q boundary=%q lifecycle=%q", projected.Perspective, projected.Boundary, projected.Lifecycle)
	}
	if !reflect.DeepEqual(projected.Scope, projectedInput.Scope) {
		t.Fatalf("V2 scope was not retained: got=%+v want=%+v", projected.Scope, projectedInput.Scope)
	}
}

func TestRepairProviderInferenceRequiresBLegAndAttemptLineage(t *testing.T) {
	t.Parallel()

	requestScoped := validV2Observation(t)
	requestScoped.Subject = metering.SubjectRef{Kind: metering.SubjectRequest, StoreID: "store-1", RequestID: "request-1"}
	requestScoped.Correlation = metering.CorrelationV2{StoreID: "store-1", RequestID: "request-1"}
	if err := requestScoped.Validate(); err == nil {
		t.Fatal("provider inference usage must not use a request subject without a B-leg")
	}

	standaloneAttempt := validV2Observation(t)
	standaloneAttempt.Correlation.BLegID = ""
	standaloneAttempt.Correlation.AttemptSeq = 2
	if err := standaloneAttempt.Validate(); err == nil {
		t.Fatal("AttemptSeq must not be accepted as standalone ownership")
	}
	if err := (metering.CorrelationV2{StoreID: "store-1", AttemptSeq: 2}).Validate(); err == nil {
		t.Fatal("CorrelationV2 must reject standalone AttemptSeq")
	}

	withoutProviderChargeID := validV2Observation(t)
	withoutProviderChargeID.Correlation.ProviderChargeID = ""
	withoutProviderChargeID.Subject.ProviderChargeID = ""
	if err := withoutProviderChargeID.Validate(); err != nil {
		t.Fatalf("ProviderChargeID must remain optional for a B-leg: %v", err)
	}

	legacyFact := metering.Fact{
		FactID: "legacy-request", StreamID: "stream-1", Sequence: 2, Kind: metering.FactKindDelta,
		Perspective: metering.PerspectiveOperator, Boundary: metering.BoundaryBackendIngress,
		Lifecycle:   metering.LifecycleBackendAttempt,
		Correlation: metering.Correlation{RequestID: "request-legacy"},
		Source:      metering.SourceProviderReported, Authority: metering.AuthorityAuthoritative,
		Presence:   metering.PresencePresent,
		Quantities: []metering.Quantity{{Component: metering.ComponentOutputToken, Unit: metering.UnitToken, Value: 1, Present: true}},
	}
	legacyObservation, err := metering.ObservationFromFact(legacyFact)
	if err != nil {
		t.Fatalf("legacy provider request shape must remain readable: %v", err)
	}
	wire, err := json.Marshal(legacyObservation)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := metering.ReadLegacyV1Observation(wire)
	if err != nil {
		t.Fatal(err)
	}
	if err := decoded.Validate(); err != nil {
		t.Fatalf("persisted legacy provider request shape must remain validateable: %v", err)
	}
	spoofedLegacy := legacyObservation
	spoofedLegacy.Acquisition = metering.AcquisitionProviderResponse
	if err := spoofedLegacy.Validate(); err == nil {
		t.Fatal("provider response must not opt into the private legacy request exception")
	}

	for _, unsupported := range []struct {
		name      string
		source    metering.Source
		authority metering.Authority
	}{
		{name: "derived", source: metering.SourceDerived, authority: metering.AuthorityAuthoritative},
		{name: "configured", source: metering.SourceConfigured, authority: metering.AuthorityAuthoritative},
		{name: "delegated", source: metering.SourceObserved, authority: metering.AuthorityDelegated},
		{name: "advisory", source: metering.SourceObserved, authority: metering.AuthorityAdvisory},
	} {
		legacyFact.Source, legacyFact.Authority = unsupported.source, unsupported.authority
		if _, err := metering.ObservationFromFact(legacyFact); !errors.Is(err, metering.ErrUnrepresentableV1) {
			t.Errorf("%s V1 provenance must fail closed, err=%v", unsupported.name, err)
		}
	}
}

func TestRepairAccountWindowGaugeAndResourceSemantics(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0).UTC()

	accountWindow := validV2Observation(t)
	accountWindow.ID = "account-window"
	accountWindow.Subject = metering.SubjectRef{
		Kind: metering.SubjectAccountWindow, StoreID: "store-1", ProviderAccountKey: "provider-account",
		PoolID: "primary", WindowID: "minute", ResetAt: now.Add(time.Minute),
	}
	accountWindow.Correlation = metering.CorrelationV2{StoreID: "store-1", ProviderAccountKey: "provider-account"}
	accountWindow.Semantics = metering.SemanticsGauge
	accountWindow.Measures = []metering.Measure{{
		Key:   metering.ComponentKey{Direction: metering.DirectionNone, Component: "provider:account_utilization", Unit: metering.UnitPercent, SchemaID: "provider:account:v1"},
		Value: decimalPtr("12.5"), Quality: metering.QualityObserved,
	}}
	if err := accountWindow.Validate(); err != nil {
		t.Fatalf("account-window gauge rejected: %v", err)
	}

	nonGauge := accountWindow
	nonGauge.Semantics = metering.SemanticsDelta
	if err := nonGauge.Validate(); err == nil {
		t.Fatal("account-window utilization must remain a nonadditive gauge")
	}
	directional := accountWindow
	directional.Measures = []metering.Measure{{
		Key:   metering.ComponentKey{Direction: metering.DirectionOutput, Component: "provider:account_utilization", Unit: metering.UnitPercent, SchemaID: "provider:account:v1"},
		Value: decimalPtr("12.5"), Quality: metering.QualityObserved,
	}}
	if err := directional.Validate(); err == nil {
		t.Fatal("account-window utilization must remain nondirectional")
	}
	missingReset := accountWindow
	missingReset.Subject.ResetAt = time.Time{}
	if err := missingReset.Validate(); err == nil {
		t.Fatal("account-window observation must retain reset time")
	}

	resource := validV2Observation(t)
	resource.ID = "resource-interval"
	resource.Subject = metering.SubjectRef{
		Kind: metering.SubjectResource, StoreID: "store-1", ResourceID: "cache-1", PeriodID: "period-1",
		StartAt: now, EndAt: now.Add(time.Hour),
	}
	resource.Correlation = metering.CorrelationV2{StoreID: "store-1", ResourceID: "cache-1", PeriodID: "period-1"}
	resource.Semantics = metering.SemanticsDelta
	resource.Measures = []metering.Measure{{
		Key:   metering.ComponentKey{Direction: metering.DirectionNone, Component: metering.ComponentStorage, Unit: metering.UnitByteSecond},
		Value: decimalPtr("1.5"), Quality: metering.QualityObserved,
	}}
	if err := resource.Validate(); err != nil {
		t.Fatalf("resource cost should remain representable as a non-gauge: %v", err)
	}
}

func TestRepairCompatibilityFailsClosedForNonRepresentableSemantics(t *testing.T) {
	t.Parallel()

	fact := metering.Fact{
		FactID: "fact-reservation", StreamID: "stream-1", Sequence: 1, Kind: metering.FactKindReservationEstimate,
		Perspective: metering.PerspectiveOperator, Boundary: metering.BoundaryBackendIngress,
		Lifecycle:   metering.LifecycleBackendAttempt,
		Correlation: metering.Correlation{RequestID: "request-1", ALegID: "a-1", BLegID: "b-1", AttemptID: "attempt-1"},
		Source:      metering.SourceProviderReported, Authority: metering.AuthorityAuthoritative, Presence: metering.PresenceUnknown,
		Quantities: []metering.Quantity{{Component: metering.ComponentOutputToken, Unit: metering.UnitToken, Value: 1, Present: true}},
	}
	if _, err := metering.ObservationFromFact(fact); !errors.Is(err, metering.ErrUnrepresentableV1) {
		t.Fatalf("V1 reservation estimate must fail closed instead of becoming delta: %v", err)
	}

	unavailable := fact
	unavailable.FactID = "fact-unavailable"
	unavailable.Kind = metering.FactKindUnavailable
	unavailable.Quantities = nil
	if err := unavailable.Validate(); err != nil {
		t.Fatal(err)
	}
	observation, err := metering.ObservationFromFact(unavailable)
	if err != nil {
		t.Fatalf("explicit V1 unavailable semantics must remain representable: %v", err)
	}
	if observation.Semantics != metering.SemanticsDelta || observation.Authority != metering.AuthorityUnavailableClaim {
		t.Fatalf("unavailable semantics were not explicit: %+v", observation)
	}
	if _, err := observation.CanonicalJSON(); err != nil {
		t.Fatalf("legacy unavailable observation must remain canonicalizable: %v", err)
	}
	projectedUnavailable, err := metering.ProjectObservationToFact(observation)
	if err != nil {
		t.Fatalf("unavailable V2 observation must retain its V1 kind: %v", err)
	}
	if projectedUnavailable.Kind != metering.FactKindUnavailable || projectedUnavailable.Authority != metering.AuthorityUnavailable {
		t.Fatalf("unavailable semantics changed during projection: %+v", projectedUnavailable)
	}
	contradictoryUnavailable := observation
	contradictoryUnavailable.Measures = []metering.Measure{{
		Key:   metering.ComponentKey{Direction: metering.DirectionOutput, Component: metering.ComponentOutputToken, Unit: metering.UnitToken},
		Value: decimalPtr("1"), Quality: metering.QualityObserved,
	}}
	if _, err := metering.ProjectObservationToFact(contradictoryUnavailable); !errors.Is(err, metering.ErrUnrepresentableV1) {
		t.Fatalf("unavailable authority with usable evidence must fail closed: %v", err)
	}

	gauge := validV2Observation(t)
	gauge.Semantics = metering.SemanticsGauge
	if _, err := metering.ProjectObservationToFact(gauge); !errors.Is(err, metering.ErrUnrepresentableV1) {
		t.Fatalf("V2 gauge must not project as V1 delta: %v", err)
	}

	statement := validV2Observation(t)
	statement.Origin = metering.OriginStatement
	statement.Acquisition = metering.AcquisitionStatementImporter
	statement.Authority = metering.AuthorityVerifiedStatement
	statement.Subject = metering.SubjectRef{Kind: metering.SubjectStatementLine, StoreID: "store-1", ProviderAccountKey: "provider-account", StatementID: "statement-1", StatementLineID: "line-1"}
	statement.Correlation = metering.CorrelationV2{StoreID: "store-1", ProviderAccountKey: "provider-account"}
	if _, err := metering.ProjectObservationToFact(statement); !errors.Is(err, metering.ErrUnrepresentableV1) {
		t.Fatalf("statement provenance must not project as ordinary observed V1 source: %v", err)
	}
}
