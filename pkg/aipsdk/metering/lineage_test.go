// Supersession lineage: subject/correlation placement and scope matching.

package metering_test

import (
	"errors"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

func TestBlocker5_EquivalentSubjectCorrelationPlacementSharesIdentity(t *testing.T) {
	t.Parallel()

	subjectCarried := blocker5LineageObservation("blocker5-identity", 1, metering.SemanticsDelta, blocker5SubjectCarried)
	correlationCarried := blocker5LineageObservation("blocker5-identity", 1, metering.SemanticsDelta, blocker5CorrelationCarried)
	if err := subjectCarried.Validate(); err != nil {
		t.Fatalf("subject-carried observation: %v", err)
	}
	if err := correlationCarried.Validate(); err != nil {
		t.Fatalf("correlation-carried observation: %v", err)
	}

	if got, want := correlationCarried.SubjectIdentity(), subjectCarried.SubjectIdentity(); got != want {
		t.Fatalf("subject identity differs by carrier placement: got %q want %q", got, want)
	}
	if got, want := correlationCarried.NormalizedLineageIdentity(), subjectCarried.NormalizedLineageIdentity(); got != want {
		t.Fatalf("normalized lineage differs by carrier placement: got %q want %q", got, want)
	}
	if got, want := correlationCarried.IdentityKey(), subjectCarried.IdentityKey(); got != want {
		t.Fatalf("source identity differs by carrier placement: got %q want %q", got, want)
	}
	subjectHash, err := subjectCarried.ReplayFingerprint()
	if err != nil {
		t.Fatalf("subject-carried replay fingerprint: %v", err)
	}
	correlationHash, err := correlationCarried.ReplayFingerprint()
	if err != nil {
		t.Fatalf("correlation-carried replay fingerprint: %v", err)
	}
	if correlationHash != subjectHash {
		t.Fatalf("replay fingerprint differs by carrier placement: got %q want %q", correlationHash, subjectHash)
	}
}

func TestBlocker5_SupersessionAcceptsEitherLineageCarrier(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name          string
		parentCarrier blocker5LineageCarrier
		childCarrier  blocker5LineageCarrier
	}{
		{name: "subject-to-correlation", parentCarrier: blocker5SubjectCarried, childCarrier: blocker5CorrelationCarried},
		{name: "correlation-to-subject", parentCarrier: blocker5CorrelationCarried, childCarrier: blocker5SubjectCarried},
	} {
		t.Run(test.name, func(t *testing.T) {
			parent := blocker5LineageObservation("blocker5-parent-"+test.name, 1, metering.SemanticsCumulative, test.parentCarrier)
			parentRef, err := parent.Ref(parent.Subject.StoreID)
			if err != nil {
				t.Fatalf("parent ref: %v", err)
			}
			child := blocker5LineageObservation("blocker5-child-"+test.name, 2, metering.SemanticsCorrection, test.childCarrier)
			child.Supersedes = []metering.ObservationRef{parentRef}
			if err := metering.ValidateSupersessionGraph([]metering.Observation{child, parent}); err != nil {
				t.Fatalf("same effective lineage rejected in shuffled order: %v", err)
			}
		})
	}
}

func TestBlocker5_SupersessionRejectsTrueScopeMismatches(t *testing.T) {
	t.Parallel()

	parent := blocker5LineageObservation("blocker5-mismatch-parent", 1, metering.SemanticsCumulative, blocker5SubjectCarried)
	parentRef, err := parent.Ref(parent.Subject.StoreID)
	if err != nil {
		t.Fatalf("parent ref: %v", err)
	}
	for _, test := range []struct {
		name   string
		mutate func(*metering.Observation)
	}{
		{name: "provider-account", mutate: func(observation *metering.Observation) {
			observation.Correlation.ProviderAccountKey = "blocker5-other-account"
		}},
		{name: "call", mutate: func(observation *metering.Observation) { observation.Correlation.CallID = "blocker5-other-call" }},
		{name: "b-leg", mutate: func(observation *metering.Observation) {
			observation.Subject.BLegID = "blocker5-other-b-leg"
			observation.Correlation.BLegID = "blocker5-other-b-leg"
		}},
		{name: "stream", mutate: func(observation *metering.Observation) { observation.StreamID = "blocker5-other-stream" }},
		{name: "acquisition", mutate: func(observation *metering.Observation) { observation.Acquisition = metering.AcquisitionProviderHeader }},
		{name: "tenant", mutate: func(observation *metering.Observation) { observation.Correlation.TenantID = "blocker5-other-tenant" }},
		{name: "store", mutate: func(observation *metering.Observation) {
			observation.Subject.StoreID = "blocker5-other-store"
			observation.Correlation.StoreID = "blocker5-other-store"
		}},
		{name: "provider-request", mutate: func(observation *metering.Observation) {
			observation.Correlation.ProviderRequestID = "blocker5-other-request"
		}},
		{name: "provider-charge", mutate: func(observation *metering.Observation) {
			observation.Correlation.ProviderChargeID = "blocker5-other-charge"
		}},
		{name: "parent-work", mutate: func(observation *metering.Observation) {
			observation.Correlation.ParentWorkID = "blocker5-other-parent"
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			child := blocker5LineageObservation("blocker5-mismatch-"+test.name, 2, metering.SemanticsCorrection, blocker5CorrelationCarried)
			child.Supersedes = []metering.ObservationRef{parentRef}
			test.mutate(&child)
			if err := metering.ValidateSupersessionGraph([]metering.Observation{parent, child}); err == nil {
				t.Fatalf("scope mismatch was accepted")
			}
		})
	}

	// Keep the sentinel assertion explicit for the principal provider-account
	// mismatch used by callers to classify a rejected revision link.
	foreign := blocker5LineageObservation("blocker5-mismatch-sentinel", 2, metering.SemanticsCorrection, blocker5CorrelationCarried)
	foreign.Correlation.ProviderAccountKey = "blocker5-other-account"
	foreign.Supersedes = []metering.ObservationRef{parentRef}
	if err := metering.ValidateSupersessionGraph([]metering.Observation{parent, foreign}); !errors.Is(err, metering.ErrInvalidRevision) {
		t.Fatalf("provider-account mismatch error=%v, want ErrInvalidRevision", err)
	}
}

type blocker5LineageCarrier uint8

const (
	blocker5SubjectCarried blocker5LineageCarrier = iota
	blocker5CorrelationCarried
)

func blocker5LineageObservation(id string, sequence uint64, semantics string, carrier blocker5LineageCarrier) metering.Observation {
	value, err := metering.ParseDecimal("5")
	if err != nil {
		panic(err)
	}
	const storeID = "blocker5-store"
	subject := metering.SubjectRef{
		Kind: metering.SubjectBLeg, StoreID: storeID, TenantID: "blocker5-tenant", AccountID: "blocker5-account",
		ALegID: "blocker5-a-leg", RequestID: "blocker5-request", BillingCallID: "blocker5-billing-call", CallID: "blocker5-call",
		BLegID: "blocker5-b-leg", AttemptID: "blocker5-attempt", AttemptSeq: 7, SubmissionID: "blocker5-submission",
		ProviderAccountKey: "blocker5-provider-account", ProviderRequestID: "blocker5-provider-request", ProviderChargeID: "blocker5-provider-charge",
	}
	correlation := metering.CorrelationV2{
		StoreID: storeID, TenantID: "blocker5-tenant", RequestID: "blocker5-request", CallID: "blocker5-call", BillingCallID: "blocker5-billing-call",
		ALegID: "blocker5-a-leg", BLegID: subject.BLegID, AttemptID: subject.AttemptID, AttemptSeq: subject.AttemptSeq, SubmissionID: "blocker5-submission",
		ProviderAccountKey: "blocker5-provider-account", ProviderRequestID: "blocker5-provider-request", ProviderChargeID: "blocker5-provider-charge",
		ParentWorkID: "blocker5-parent-work",
	}
	if carrier == blocker5SubjectCarried {
		correlation.TenantID = ""
		correlation.RequestID = ""
		correlation.CallID = ""
		correlation.BillingCallID = ""
		correlation.ALegID = ""
		correlation.AttemptID = ""
		correlation.AttemptSeq = 0
		correlation.SubmissionID = ""
		correlation.ProviderAccountKey = ""
		correlation.ProviderRequestID = ""
		correlation.ProviderChargeID = ""
	} else {
		subject.TenantID = ""
		subject.RequestID = ""
		subject.CallID = ""
		subject.BillingCallID = ""
		subject.ALegID = ""
		subject.AttemptID = ""
		subject.AttemptSeq = 0
		subject.SubmissionID = ""
		subject.ProviderAccountKey = ""
		subject.ProviderRequestID = ""
		subject.ProviderChargeID = ""
	}
	now := time.Unix(20_000+int64(sequence), 0).UTC()
	return metering.Observation{
		Version: metering.ObservationVersionV2, ID: id, SourceEventKey: "blocker5-source-event", Revision: 1,
		StreamID: "blocker5-stream", Sequence: sequence, Origin: metering.OriginProvider, Acquisition: metering.AcquisitionProviderResponse,
		Authority: metering.AuthorityObservedClaim, Perspective: metering.PerspectiveOperator, Boundary: metering.BoundaryBackendIngress,
		Lifecycle: metering.LifecycleBackendAttempt, Subject: subject, Correlation: correlation,
		Semantics: semantics, ObservedAt: now, ReceivedAt: now, MappingRef: "blocker5.lineage.v1",
		Measures: []metering.Measure{{Key: metering.ComponentKey{Direction: metering.DirectionInput, Component: metering.ComponentImage, Unit: metering.UnitImage, SchemaID: "blocker5.lineage.v1"}, Value: &value, Quality: metering.QualityObserved}},
	}
}

func TestRepair8_SupersessionRejectsForeignSourceScopeInAnyOrder(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		mutate func(*metering.Observation)
	}{
		{
			name: "stream id",
			mutate: func(observation *metering.Observation) {
				observation.StreamID = "repair8-stream-other"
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
				observation.Correlation.ProviderAccountKey = "repair8-account-other"
			},
		},
		{
			name: "provider charge context",
			mutate: func(observation *metering.Observation) {
				observation.Correlation.ProviderChargeID = "repair8-charge-other"
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			parent := repair8Observation("repair8-parent-"+test.name, 1, metering.SemanticsCumulative)
			parentRef, err := parent.Ref(parent.Subject.StoreID)
			if err != nil {
				t.Fatalf("parent ref: %v", err)
			}
			correction := repair8Observation("repair8-correction-"+test.name, 2, metering.SemanticsCorrection)
			correction.Supersedes = []metering.ObservationRef{parentRef}
			test.mutate(&correction)

			for order, observations := range [][]metering.Observation{
				{parent, correction},
				{correction, parent},
			} {
				err := metering.ValidateSupersessionGraph(observations)
				if !errors.Is(err, metering.ErrInvalidRevision) {
					t.Fatalf("order %d error=%v, want ErrInvalidRevision for foreign source scope", order, err)
				}
			}
		})
	}
}

func TestRepair8_SupersessionAcceptsCompleteSameScopeInAnyOrder(t *testing.T) {
	t.Parallel()

	parent := repair8Observation("repair8-valid-parent", 1, metering.SemanticsCumulative)
	parentRef, err := parent.Ref(parent.Subject.StoreID)
	if err != nil {
		t.Fatalf("parent ref: %v", err)
	}
	correction := repair8Observation("repair8-valid-correction", 2, metering.SemanticsCorrection)
	correction.Supersedes = []metering.ObservationRef{parentRef}

	for order, observations := range [][]metering.Observation{
		{parent, correction},
		{correction, parent},
	} {
		if err := metering.ValidateSupersessionGraph(observations); err != nil {
			t.Fatalf("order %d same-scope edge: %v", order, err)
		}
	}
}

func repair8Observation(id string, sequence uint64, semantics string) metering.Observation {
	value, err := metering.ParseDecimal("5")
	if err != nil {
		panic(err)
	}
	subject := metering.SubjectRef{
		Kind: metering.SubjectBLeg, StoreID: "repair8-store", BLegID: "repair8-b-leg", AttemptID: "repair8-attempt",
	}
	return metering.Observation{
		Version: metering.ObservationVersionV2, ID: id, SourceEventKey: id + "-event", Revision: 1,
		StreamID: "repair8-stream", Sequence: sequence, Origin: metering.OriginLocal,
		Acquisition: metering.AcquisitionLocalTokenizer, Authority: metering.AuthorityObservedClaim,
		Perspective: metering.PerspectiveOperator, Boundary: metering.BoundaryBackendEgress,
		Lifecycle: metering.LifecycleBackendAttempt, Subject: subject,
		Correlation: metering.CorrelationV2{
			StoreID: subject.StoreID, BLegID: subject.BLegID, AttemptID: subject.AttemptID,
			ProviderAccountKey: "repair8-account", ProviderChargeID: "repair8-charge",
		},
		Semantics: semantics, ObservedAt: time.Unix(8_000, 0).UTC(), ReceivedAt: time.Unix(8_000, 0).UTC(),
		MappingRef: "repair8.v1", Measures: []metering.Measure{{
			Key:   metering.ComponentKey{Direction: metering.DirectionInput, Component: metering.ComponentImage, Unit: metering.UnitImage, SchemaID: "repair8.v1"},
			Value: &value, Quality: metering.QualityObserved, MethodRef: "repair8.v1",
		}},
	}
}

func TestRepair9_SupersessionNormalizesSubjectAndCorrelationLineage(t *testing.T) {
	t.Parallel()

	parent := repair9LineageObservation("repair9-lineage-parent", 1, metering.SemanticsCumulative)
	parent.Subject.BillingCallID = "repair9-call"
	parent.Correlation.BillingCallID = ""
	parent.Subject.ProviderAccountKey = "repair9-account"
	parent.Correlation.ProviderAccountKey = ""
	parentRef, err := parent.Ref(parent.Subject.StoreID)
	if err != nil {
		t.Fatalf("parent ref: %v", err)
	}
	correction := repair9LineageObservation("repair9-lineage-correction", 2, metering.SemanticsCorrection)
	correction.Subject.BillingCallID = ""
	correction.Correlation.BillingCallID = "repair9-call"
	correction.Subject.ProviderAccountKey = ""
	correction.Correlation.ProviderAccountKey = "repair9-account"
	correction.Supersedes = []metering.ObservationRef{parentRef}

	for order, observations := range [][]metering.Observation{{parent, correction}, {correction, parent}} {
		if err := metering.ValidateSupersessionGraph(observations); err != nil {
			t.Fatalf("order %d same effective lineage error=%v", order, err)
		}
	}

	foreign := correction
	foreign.ID = "repair9-lineage-foreign"
	foreign.SourceEventKey = "repair9-lineage-foreign-event"
	foreign.Correlation.BillingCallID = "repair9-other-call"
	foreign.Supersedes = []metering.ObservationRef{parentRef}
	if err := metering.ValidateSupersessionGraph([]metering.Observation{parent, foreign}); !errors.Is(err, metering.ErrInvalidRevision) {
		t.Fatalf("foreign lineage error=%v, want ErrInvalidRevision", err)
	}
}

func repair9LineageObservation(id string, sequence uint64, semantics string) metering.Observation {
	value, err := metering.ParseDecimal("5")
	if err != nil {
		panic(err)
	}
	subject := metering.SubjectRef{Kind: metering.SubjectBLeg, StoreID: "repair9-lineage-store", ALegID: "repair9-a", BLegID: "repair9-b", AttemptID: "repair9-attempt"}
	return metering.Observation{
		Version: metering.ObservationVersionV2, ID: id, SourceEventKey: id + "-event", Revision: 1,
		StreamID: "repair9-lineage-stream", Sequence: sequence, Origin: metering.OriginProvider,
		Acquisition: metering.AcquisitionProviderResponse, Authority: metering.AuthorityObservedClaim,
		Perspective: metering.PerspectiveOperator, Boundary: metering.BoundaryBackendIngress,
		Lifecycle: metering.LifecycleBackendAttempt, Subject: subject,
		Correlation: metering.CorrelationV2{StoreID: subject.StoreID, ALegID: subject.ALegID, BLegID: subject.BLegID, AttemptID: subject.AttemptID},
		Semantics:   semantics, ObservedAt: repair9Time(sequence), ReceivedAt: repair9Time(sequence), MappingRef: "repair9.lineage.v1",
		Measures: []metering.Measure{{Key: metering.ComponentKey{Direction: metering.DirectionInput, Component: metering.ComponentImage, Unit: metering.UnitImage, SchemaID: "repair9.lineage.v1"}, Value: &value, Quality: metering.QualityObserved}},
	}
}

func repair9Time(sequence uint64) time.Time {
	return time.Unix(9_000+int64(sequence), 0).UTC()
}
