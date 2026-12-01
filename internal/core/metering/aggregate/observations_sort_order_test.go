package aggregate_test

import (
	"strconv"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/metering/aggregate"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

// TestApplyObservations_OrdersChargesByNumericRevision pins the effective-charge
// ordering against a revision pair whose decimal text is reversed: revisions 9
// and 10 share one scope and observation ID, and the deterministic order must
// place revision 9 first. String-ordering revisions instead of numbers passes
// every small-revision fixture and silently reorders these two charges.
func TestApplyObservations_OrdersChargesByNumericRevision(t *testing.T) {
	t.Parallel()

	subject := blegSubject("b-charge-revision")
	key := metering.ComponentKey{Direction: metering.DirectionOutput, Component: metering.ComponentOutputToken, Unit: metering.UnitToken, SchemaID: metering.DefaultInclusionSchemaID}
	charge := func(revision uint64, amount string) metering.Observation {
		obs := observation("charge-revision", "charge-revision-stream", revision, metering.SemanticsDelta,
			metering.OriginProvider, metering.AcquisitionProviderResponse, subject, measure(key, "1"))
		obs.Revision = revision
		componentKey := key
		obs.Charges = []metering.ReportedCharge{{
			ChargeItemID: "component",
			Kind:         metering.ChargeKindComponent,
			Component:    &componentKey,
			Amount:       decimal(amount),
			Currency:     "USD",
		}}
		return obs
	}

	snapshot, err := aggregate.ApplyObservations([]metering.Observation{charge(10, "2"), charge(9, "1")})
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Charges) != 2 {
		t.Fatalf("reduced charges=%d want 2: %+v", len(snapshot.Charges), snapshot.Charges)
	}
	if snapshot.Charges[0].Revision != 9 || snapshot.Charges[1].Revision != 10 {
		t.Fatalf("charge revisions=%d,%d want 9,10", snapshot.Charges[0].Revision, snapshot.Charges[1].Revision)
	}
}

// TestApplyObservations_PendingDiagnosticsKeepRenderedKeyOrder pins the two
// pending-reference orderings on revisions 9 and 10. Each revision is on a
// separate observation so the reducer encounters 9 first and must sort the
// rendered revision text to put 10 first.
func TestApplyObservations_PendingDiagnosticsKeepRenderedKeyOrder(t *testing.T) {
	t.Parallel()

	subject := blegSubject("b-reference-revision")
	key := metering.ComponentKey{Direction: metering.DirectionOutput, Component: metering.ComponentOutputToken, Unit: metering.UnitToken, SchemaID: metering.DefaultInclusionSchemaID}

	var observations []metering.Observation
	for _, revision := range []uint64{9, 10} {
		suffix := strconv.FormatUint(revision, 10)
		parent := observation("reference-parent-"+suffix, "reference-coverage-stream", revision, metering.SemanticsDelta,
			metering.OriginProvider, metering.AcquisitionProviderResponse, subject, measure(key, "1"))
		parent.Charges = []metering.ReportedCharge{{
			ChargeItemID: "aggregate", Kind: metering.ChargeKindAggregate,
			Amount: decimal("3"), Currency: "USD",
			Covers: []metering.ChargeCoverageRef{{
				Ref:      metering.ChargeRef{StoreID: "store-1", ObservationID: "future", Revision: revision, ChargeItemID: "component"},
				Relation: metering.CoverageInclusive,
			}},
		}}

		correction := observation("reference-correction-"+suffix, "reference-correction-stream", revision, metering.SemanticsCorrection,
			metering.OriginProvider, metering.AcquisitionProviderResponse, subject, measure(key, "-1"))
		correction.Supersedes = []metering.ObservationRef{{
			StoreID: "store-1", ObservationID: "future-observation", Revision: revision, PayloadHash: "future-payload-hash",
		}}
		observations = append(observations, parent, correction)
	}

	snapshot, err := aggregate.ApplyObservations(observations)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.PendingCoverage) != 2 {
		t.Fatalf("pending coverage=%d want 2: %+v", len(snapshot.PendingCoverage), snapshot.PendingCoverage)
	}
	if got := []uint64{snapshot.PendingCoverage[0].Ref.Revision, snapshot.PendingCoverage[1].Ref.Revision}; got[0] != 10 || got[1] != 9 {
		t.Fatalf("pending coverage revisions=%v want [10 9]", got)
	}
	if len(snapshot.PendingSupersedes) != 2 {
		t.Fatalf("pending supersedes=%d want 2: %+v", len(snapshot.PendingSupersedes), snapshot.PendingSupersedes)
	}
	if got := []uint64{snapshot.PendingSupersedes[0].Revision, snapshot.PendingSupersedes[1].Revision}; got[0] != 10 || got[1] != 9 {
		t.Fatalf("pending supersedes revisions=%v want [10 9]", got)
	}
	if snapshot.Complete || snapshot.Payable {
		t.Fatalf("unresolved references were treated as payable/complete: %+v", snapshot)
	}
}
