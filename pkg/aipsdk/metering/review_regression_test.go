// Review-round metering regressions: V1 bridge lineage, media direction, and replay.

package metering_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

func TestReviewV1BridgeDoesNotInventLineage(t *testing.T) {
	t.Parallel()

	fact := metering.Fact{
		FactID: "fact-with-request", StreamID: "stream-1", Sequence: 1,
		Kind: metering.FactKindDelta, Perspective: metering.PerspectiveOperator,
		Boundary: metering.BoundaryBackendIngress, Lifecycle: metering.LifecycleBackendAttempt,
		Correlation: metering.Correlation{RequestID: "request-1"},
		Source:      metering.SourceProviderReported, Authority: metering.AuthorityAuthoritative,
		Presence: metering.PresencePresent,
		Quantities: []metering.Quantity{{
			Component: metering.ComponentOutputToken, Unit: metering.UnitToken, Value: 1, Present: true,
		}},
	}
	observation, err := metering.ObservationFromFact(fact)
	if err != nil {
		t.Fatal(err)
	}
	if observation.Correlation.CallID != "" {
		t.Fatalf("legacy request identity must not be copied into CallID: %q", observation.Correlation.CallID)
	}
	if observation.Subject.Kind != metering.SubjectRequest || observation.Subject.RequestID != "request-1" {
		t.Fatalf("legacy subject must use the proven request identity: %+v", observation.Subject)
	}

	fact.Correlation = metering.Correlation{}
	if _, err := metering.ObservationFromFact(fact); !errors.Is(err, metering.ErrUnrepresentableV1) {
		t.Fatalf("legacy fact without a proven subject must fail closed, err=%v", err)
	}
}

func TestReviewV1ProjectionLeavesParentWorkTraceAbsent(t *testing.T) {
	t.Parallel()

	observation := validV2Observation(t)
	observation.Measures = []metering.Measure{{
		Key: metering.ComponentKey{
			Direction: metering.DirectionOutput,
			Component: metering.ComponentOutputToken,
			Unit:      metering.UnitToken,
		},
		Value:   decimalPtr("1"),
		Quality: metering.QualityObserved,
	}}
	observation.Correlation.ParentWorkID = "parent-work-1"

	projected, err := metering.ProjectObservationToFact(observation)
	if err != nil {
		t.Fatal(err)
	}
	if projected.Correlation.TraceID != "" {
		t.Fatalf("ParentWorkID must not be fabricated as legacy TraceID: %q", projected.Correlation.TraceID)
	}
}

func TestReviewNonDirectionalKeysRetainNone(t *testing.T) {
	t.Parallel()

	cases := []metering.ComponentKey{
		{Direction: metering.DirectionNone, Component: metering.ComponentRequest, Unit: metering.UnitCount},
		{Direction: metering.DirectionNone, Component: metering.ComponentToolQuery, Unit: metering.UnitCount},
		{Direction: metering.DirectionNone, Component: metering.ComponentCredit, Unit: metering.UnitCredit},
		{Direction: metering.DirectionNone, Component: metering.ComponentStorage, Unit: metering.UnitByteSecond},
		{Direction: metering.DirectionNone, Component: "provider:resource", Unit: metering.UnitSecond, SchemaID: "provider:resource:v1"},
		{Direction: metering.DirectionNone, Component: "provider:account", Unit: metering.UnitPercent, SchemaID: "provider:account:v1"},
	}
	for _, key := range cases {
		if err := key.Validate(); err != nil {
			t.Errorf("non-directional key rejected: %+v: %v", key, err)
		}
	}
}

func TestReviewMediaRequiresDirection(t *testing.T) {
	for _, component := range []string{metering.ComponentImage, metering.ComponentAudio, metering.ComponentVideo, metering.ComponentFile} {
		key := metering.ComponentKey{Direction: metering.DirectionNone, Component: component, Unit: metering.UnitByte, SchemaID: "review-media-v2"}
		if err := key.Validate(); err == nil {
			t.Errorf("ambiguous %s direction accepted", component)
		}
	}
}

func TestReviewIdentityRejectsInvalidUTF8(t *testing.T) {
	for _, invalid := range []string{string([]byte{0xff}), string([]byte{0xfe})} {
		key := metering.ComponentKey{Direction: metering.DirectionInput, Component: "custom:" + invalid, Unit: metering.UnitByte, SchemaID: "review-v2"}
		if err := key.Validate(); err == nil {
			t.Errorf("invalid UTF-8 identity accepted; JSON hashing rewrites its bytes: %q", key.CanonicalKey())
		}
	}
}

func TestReviewLiftedObservationCanReplay(t *testing.T) {
	fact := metering.Fact{
		FactID: "legacy-fact", StreamID: "legacy-stream", Sequence: 1,
		Kind: metering.FactKindDelta, Perspective: metering.PerspectiveCustomer,
		Boundary: metering.BoundaryFrontendIngress, Lifecycle: metering.LifecycleLogicalRequest,
		Correlation: metering.Correlation{RequestID: "request-1"},
		Source:      metering.SourceProviderReported, Authority: metering.AuthorityAuthoritative,
		Presence: metering.PresencePresent, RecordedAt: time.Unix(1700000000, 0).UTC(),
		Quantities: []metering.Quantity{{Component: metering.ComponentOutputToken, Unit: metering.UnitToken, Value: 12, Present: true}},
	}
	observation, err := metering.ObservationFromFact(fact)
	if err != nil {
		t.Fatal(err)
	}
	wire, err := json.Marshal(observation)
	if err != nil {
		t.Fatal(err)
	}
	var generic metering.Observation
	if err := json.Unmarshal(wire, &generic); err != nil {
		t.Fatalf("generic observation decoding must remain available for inspection: %v", err)
	}
	if err := generic.Validate(); err == nil {
		t.Fatal("generic JSON decoding must not grant legacy provider authority")
	}

	replay, err := metering.ReadLegacyV1Observation(wire)
	if err != nil {
		t.Fatalf("trusted legacy reader must replay a selected historical record: %v", err)
	}
	if replay.Fingerprint() != observation.Fingerprint() {
		t.Fatal("replay changed observation fingerprint")
	}
	for _, mutate := range []func(*metering.Observation){
		func(o *metering.Observation) { o.Subject.StoreID = "new-v2-store" },
		func(o *metering.Observation) { o.Correlation.StoreID = "new-v2-store" },
		func(o *metering.Observation) {
			o.Subject.StoreID = "new-v2-store"
			o.Correlation.StoreID = "new-v2-store"
		},
	} {
		forgedTrusted := replay
		mutate(&forgedTrusted)
		if err := forgedTrusted.Validate(); err == nil {
			t.Fatal("trusted legacy exception must require both immutable legacy store identities")
		}
	}

	forgedWire := bytes.ReplaceAll(wire, []byte(`"store_id":"legacy_v1"`), []byte(`"store_id":"new-v2-store"`))
	var forged metering.Observation
	if err := json.Unmarshal(forgedWire, &forged); err != nil {
		t.Fatalf("forged observation should still be inspectable as generic JSON: %v", err)
	}
	if err := forged.Validate(); err == nil {
		t.Fatal("wire-controlled legacy markers bypass B-leg ownership in a non-legacy store")
	}
	if _, err := metering.ReadLegacyV1Observation(forgedWire); err == nil {
		t.Fatal("trusted legacy reader must reject a record outside the legacy store scope")
	}
	for _, tc := range []struct {
		name string
		from []byte
		to   []byte
	}{
		{name: "mapping", from: []byte(`"mapping_ref":"legacy_v1_fact"`), to: []byte(`"mapping_ref":"provider:v2"`)},
		{name: "acquisition", from: []byte(`"acquisition":"legacy_v1_fact"`), to: []byte(`"acquisition":"provider_response"`)},
		{name: "origin", from: []byte(`"origin":"provider"`), to: []byte(`"origin":"statement"`)},
		{name: "subject", from: []byte(`"kind":"logical_request"`), to: []byte(`"kind":"b_leg"`)},
	} {
		forged := bytes.Replace(wire, tc.from, tc.to, 1)
		if bytes.Equal(forged, wire) {
			t.Fatalf("%s fixture mutation did not change the durable representation", tc.name)
		}
		if _, err := metering.ReadLegacyV1Observation(forged); err == nil {
			t.Fatalf("trusted legacy reader accepted forged %s marker", tc.name)
		}
	}
}
