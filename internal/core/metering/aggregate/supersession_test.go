// Supersession lineage normalization, measure taint, and stale coverage removal.

package aggregate_test

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/metering/aggregate"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

func TestBlocker5_AggregateNormalizesSubjectCorrelationPlacement(t *testing.T) {
	t.Parallel()

	for order, observations := range [][]metering.Observation{
		{blocker5AggregateObservation(blocker5AggregateSubjectCarried), blocker5AggregateObservation(blocker5AggregateCorrelationCarried)},
		{blocker5AggregateObservation(blocker5AggregateCorrelationCarried), blocker5AggregateObservation(blocker5AggregateSubjectCarried)},
	} {
		snapshot, err := aggregate.ApplyObservations(observations)
		if err != nil {
			t.Fatalf("order %d equivalent carrier placement rejected: %v", order, err)
		}
		if snapshot.Replayed != 1 || len(snapshot.Observations) != 1 {
			t.Fatalf("order %d snapshot=%+v, want one survivor and one replay", order, snapshot)
		}
		if len(snapshot.Measures) != 1 || snapshot.Measures[0].Value.CanonicalString() != "5/0" {
			t.Fatalf("order %d measures=%+v, want one value 5/0", order, snapshot.Measures)
		}
	}
}

type blocker5AggregateCarrier uint8

const (
	blocker5AggregateSubjectCarried blocker5AggregateCarrier = iota
	blocker5AggregateCorrelationCarried
)

func blocker5AggregateObservation(carrier blocker5AggregateCarrier) metering.Observation {
	value, err := metering.ParseDecimal("5")
	if err != nil {
		panic(err)
	}
	const storeID = "blocker5-aggregate-store"
	subject := metering.SubjectRef{
		Kind: metering.SubjectBLeg, StoreID: storeID, TenantID: "blocker5-aggregate-tenant", ALegID: "blocker5-aggregate-a-leg",
		BillingCallID: "blocker5-aggregate-billing-call", CallID: "blocker5-aggregate-call", BLegID: "blocker5-aggregate-b-leg",
		AttemptID: "blocker5-aggregate-attempt", AttemptSeq: 3, ProviderAccountKey: "blocker5-aggregate-account",
	}
	correlation := metering.CorrelationV2{StoreID: storeID, BLegID: subject.BLegID}
	if carrier == blocker5AggregateSubjectCarried {
		correlation.ParentWorkID = "blocker5-aggregate-parent"
	} else {
		subject.TenantID = ""
		subject.ALegID = ""
		subject.BillingCallID = ""
		subject.CallID = ""
		subject.AttemptID = ""
		subject.AttemptSeq = 0
		subject.ProviderAccountKey = ""
		correlation = metering.CorrelationV2{
			StoreID: storeID, TenantID: "blocker5-aggregate-tenant", ALegID: "blocker5-aggregate-a-leg",
			BillingCallID: "blocker5-aggregate-billing-call", CallID: "blocker5-aggregate-call", BLegID: subject.BLegID,
			AttemptID: "blocker5-aggregate-attempt", AttemptSeq: 3, ProviderAccountKey: "blocker5-aggregate-account",
			ParentWorkID: "blocker5-aggregate-parent",
		}
	}
	now := time.Unix(22_000, 0).UTC()
	return metering.Observation{
		Version: metering.ObservationVersionV2, ID: "blocker5-aggregate-observation", SourceEventKey: "blocker5-aggregate-source", Revision: 1,
		StreamID: "blocker5-aggregate-stream", Sequence: 1, Origin: metering.OriginProvider, Acquisition: metering.AcquisitionProviderResponse,
		Authority: metering.AuthorityObservedClaim, Perspective: metering.PerspectiveOperator, Boundary: metering.BoundaryBackendIngress,
		Lifecycle: metering.LifecycleBackendAttempt, Subject: subject, Correlation: correlation,
		Semantics: metering.SemanticsDelta, ObservedAt: now, ReceivedAt: now, MappingRef: "blocker5.aggregate.v1",
		Measures: []metering.Measure{{Key: metering.ComponentKey{Direction: metering.DirectionInput, Component: metering.ComponentImage, Unit: metering.UnitImage, SchemaID: "blocker5.aggregate.v1"}, Value: &value, Quality: metering.QualityObserved}},
	}
}

func TestRepair7_UnresolvedMeasureTaintPropagatesToDeltaAndIsolatedSibling(t *testing.T) {
	t.Parallel()
	affectedKey := metering.ComponentKey{Direction: metering.DirectionInput, Component: metering.ComponentImage, Unit: metering.UnitImage, SchemaID: "repair7.v1"}
	siblingKey := metering.ComponentKey{Direction: metering.DirectionInput, Component: metering.ComponentAudio, Unit: metering.UnitSecond, SchemaID: "repair7.v1"}
	base := observation("repair7-measure-base", "repair7-measures", 1, metering.SemanticsCumulative, metering.OriginLocal, metering.AcquisitionLocalTokenizer, blegSubject("repair7-main"),
		metering.Measure{Key: affectedKey, Quality: metering.QualityUnavailable}, measure(siblingKey, "4"))
	baseRef, err := base.Ref(base.Subject.StoreID)
	if err != nil {
		t.Fatalf("base ref: %v", err)
	}
	correction := observation("repair7-measure-correction", "repair7-measures", 2, metering.SemanticsCorrection, metering.OriginLocal, metering.AcquisitionLocalTokenizer, blegSubject("repair7-main"), measure(affectedKey, "2"))
	correction.Supersedes = []metering.ObservationRef{baseRef}
	delta := observation("repair7-measure-delta", "repair7-measures", 3, metering.SemanticsDelta, metering.OriginLocal, metering.AcquisitionLocalTokenizer, blegSubject("repair7-main"), measure(affectedKey, "3"))
	isolated := observation("repair7-measure-isolated", "repair7-measures", 1, metering.SemanticsDelta, metering.OriginLocal, metering.AcquisitionLocalTokenizer, blegSubject("repair7-isolated"), measure(affectedKey, "7"))

	orders := [][]metering.Observation{
		{delta, correction, base, isolated},
		{base, isolated, delta, correction},
		{isolated, correction, base, delta},
	}
	var want aggregate.SnapshotV2
	for i, observations := range orders {
		snapshot, applyErr := aggregate.ApplyObservations(observations)
		if applyErr != nil {
			t.Fatalf("order %d apply: %v", i, applyErr)
		}
		if i == 0 {
			want = snapshot
		} else if !reflect.DeepEqual(snapshot, want) {
			t.Fatalf("order %d changed deterministic reduction:\n got=%+v\nwant=%+v", i, snapshot, want)
		}
		mainAffected := repair7Measure(t, snapshot, "repair7-main", affectedKey)
		if mainAffected == nil || mainAffected.Complete || mainAffected.Value.CanonicalString() != "5/0" {
			t.Fatalf("order %d affected measure=%+v, want incomplete value 5/0", i, mainAffected)
		}
		mainSibling := repair7Measure(t, snapshot, "repair7-main", siblingKey)
		if mainSibling == nil || !mainSibling.Complete || mainSibling.Value.CanonicalString() != "4/0" {
			t.Fatalf("order %d healthy sibling=%+v, want complete value 4/0", i, mainSibling)
		}
		isolatedMeasure := repair7Measure(t, snapshot, "repair7-isolated", affectedKey)
		if isolatedMeasure == nil || !isolatedMeasure.Complete || isolatedMeasure.Value.CanonicalString() != "7/0" {
			t.Fatalf("order %d isolated measure=%+v, want independent complete value 7/0", i, isolatedMeasure)
		}
		if snapshot.Complete || snapshot.Payable {
			t.Fatalf("order %d unresolved successor was payable/complete: %+v", i, snapshot)
		}
	}
}

func TestRepair7_UnresolvedMeasureTaintSurvivesPartialReplacement(t *testing.T) {
	t.Parallel()
	affectedKey := metering.ComponentKey{Direction: metering.DirectionInput, Component: metering.ComponentImage, Unit: metering.UnitImage, SchemaID: "repair7.v1"}
	siblingKey := metering.ComponentKey{Direction: metering.DirectionInput, Component: metering.ComponentAudio, Unit: metering.UnitSecond, SchemaID: "repair7.v1"}
	base := observation("repair7-partial-base", "repair7-partial", 1, metering.SemanticsCumulative, metering.OriginLocal, metering.AcquisitionLocalTokenizer, blegSubject("repair7-partial-main"),
		metering.Measure{Key: affectedKey, Quality: metering.QualityUnknown}, measure(siblingKey, "4"))
	baseRef, err := base.Ref(base.Subject.StoreID)
	if err != nil {
		t.Fatalf("base ref: %v", err)
	}
	correction := observation("repair7-partial-correction", "repair7-partial", 2, metering.SemanticsCorrection, metering.OriginLocal, metering.AcquisitionLocalTokenizer, blegSubject("repair7-partial-main"), measure(affectedKey, "2"))
	correction.Supersedes = []metering.ObservationRef{baseRef}
	correctionRef, err := correction.Ref(correction.Subject.StoreID)
	if err != nil {
		t.Fatalf("correction ref: %v", err)
	}
	replacement := observation("repair7-partial-replacement", "repair7-partial", 3, metering.SemanticsReplacement, metering.OriginLocal, metering.AcquisitionLocalTokenizer, blegSubject("repair7-partial-main"), measure(siblingKey, "9"))
	replacement.Supersedes = []metering.ObservationRef{correctionRef}
	isolated := observation("repair7-partial-isolated", "repair7-partial", 1, metering.SemanticsDelta, metering.OriginLocal, metering.AcquisitionLocalTokenizer, blegSubject("repair7-partial-isolated"), measure(affectedKey, "7"))

	orders := [][]metering.Observation{
		{replacement, correction, isolated, base},
		{base, isolated, replacement, correction},
		{correction, replacement, base, isolated},
	}
	var want aggregate.SnapshotV2
	for i, observations := range orders {
		snapshot, applyErr := aggregate.ApplyObservations(observations)
		if applyErr != nil {
			t.Fatalf("order %d apply: %v", i, applyErr)
		}
		if i == 0 {
			want = snapshot
		} else if !reflect.DeepEqual(snapshot, want) {
			t.Fatalf("order %d changed deterministic reduction:\n got=%+v\nwant=%+v", i, snapshot, want)
		}
		mainAffected := repair7Measure(t, snapshot, "repair7-partial-main", affectedKey)
		if mainAffected == nil || mainAffected.Complete || mainAffected.Value.CanonicalString() != "2/0" {
			t.Fatalf("order %d affected partial replacement=%+v, want incomplete retained correction", i, mainAffected)
		}
		mainSibling := repair7Measure(t, snapshot, "repair7-partial-main", siblingKey)
		if mainSibling == nil || !mainSibling.Complete || mainSibling.Value.CanonicalString() != "9/0" {
			t.Fatalf("order %d replacement sibling=%+v, want complete value 9/0", i, mainSibling)
		}
		isolatedMeasure := repair7Measure(t, snapshot, "repair7-partial-isolated", affectedKey)
		if isolatedMeasure == nil || !isolatedMeasure.Complete {
			t.Fatalf("order %d isolated measure=%+v, want complete", i, isolatedMeasure)
		}
		if snapshot.Complete || snapshot.Payable {
			t.Fatalf("order %d unresolved partial replacement was payable/complete: %+v", i, snapshot)
		}
	}
}

func TestRepair7_UnresolvedProviderChargeTaintPropagatesToDeltaAndIsolatedSibling(t *testing.T) {
	t.Parallel()
	component := metering.ComponentKey{Direction: metering.DirectionInput, Component: metering.ComponentImage, Unit: metering.UnitImage, SchemaID: "repair7.v1"}
	base := observation("repair7-charge-base", "repair7-charges", 1, metering.SemanticsCumulative, metering.OriginProvider, metering.AcquisitionProviderResponse, blegSubject("repair7-charge-main"))
	base.Charges = []metering.ReportedCharge{
		repair7Charge("repair7-affected-charge", &component, ""),
		repair7Charge("repair7-sibling-charge", &component, "4"),
	}
	baseRef, err := base.Ref(base.Subject.StoreID)
	if err != nil {
		t.Fatalf("base ref: %v", err)
	}
	correction := observation("repair7-charge-correction", "repair7-charges", 2, metering.SemanticsCorrection, metering.OriginProvider, metering.AcquisitionProviderResponse, blegSubject("repair7-charge-main"))
	correction.Supersedes = []metering.ObservationRef{baseRef}
	correction.Charges = []metering.ReportedCharge{repair7Charge("repair7-affected-charge", &component, "2")}
	delta := observation("repair7-charge-delta", "repair7-charges", 3, metering.SemanticsDelta, metering.OriginProvider, metering.AcquisitionProviderResponse, blegSubject("repair7-charge-main"))
	delta.Charges = []metering.ReportedCharge{repair7Charge("repair7-affected-charge", &component, "3")}
	isolated := observation("repair7-charge-isolated", "repair7-charges", 1, metering.SemanticsDelta, metering.OriginProvider, metering.AcquisitionProviderResponse, blegSubject("repair7-charge-isolated"))
	isolated.Charges = []metering.ReportedCharge{repair7Charge("repair7-affected-charge", &component, "7")}

	orders := [][]metering.Observation{
		{delta, correction, base, isolated},
		{base, isolated, delta, correction},
		{isolated, correction, base, delta},
	}
	var want aggregate.SnapshotV2
	for i, observations := range orders {
		snapshot, applyErr := aggregate.ApplyObservations(observations)
		if applyErr != nil {
			t.Fatalf("order %d apply: %v", i, applyErr)
		}
		if i == 0 {
			want = snapshot
		} else if !reflect.DeepEqual(snapshot, want) {
			t.Fatalf("order %d changed deterministic reduction:\n got=%+v\nwant=%+v", i, snapshot, want)
		}
		mainAffected := repair7Charges(t, snapshot, "repair7-charge-main", "repair7-affected-charge")
		if len(mainAffected) != 2 {
			t.Fatalf("order %d affected charge lines=%+v, want correction and delta", i, mainAffected)
		}
		for _, charge := range mainAffected {
			if charge.Complete {
				t.Fatalf("order %d affected provider charge became payable: %+v", i, charge)
			}
		}
		mainSibling := repair7Charges(t, snapshot, "repair7-charge-main", "repair7-sibling-charge")
		if len(mainSibling) != 1 || !mainSibling[0].Complete || mainSibling[0].Charge.Amount == nil || mainSibling[0].Charge.Amount.CanonicalString() != "4/0" {
			t.Fatalf("order %d provider sibling=%+v, want complete amount 4/0", i, mainSibling)
		}
		isolatedCharge := repair7Charges(t, snapshot, "repair7-charge-isolated", "repair7-affected-charge")
		if len(isolatedCharge) != 1 || !isolatedCharge[0].Complete {
			t.Fatalf("order %d isolated provider charge=%+v, want complete", i, isolatedCharge)
		}
		if snapshot.Complete || snapshot.Payable {
			t.Fatalf("order %d unresolved provider successor was payable/complete: %+v", i, snapshot)
		}
	}
}

func TestRepair7_UnresolvedProviderChargeTaintSurvivesPartialReplacement(t *testing.T) {
	t.Parallel()
	component := metering.ComponentKey{Direction: metering.DirectionInput, Component: metering.ComponentImage, Unit: metering.UnitImage, SchemaID: "repair7.v1"}
	base := observation("repair7-charge-partial-base", "repair7-charge-partial", 1, metering.SemanticsCumulative, metering.OriginProvider, metering.AcquisitionProviderResponse, blegSubject("repair7-charge-partial-main"))
	base.Charges = []metering.ReportedCharge{
		repair7Charge("repair7-affected-charge", &component, ""),
		repair7Charge("repair7-sibling-charge", &component, "4"),
	}
	baseRef, err := base.Ref(base.Subject.StoreID)
	if err != nil {
		t.Fatalf("base ref: %v", err)
	}
	correction := observation("repair7-charge-partial-correction", "repair7-charge-partial", 2, metering.SemanticsCorrection, metering.OriginProvider, metering.AcquisitionProviderResponse, blegSubject("repair7-charge-partial-main"))
	correction.Supersedes = []metering.ObservationRef{baseRef}
	correction.Charges = []metering.ReportedCharge{repair7Charge("repair7-affected-charge", &component, "2")}
	correctionRef, err := correction.Ref(correction.Subject.StoreID)
	if err != nil {
		t.Fatalf("correction ref: %v", err)
	}
	replacement := observation("repair7-charge-partial-replacement", "repair7-charge-partial", 3, metering.SemanticsReplacement, metering.OriginProvider, metering.AcquisitionProviderResponse, blegSubject("repair7-charge-partial-main"))
	replacement.Supersedes = []metering.ObservationRef{correctionRef}
	replacement.Charges = []metering.ReportedCharge{repair7Charge("repair7-sibling-charge", &component, "9")}
	isolated := observation("repair7-charge-partial-isolated", "repair7-charge-partial", 1, metering.SemanticsDelta, metering.OriginProvider, metering.AcquisitionProviderResponse, blegSubject("repair7-charge-partial-isolated"))
	isolated.Charges = []metering.ReportedCharge{repair7Charge("repair7-affected-charge", &component, "7")}

	orders := [][]metering.Observation{
		{replacement, correction, isolated, base},
		{base, isolated, replacement, correction},
		{correction, replacement, base, isolated},
	}
	var want aggregate.SnapshotV2
	for i, observations := range orders {
		snapshot, applyErr := aggregate.ApplyObservations(observations)
		if applyErr != nil {
			t.Fatalf("order %d apply: %v", i, applyErr)
		}
		if i == 0 {
			want = snapshot
		} else if !reflect.DeepEqual(snapshot, want) {
			t.Fatalf("order %d changed deterministic reduction:\n got=%+v\nwant=%+v", i, snapshot, want)
		}
		mainAffected := repair7Charges(t, snapshot, "repair7-charge-partial-main", "repair7-affected-charge")
		if len(mainAffected) != 1 || mainAffected[0].Complete || mainAffected[0].Charge.Amount == nil || mainAffected[0].Charge.Amount.CanonicalString() != "2/0" {
			t.Fatalf("order %d affected partial replacement=%+v, want incomplete retained correction", i, mainAffected)
		}
		mainSibling := repair7Charges(t, snapshot, "repair7-charge-partial-main", "repair7-sibling-charge")
		if len(mainSibling) != 2 {
			t.Fatalf("order %d sibling charge lines=%+v, want retained base and replacement", i, mainSibling)
		}
		for _, charge := range mainSibling {
			if !charge.Complete || charge.Charge.Amount == nil {
				t.Fatalf("order %d sibling charge=%+v, want complete", i, charge)
			}
		}
		isolatedCharge := repair7Charges(t, snapshot, "repair7-charge-partial-isolated", "repair7-affected-charge")
		if len(isolatedCharge) != 1 || !isolatedCharge[0].Complete {
			t.Fatalf("order %d isolated provider charge=%+v, want complete", i, isolatedCharge)
		}
		if snapshot.Complete || snapshot.Payable {
			t.Fatalf("order %d unresolved partial provider replacement was payable/complete: %+v", i, snapshot)
		}
	}
}

func repair7Measure(t *testing.T, snapshot aggregate.SnapshotV2, blegID string, key metering.ComponentKey) *aggregate.ReducedMeasure {
	t.Helper()
	for i := range snapshot.Measures {
		measure := &snapshot.Measures[i]
		if measure.Scope.Subject.BLegID == blegID && measure.Key.Equal(key) {
			return measure
		}
	}
	return nil
}

func repair7Charges(t *testing.T, snapshot aggregate.SnapshotV2, blegID, itemID string) []aggregate.ReducedCharge {
	t.Helper()
	charges := make([]aggregate.ReducedCharge, 0)
	for _, charge := range snapshot.Charges {
		if charge.Scope.Subject.BLegID == blegID && charge.Charge.ChargeItemID == itemID {
			charges = append(charges, charge)
		}
	}
	return charges
}

func repair7Charge(itemID string, component *metering.ComponentKey, amount string) metering.ReportedCharge {
	charge := metering.ReportedCharge{ChargeItemID: itemID, Component: component, Kind: metering.ChargeKindComponent}
	if amount != "" {
		charge.Currency = "USD"
		charge.Amount = decimal(amount)
	}
	return charge
}

func TestRepair8_MeasureSupersessionRejectsForeignSourceScopeInAnyOrder(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		mutate func(*metering.Observation)
	}{
		{
			name: "stream id",
			mutate: func(observation *metering.Observation) {
				observation.StreamID = "repair8-measure-stream-other"
			},
		},
		{
			name: "acquisition",
			mutate: func(observation *metering.Observation) {
				observation.Acquisition = metering.AcquisitionLocalTransport
			},
		},
		{
			name: "provider account",
			mutate: func(observation *metering.Observation) {
				observation.Correlation.ProviderAccountKey = "repair8-measure-account-other"
			},
		},
		{
			name: "provider charge context",
			mutate: func(observation *metering.Observation) {
				observation.Correlation.ProviderChargeID = "repair8-measure-charge-other"
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			parent := repair8AggregateObservation("repair8-measure-parent-"+test.name, "repair8-measure-stream", 1, metering.SemanticsCumulative, "5")
			parentRef, err := parent.Ref(parent.Subject.StoreID)
			if err != nil {
				t.Fatalf("parent ref: %v", err)
			}
			correction := repair8AggregateObservation("repair8-measure-correction-"+test.name, "repair8-measure-stream", 2, metering.SemanticsCorrection, "2")
			correction.Supersedes = []metering.ObservationRef{parentRef}
			test.mutate(&correction)

			for order, observations := range [][]metering.Observation{
				{parent, correction},
				{correction, parent},
			} {
				_, err := aggregate.ApplyObservations(observations)
				if !errors.Is(err, metering.ErrInvalidRevision) {
					t.Fatalf("order %d error=%v, want ErrInvalidRevision for foreign measure scope", order, err)
				}
			}
		})
	}
}

func TestRepair8_MeasureSameScopeCorrectionLeavesForeignSibling(t *testing.T) {
	t.Parallel()

	parent := repair8AggregateObservation("repair8-measure-valid-parent", "repair8-measure-stream", 1, metering.SemanticsCumulative, "5")
	parentRef, err := parent.Ref(parent.Subject.StoreID)
	if err != nil {
		t.Fatalf("parent ref: %v", err)
	}
	correction := repair8AggregateObservation("repair8-measure-valid-correction", "repair8-measure-stream", 2, metering.SemanticsCorrection, "2")
	correction.Supersedes = []metering.ObservationRef{parentRef}
	sibling := repair8AggregateObservation("repair8-measure-sibling", "repair8-measure-stream-other", 1, metering.SemanticsDelta, "9")

	key := parent.Measures[0].Key
	var want aggregate.SnapshotV2
	for order, observations := range [][]metering.Observation{
		{parent, sibling, correction},
		{correction, sibling, parent},
		{sibling, correction, parent},
	} {
		snapshot, err := aggregate.ApplyObservations(observations)
		if err != nil {
			t.Fatalf("order %d apply: %v", order, err)
		}
		if order == 0 {
			want = snapshot
		} else if !reflect.DeepEqual(snapshot, want) {
			t.Fatalf("order %d changed same-scope reduction:\n got=%+v\nwant=%+v", order, snapshot, want)
		}
		if got := snapshot.ValueFor(correction, key); got != "7/0" {
			t.Fatalf("order %d corrected value=%q, want 7/0", order, got)
		}
		if got := snapshot.ValueFor(sibling, key); got != "9/0" {
			t.Fatalf("order %d foreign sibling value=%q, want 9/0", order, got)
		}
	}
}

func TestRepair8_ProviderChargeSupersessionRejectsForeignChargeScopeInAnyOrder(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		mutate func(*metering.Observation)
	}{
		{
			name: "stream id",
			mutate: func(observation *metering.Observation) {
				observation.StreamID = "repair8-charge-stream-other"
			},
		},
		{
			name: "acquisition",
			mutate: func(observation *metering.Observation) {
				observation.Acquisition = metering.AcquisitionProviderHeader
				observation.Origin = metering.OriginProvider
			},
		},
		{
			name: "provider account",
			mutate: func(observation *metering.Observation) {
				observation.Correlation.ProviderAccountKey = "repair8-charge-account-other"
			},
		},
		{
			name: "provider charge context",
			mutate: func(observation *metering.Observation) {
				observation.Correlation.ProviderChargeID = "repair8-charge-context-other"
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			parent := repair8ProviderChargeObservation("repair8-charge-parent-"+test.name, "repair8-charge-stream", 1, metering.SemanticsCumulative, "5")
			parentRef, err := parent.Ref(parent.Subject.StoreID)
			if err != nil {
				t.Fatalf("parent ref: %v", err)
			}
			correction := repair8ProviderChargeObservation("repair8-charge-correction-"+test.name, "repair8-charge-stream", 2, metering.SemanticsCorrection, "2")
			correction.Supersedes = []metering.ObservationRef{parentRef}
			test.mutate(&correction)

			for order, observations := range [][]metering.Observation{
				{parent, correction},
				{correction, parent},
			} {
				_, err := aggregate.ApplyObservations(observations)
				if !errors.Is(err, metering.ErrInvalidRevision) {
					t.Fatalf("order %d error=%v, want ErrInvalidRevision for foreign provider charge scope", order, err)
				}
			}
		})
	}
}

func TestRepair8_ProviderChargeSameScopeCorrectionLeavesForeignSibling(t *testing.T) {
	t.Parallel()

	parent := repair8ProviderChargeObservation("repair8-charge-valid-parent", "repair8-charge-stream", 1, metering.SemanticsCumulative, "5")
	parentRef, err := parent.Ref(parent.Subject.StoreID)
	if err != nil {
		t.Fatalf("parent ref: %v", err)
	}
	correction := repair8ProviderChargeObservation("repair8-charge-valid-correction", "repair8-charge-stream", 2, metering.SemanticsCorrection, "2")
	correction.Supersedes = []metering.ObservationRef{parentRef}
	sibling := repair8ProviderChargeObservation("repair8-charge-sibling", "repair8-charge-stream-other", 1, metering.SemanticsDelta, "9")

	var want aggregate.SnapshotV2
	for order, observations := range [][]metering.Observation{
		{parent, sibling, correction},
		{correction, sibling, parent},
		{sibling, correction, parent},
	} {
		snapshot, err := aggregate.ApplyObservations(observations)
		if err != nil {
			t.Fatalf("order %d apply: %v", order, err)
		}
		if order == 0 {
			want = snapshot
		} else if !reflect.DeepEqual(snapshot, want) {
			t.Fatalf("order %d changed same-scope charge reduction:\n got=%+v\nwant=%+v", order, snapshot, want)
		}
		if got := repair8ChargeValue(snapshot, "repair8-charge-stream", "usage"); got != "2/0" {
			t.Fatalf("order %d corrected charge=%q, want 2/0", order, got)
		}
		if got := repair8ChargeValue(snapshot, "repair8-charge-stream-other", "usage"); got != "9/0" {
			t.Fatalf("order %d foreign sibling charge=%q, want 9/0", order, got)
		}
	}
}

func repair8AggregateObservation(id, stream string, sequence uint64, semantics, value string) metering.Observation {
	decimal, err := metering.ParseDecimal(value)
	if err != nil {
		panic(err)
	}
	subject := metering.SubjectRef{Kind: metering.SubjectBLeg, StoreID: "repair8-aggregate-store", BLegID: "repair8-aggregate-b-leg", AttemptID: "repair8-aggregate-attempt"}
	return metering.Observation{
		Version: metering.ObservationVersionV2, ID: id, SourceEventKey: id + "-event", Revision: 1,
		StreamID: stream, Sequence: sequence, Origin: metering.OriginLocal, Acquisition: metering.AcquisitionLocalTokenizer,
		Authority: metering.AuthorityObservedClaim, Perspective: metering.PerspectiveOperator, Boundary: metering.BoundaryBackendEgress,
		Lifecycle: metering.LifecycleBackendAttempt, Subject: subject,
		Correlation: metering.CorrelationV2{StoreID: subject.StoreID, BLegID: subject.BLegID, AttemptID: subject.AttemptID, ProviderAccountKey: "repair8-aggregate-account", ProviderChargeID: "repair8-aggregate-charge"},
		Semantics:   semantics, ObservedAt: time.Unix(8_100, 0).UTC(), ReceivedAt: time.Unix(8_100, 0).UTC(), MappingRef: "repair8.aggregate.v1",
		Measures: []metering.Measure{{Key: metering.ComponentKey{Direction: metering.DirectionInput, Component: metering.ComponentImage, Unit: metering.UnitImage, SchemaID: "repair8.aggregate.v1"}, Value: &decimal, Quality: metering.QualityObserved, MethodRef: "repair8.aggregate.v1"}},
	}
}

func repair8ProviderChargeObservation(id, stream string, sequence uint64, semantics, value string) metering.Observation {
	decimal, err := metering.ParseDecimal(value)
	if err != nil {
		panic(err)
	}
	subject := metering.SubjectRef{Kind: metering.SubjectBLeg, StoreID: "repair8-charge-store", BLegID: "repair8-charge-b-leg", AttemptID: "repair8-charge-attempt"}
	component := metering.ComponentKey{Direction: metering.DirectionInput, Component: metering.ComponentImage, Unit: metering.UnitImage, SchemaID: "repair8.charge.v1"}
	return metering.Observation{
		Version: metering.ObservationVersionV2, ID: id, SourceEventKey: id + "-event", Revision: 1,
		StreamID: stream, Sequence: sequence, Origin: metering.OriginProvider, Acquisition: metering.AcquisitionProviderResponse,
		Authority: metering.AuthorityObservedClaim, Perspective: metering.PerspectiveOperator, Boundary: metering.BoundaryBackendIngress,
		Lifecycle: metering.LifecycleBackendAttempt, Subject: subject,
		Correlation: metering.CorrelationV2{StoreID: subject.StoreID, BLegID: subject.BLegID, AttemptID: subject.AttemptID, ProviderAccountKey: "repair8-charge-account", ProviderChargeID: "repair8-charge-context"},
		Semantics:   semantics, ObservedAt: time.Unix(8_200, 0).UTC(), ReceivedAt: time.Unix(8_200, 0).UTC(), MappingRef: "repair8.charge.v1",
		Charges: []metering.ReportedCharge{{ChargeItemID: "usage", Component: &component, Amount: &decimal, Currency: "USD", Kind: metering.ChargeKindComponent}},
	}
}

func repair8ChargeValue(snapshot aggregate.SnapshotV2, stream, item string) string {
	for _, charge := range snapshot.Charges {
		if charge.Scope.StreamID == stream && charge.Charge.ChargeItemID == item && charge.Charge.Amount != nil {
			return charge.Charge.Amount.CanonicalString()
		}
	}
	return ""
}

func TestRepair9_ReplacementRemovesStaleInclusiveCoverage(t *testing.T) {
	t.Parallel()

	component := repair9ComponentKey()
	child := repair9ChargeObservation("repair9-stale-child", 2, metering.SemanticsDelta, "repair9-stale-stream",
		repair9Charge("child", &component, "4", metering.ChargeKindComponent, metering.PaymentPartyOperator))
	parent := repair9ChargeObservation("repair9-stale-parent", 1, metering.SemanticsCumulative, "repair9-stale-stream",
		repair9Charge("total", nil, "10", metering.ChargeKindAggregate, metering.PaymentPartyOperator))
	childRef, err := child.Ref(child.Subject.StoreID)
	if err != nil {
		t.Fatalf("child ref: %v", err)
	}
	parent.Charges[0].Covers = []metering.ChargeCoverageRef{{
		Ref:      metering.ChargeRef{StoreID: childRef.StoreID, ObservationID: childRef.ObservationID, Revision: childRef.Revision, ChargeItemID: "child"},
		Relation: metering.CoverageInclusive,
	}}
	parentRef, err := parent.Ref(parent.Subject.StoreID)
	if err != nil {
		t.Fatalf("parent ref: %v", err)
	}
	replacement := repair9ChargeObservation("repair9-stale-replacement", 3, metering.SemanticsReplacement, "repair9-stale-stream",
		repair9Charge("total", nil, "8", metering.ChargeKindAggregate, metering.PaymentPartyOperator))
	replacement.Supersedes = []metering.ObservationRef{parentRef}

	orders := [][]metering.Observation{
		{parent, child, replacement},
		{replacement, child, parent},
		{child, replacement, parent},
	}
	for order, observations := range orders {
		snapshot, applyErr := aggregate.ApplyObservations(observations)
		if applyErr != nil {
			t.Fatalf("order %d apply: %v", order, applyErr)
		}
		if len(snapshot.PendingCoverage) != 0 {
			t.Fatalf("order %d pending coverage=%+v, want stale edge audit-only", order, snapshot.PendingCoverage)
		}
		if got := repair9ChargeAmount(snapshot, "total"); got != "8/0" {
			t.Fatalf("order %d effective aggregate=%q, want 8/0", order, got)
		}
		if got := repair9ChargeAmount(snapshot, "child"); got != "4/0" {
			t.Fatalf("order %d effective child=%q, want 4/0 after replacement removed coverage", order, got)
		}
		if len(snapshot.Charges) != 2 {
			t.Fatalf("order %d effective charges=%+v, want aggregate and child", order, snapshot.Charges)
		}
	}
}

func TestRepair9_OneChargeToManyReplacementUsesChargeIndependentStream(t *testing.T) {
	t.Parallel()

	component := repair9ComponentKey()
	base := repair9ChargeObservation("repair9-one-base", 1, metering.SemanticsCumulative, "repair9-one-stream",
		repair9Charge("usage", &component, "10", metering.ChargeKindComponent, metering.PaymentPartyOperator))
	baseRef, err := base.Ref(base.Subject.StoreID)
	if err != nil {
		t.Fatalf("base ref: %v", err)
	}
	replacement := repair9ChargeObservation("repair9-one-replacement", 2, metering.SemanticsReplacement, "repair9-one-stream",
		repair9Charge("usage", &component, "8", metering.ChargeKindComponent, metering.PaymentPartyOperator),
		repair9Charge("surcharge", &component, "2", metering.ChargeKindSurcharge, metering.PaymentPartyOperator))
	replacement.Supersedes = []metering.ObservationRef{baseRef}

	for order, observations := range [][]metering.Observation{
		{base, replacement},
		{replacement, base},
	} {
		snapshot, applyErr := aggregate.ApplyObservations(observations)
		if applyErr != nil {
			t.Fatalf("order %d apply: %v", order, applyErr)
		}
		if got := repair9ChargeAmount(snapshot, "usage"); got != "8/0" {
			t.Fatalf("order %d replacement usage=%q, want 8/0", order, got)
		}
		if got := repair9ChargeAmount(snapshot, "surcharge"); got != "2/0" {
			t.Fatalf("order %d successor surcharge=%q, want 2/0", order, got)
		}
		if len(snapshot.Charges) != 2 {
			t.Fatalf("order %d effective charges=%+v, want two successor items", order, snapshot.Charges)
		}
	}
}

func TestRepair9_NilBaseCorrectionRemainsIncomplete(t *testing.T) {
	t.Parallel()

	component := repair9ComponentKey()
	base := repair9ChargeObservation("repair9-nil-base", 1, metering.SemanticsCumulative, "repair9-nil-stream",
		repair9Charge("usage", &component, "", metering.ChargeKindComponent, metering.PaymentPartyOperator))
	base.Authority = metering.AuthorityUnavailableClaim
	baseRef, err := base.Ref(base.Subject.StoreID)
	if err != nil {
		t.Fatalf("base ref: %v", err)
	}
	correction := repair9ChargeObservation("repair9-nil-correction", 2, metering.SemanticsCorrection, "repair9-nil-stream",
		repair9Charge("usage", &component, "6", metering.ChargeKindComponent, metering.PaymentPartyOperator))
	correction.Supersedes = []metering.ObservationRef{baseRef}

	for order, observations := range [][]metering.Observation{
		{base, correction},
		{correction, base},
	} {
		snapshot, applyErr := aggregate.ApplyObservations(observations)
		if applyErr != nil {
			t.Fatalf("order %d apply: %v", order, applyErr)
		}
		charge := repair9ReducedCharge(t, snapshot, "usage")
		if charge == nil || charge.Complete || charge.Charge.Amount == nil || charge.Charge.Amount.CanonicalString() != "6/0" {
			t.Fatalf("order %d corrected charge=%+v, want incomplete amount 6/0", order, charge)
		}
		if snapshot.Complete || snapshot.Payable {
			t.Fatalf("order %d snapshot=%+v, want incomplete/non-payable", order, snapshot)
		}
	}
}

func TestRepair9_PartialReplacementRetainsCoverageDiagnostic(t *testing.T) {
	t.Parallel()

	parent := repair9ChargeObservation("repair9-partial-parent", 1, metering.SemanticsCumulative, "repair9-partial-stream",
		repair9Charge("total", nil, "10", metering.ChargeKindAggregate, metering.PaymentPartyOperator))
	parent.Charges[0].Covers = []metering.ChargeCoverageRef{{
		Ref:      metering.ChargeRef{StoreID: parent.Subject.StoreID, ObservationID: "repair9-partial-child", Revision: 1, ChargeItemID: "child"},
		Relation: metering.CoverageInclusive,
	}}
	parentRef, err := parent.Ref(parent.Subject.StoreID)
	if err != nil {
		t.Fatalf("parent ref: %v", err)
	}
	replacement := repair9ChargeObservation("repair9-partial-replacement", 2, metering.SemanticsReplacement, "repair9-partial-stream",
		repair9Charge("surcharge", nil, "3", metering.ChargeKindSurcharge, metering.PaymentPartyOperator))
	replacement.Supersedes = []metering.ObservationRef{parentRef}

	for order, observations := range [][]metering.Observation{
		{parent, replacement},
		{replacement, parent},
	} {
		snapshot, applyErr := aggregate.ApplyObservations(observations)
		if applyErr != nil {
			t.Fatalf("order %d apply: %v", order, applyErr)
		}
		if got := repair9ChargeAmount(snapshot, "total"); got != "10/0" {
			t.Fatalf("order %d retained aggregate=%q, want 10/0", order, got)
		}
		if got := repair9ChargeAmount(snapshot, "surcharge"); got != "3/0" {
			t.Fatalf("order %d replacement surcharge=%q, want 3/0", order, got)
		}
		if charge := repair9ReducedCharge(t, snapshot, "total"); charge == nil || charge.Complete {
			t.Fatalf("order %d aggregate=%+v, want incomplete retained charge", order, charge)
		}
		if len(snapshot.PendingCoverage) != 1 || snapshot.PendingCoverage[0].Ref.ObservationID != "repair9-partial-child" {
			t.Fatalf("order %d pending coverage=%+v, want unresolved child diagnostic", order, snapshot.PendingCoverage)
		}
		if snapshot.Complete || snapshot.Payable {
			t.Fatalf("order %d snapshot=%+v, want incomplete/non-payable", order, snapshot)
		}
	}
}

func repair9ComponentKey() metering.ComponentKey {
	return metering.ComponentKey{Direction: metering.DirectionInput, Component: metering.ComponentImage, Unit: metering.UnitImage, SchemaID: "repair9.v1"}
}

func repair9Decimal(value string) *metering.Decimal {
	if value == "" {
		return nil
	}
	decimal, err := metering.ParseDecimal(value)
	if err != nil {
		panic(err)
	}
	return &decimal
}

func repair9Charge(item string, component *metering.ComponentKey, amount string, kind metering.ChargeKind, payer metering.PaymentPartyKind) metering.ReportedCharge {
	return metering.ReportedCharge{ChargeItemID: item, Component: component, Amount: repair9Decimal(amount), Currency: repair9Currency(amount), Kind: kind, Payer: metering.PaymentParty{Kind: payer}}
}

func repair9Currency(amount string) string {
	if amount == "" {
		return ""
	}
	return "USD"
}

func repair9ChargeObservation(id string, sequence uint64, semantics, stream string, charges ...metering.ReportedCharge) metering.Observation {
	subject := metering.SubjectRef{Kind: metering.SubjectBLeg, StoreID: "repair9-store", ALegID: "repair9-a", BillingCallID: "repair9-call", BLegID: "repair9-b", AttemptID: "repair9-attempt"}
	now := time.Unix(9_000+int64(sequence), 0).UTC()
	return metering.Observation{
		Version: metering.ObservationVersionV2, ID: id, SourceEventKey: id + "-event", Revision: 1,
		StreamID: stream, Sequence: sequence, Origin: metering.OriginProvider, Acquisition: metering.AcquisitionProviderResponse,
		Authority: metering.AuthorityObservedClaim, Perspective: metering.PerspectiveOperator, Boundary: metering.BoundaryBackendIngress,
		Lifecycle: metering.LifecycleBackendAttempt, Subject: subject,
		Correlation: metering.CorrelationV2{StoreID: subject.StoreID, ALegID: subject.ALegID, BillingCallID: subject.BillingCallID, BLegID: subject.BLegID, AttemptID: subject.AttemptID},
		Semantics:   semantics, ObservedAt: now, ReceivedAt: now, MappingRef: "repair9.v1", Charges: charges,
	}
}

func repair9ChargeAmount(snapshot aggregate.SnapshotV2, item string) string {
	for _, charge := range snapshot.Charges {
		if charge.Charge.ChargeItemID == item && charge.Charge.Amount != nil {
			return charge.Charge.Amount.CanonicalString()
		}
	}
	return ""
}

func repair9ReducedCharge(t *testing.T, snapshot aggregate.SnapshotV2, item string) *aggregate.ReducedCharge {
	t.Helper()
	for i := range snapshot.Charges {
		if snapshot.Charges[i].Charge.ChargeItemID == item {
			return &snapshot.Charges[i]
		}
	}
	return nil
}
