// V2 economic evidence ABI and forward-execute drain contracts.

package backendplugin_test

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	backendpluginv1 "github.com/aiproxer/aiproxer/api/backendplugin/v1"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

func TestEconomicABI_V2ObservationRoundTripPreservesTypedEvidence(t *testing.T) {
	t.Parallel()

	want := backendplugin.AccountingEvidenceV2{
		Observation: v2ObservationFixture(),
		Coverage:    backendplugin.EvidenceCoverageComplete,
	}
	wire, err := backendplugin.AccountingEvidenceV2ToProto(&want)
	if err != nil {
		t.Fatalf("to proto: %v", err)
	}
	if gotSize := proto.Size(wire); gotSize == 0 || gotSize > int(backendplugin.DefaultMaxEconomicObservationBytes) {
		t.Fatalf("wire size=%d outside bounded V2 observation size", gotSize)
	}
	got, err := backendplugin.AccountingEvidenceV2FromProto(wire)
	if err != nil {
		t.Fatalf("from proto: %v", err)
	}
	if got.Observation.Fingerprint() != want.Observation.Fingerprint() {
		t.Fatalf("observation fingerprint changed: got=%s want=%s", got.Observation.Fingerprint(), want.Observation.Fingerprint())
	}
	if got.Observation.Measures[0].Key.Direction != metering.DirectionInput || got.Observation.Measures[0].Key.Unit != metering.UnitImage {
		t.Fatalf("multimodal key lost: %+v", got.Observation.Measures[0].Key)
	}
	if len(got.Observation.Charges) != 1 || got.Observation.Charges[0].Amount == nil || got.Observation.Charges[0].Amount.CanonicalString() != "12345/2" {
		t.Fatalf("exact charge lost: %+v", got.Observation.Charges)
	}
}

func TestEconomicABI_PresenceAndUnsafeBoundsFailClosed(t *testing.T) {
	t.Parallel()

	zero := &backendpluginv1.EconomicDecimalV2{Coefficient: "0", Scale: 0}
	if _, err := backendplugin.EconomicDecimalV2FromProto(zero); err != nil {
		t.Fatalf("explicit zero should be representable: %v", err)
	}
	bad := &backendpluginv1.EconomicDecimalV2{Coefficient: "1.2", Scale: 1}
	if _, err := backendplugin.EconomicDecimalV2FromProto(bad); err == nil {
		t.Fatal("unexpected decimal type/lexeme was accepted")
	} else if errors.Is(err, backendplugin.ErrInvalidFrame) && len(err.Error()) > 512 {
		t.Fatalf("unsafe error was not bounded: %v", err)
	}
	oversized := v2ObservationFixture()
	oversized.Evidence = []metering.SafeEvidenceField{{
		Path: "$.usage.safe", Lexeme: string(make([]byte, metering.MaxSafeEvidenceFieldBytes+1)), Present: true,
		Acquisition: metering.AcquisitionProviderResponse,
	}}
	if _, err := backendplugin.AccountingEvidenceV2ToProto(&backendplugin.AccountingEvidenceV2{Observation: oversized}); err == nil {
		t.Fatal("oversized safe evidence was accepted")
	}
}

func TestEconomicABI_NegotiationAndCapabilityAreExplicit(t *testing.T) {
	t.Parallel()
	host := backendplugin.ProtocolOffer{
		Major: backendplugin.ProtocolMajorV2, Minor: backendplugin.ProtocolMinorAccountingEvidenceV2,
		DisableTransportRetries: true,
		Features:                []backendplugin.Feature{{Name: backendplugin.FeatureOrderedItems}, {Name: backendplugin.FeatureAccountingEvidenceV2, Required: true}},
	}
	peer := host
	neg, err := backendplugin.Negotiate(host, peer)
	if err != nil || !backendplugin.AccountingEvidenceV2Negotiated(neg) {
		t.Fatalf("V2 negotiation failed: neg=%+v err=%v", neg, err)
	}
	old := backendplugin.ProtocolOffer{Major: backendplugin.ProtocolMajorV2, Minor: backendplugin.ProtocolMinorAccountingEvidence, DisableTransportRetries: true, Features: []backendplugin.Feature{{Name: backendplugin.FeatureOrderedItems}}}
	if _, err := backendplugin.Negotiate(host, old); !errors.Is(err, backendplugin.ErrUnknownRequiredFeature) && !errors.Is(err, backendplugin.ErrIncompatibleMinor) {
		t.Fatalf("strict V2 offer against old peer was not rejected: %v", err)
	}
	if backendplugin.AccountingEvidenceV2Negotiated(backendplugin.Negotiation{
		Compatible: true, NegotiatedMinor: backendplugin.ProtocolMinorAccountingEvidenceV2,
	}) {
		t.Fatal("V2 capability was inferred without the negotiated feature")
	}
}

func TestEconomicABI_V2SidebandRetainsHostOnlyFrameShape(t *testing.T) {
	t.Parallel()
	evidence := &backendplugin.AccountingEvidenceV2{Observation: v2ObservationFixture()}
	frame := backendplugin.ServerFrame{Kind: backendplugin.ServerFrameAccountingEvidence, AccountingV2: evidence}
	if err := frame.ValidateShape(); err != nil {
		t.Fatalf("V2 frame shape: %v", err)
	}
	wire, err := backendplugin.ServerFrameToProto(frame)
	if err != nil {
		t.Fatalf("frame to proto: %v", err)
	}
	if wire.GetAccountingEvidenceV2() == nil || wire.GetAccountingEvidence() != nil {
		t.Fatalf("V2 frame was not isolated from V1 accounting payload")
	}
	got, err := backendplugin.ServerFrameFromProto(wire)
	if err != nil {
		t.Fatalf("frame from proto: %v", err)
	}
	if got.AccountingV2 == nil || got.AccountingV2.Observation.ID != evidence.Observation.ID {
		t.Fatalf("V2 frame evidence lost: %+v", got.AccountingV2)
	}
}

func TestEconomicABI_PreservesV1TagsAndAddsOnlyNewTags(t *testing.T) {
	t.Parallel()
	assertFieldNumber := func(t *testing.T, message protoreflect.MessageDescriptor, name protoreflect.Name, want protoreflect.FieldNumber) {
		t.Helper()
		field := message.Fields().ByName(name)
		if field == nil || field.Number() != want {
			t.Fatalf("%s.%s number=%v want %d", message.FullName(), name, fieldNumber(field), want)
		}
	}
	accounting := (&backendpluginv1.AccountingEvidence{}).ProtoReflect().Descriptor()
	for name, number := range map[protoreflect.Name]protoreflect.FieldNumber{
		"input_tokens": 1, "output_tokens": 2, "cache_read_tokens": 3, "cache_write_tokens": 4,
		"reasoning_tokens": 5, "total_tokens": 6, "presence": 7, "source": 8, "authority": 9,
		"plane": 10, "dedupe_key": 11,
	} {
		assertFieldNumber(t, accounting, name, number)
	}
	frame := (&backendpluginv1.ExecuteServerFrame{}).ProtoReflect().Descriptor()
	assertFieldNumber(t, frame, "accounting_evidence", 7)
	assertFieldNumber(t, frame, "prompt_cache_observation", 8)
	assertFieldNumber(t, frame, "accounting_evidence_v2", 9)
	finalizer := (&backendpluginv1.FinalizeBillingResponse{}).ProtoReflect().Descriptor()
	assertFieldNumber(t, finalizer, "usage", 1)
	assertFieldNumber(t, finalizer, "evidence_quality", 2)
	assertFieldNumber(t, finalizer, "accounting_evidence_v2", 3)
}

func TestEconomicABI_UnknownV2WireFieldsFailClosed(t *testing.T) {
	t.Parallel()
	wire, err := backendplugin.EconomicObservationV2ToProto(v2ObservationFixture())
	if err != nil {
		t.Fatalf("encode observation: %v", err)
	}
	wire.Measures[0].Key.ProtoReflect().SetUnknown([]byte{0x98, 0x06, 0x01})
	if _, err := backendplugin.EconomicObservationV2FromProto(wire); err == nil {
		t.Fatal("unknown nested V2 field was silently discarded")
	} else if errors.Is(err, backendplugin.ErrInvalidFrame) && len(err.Error()) > 512 {
		t.Fatalf("unknown-field error was not bounded: %v", err)
	}
}

func fieldNumber(field protoreflect.FieldDescriptor) protoreflect.FieldNumber {
	if field == nil {
		return 0
	}
	return field.Number()
}

func v2ObservationFixture() metering.Observation {
	now := time.Unix(1700000000, 123000000).UTC()
	inputImage := metering.ComponentKey{Direction: metering.DirectionInput, Component: metering.ComponentImage, Unit: metering.UnitImage, SchemaID: "provider.media.v2"}
	return metering.Observation{
		Version: metering.ObservationVersionV2,
		ID:      "obs-v2-1", SourceEventKey: "provider-event-1", Revision: 1,
		StreamID: "stream-v2", Sequence: 4,
		Origin: metering.OriginProvider, Acquisition: metering.AcquisitionProviderResponse,
		Authority: metering.AuthorityObservedClaim, Perspective: metering.PerspectiveOperator,
		Boundary: metering.BoundaryBackendIngress, Lifecycle: metering.LifecycleBackendAttempt,
		Subject:     metering.SubjectRef{Kind: metering.SubjectBLeg, StoreID: "metering", BLegID: "b-v2", AttemptID: "attempt-v2"},
		Correlation: metering.CorrelationV2{StoreID: "metering", BLegID: "b-v2", AttemptID: "attempt-v2", ProviderRequestID: "provider-request-1", ProviderAccountKey: "acct-1"},
		Scope:       scope.PrincipalScopeView{SubjectKind: scope.SubjectService, PrincipalID: scope.Known("service-1")},
		Semantics:   metering.SemanticsDelta, ObservedAt: now, ReceivedAt: now.Add(time.Millisecond), MappingRef: "provider-schema-v2",
		Measures: []metering.Measure{{Key: inputImage, Value: &metering.Decimal{Coefficient: "2", Scale: 0}, Quality: metering.QualityObserved}},
		Charges:  []metering.ReportedCharge{{ChargeItemID: "charge-1", Component: &inputImage, Amount: &metering.Decimal{Coefficient: "123450", Scale: 3}, Currency: "USD", Kind: metering.ChargeKindComponent}},
		Evidence: []metering.SafeEvidenceField{{Path: "$.usage.image_count", Lexeme: "2", Present: true, Acquisition: metering.AcquisitionProviderResponse}},
	}
}

func TestEconomicForward_DrainsV2BeforeCanonicalAndOnOpenFailure(t *testing.T) {
	t.Parallel()
	evidence := backendplugin.AccountingEvidenceV2{Observation: v2ObservationFixture(), Coverage: backendplugin.EvidenceCoverageComplete}
	for _, tc := range []struct {
		name    string
		openErr error
	}{
		{name: "receive", openErr: nil},
		{name: "open failure", openErr: errors.New("open failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stream := &v2NegotiatedStream{fakeExecuteStream: newFakeExecuteStream(context.Background(), validStartFrame(t)), neg: v2ForwardNegotiation()}
			ms := &v2EconomicManaged{evidence: []backendplugin.AccountingEvidenceV2{evidence}, events: []aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: "visible"}}}
			err := backendplugin.ForwardExecute(stream, func(context.Context, backendplugin.Invocation, aipapi.Call) (aipapi.ManagedEventStream, error) {
				return ms, tc.openErr
			})
			if tc.openErr != nil {
				if !errors.Is(err, tc.openErr) {
					t.Fatalf("error=%v, want open error", err)
				}
			} else if err != nil {
				t.Fatalf("ForwardExecute: %v", err)
			}
			if len(stream.sent) < 2 || stream.sent[1].AccountingV2 == nil {
				t.Fatalf("V2 evidence was not drained before terminal/error: %+v", stream.sent)
			}
			for _, frame := range stream.sent {
				if frame.Kind == backendplugin.ServerFrameEvent && frame.Event != nil && frame.Event.Kind == backendplugin.EventUsageDelta {
					t.Fatal("host-only V2 evidence became a canonical usage event")
				}
			}
		})
	}
}

func TestEconomicForward_UnsupportedV2FailsClosedBeforeProviderContent(t *testing.T) {
	t.Parallel()
	stream := newFakeExecuteStream(context.Background(), validStartFrame(t))
	ms := &v2EconomicManaged{evidence: []backendplugin.AccountingEvidenceV2{{Observation: v2ObservationFixture()}}}
	err := backendplugin.ForwardExecute(stream, func(context.Context, backendplugin.Invocation, aipapi.Call) (aipapi.ManagedEventStream, error) {
		return ms, nil
	})
	if !errors.Is(err, backendplugin.ErrAccountingEvidenceV2Unsupported) {
		t.Fatalf("error=%v, want unsupported V2 capability", err)
	}
	for _, frame := range stream.sent {
		if frame.Kind == backendplugin.ServerFrameEvent {
			t.Fatal("provider content was forwarded after unsupported V2 evidence")
		}
	}
}

func TestEconomicForward_OldHostEmptyV2KeepsLegacyV1(t *testing.T) {
	t.Parallel()
	input := int64(5)
	legacy := backendplugin.AccountingEvidence{
		InputTokens: &input,
		Presence:    aipapi.UsagePresence{InputTokens: true},
		Source:      backendplugin.AccountingSourceProviderReported,
		Authority:   backendplugin.AccountingAuthorityAuthoritative,
		Plane:       backendplugin.AccountingPlaneProviderBillable,
		DedupeKey:   "legacy-v1-v2",
	}
	stream := &v2NegotiatedStream{
		fakeExecuteStream: newFakeExecuteStream(context.Background(), validStartFrame(t)),
		neg: backendplugin.Negotiation{
			Compatible: true, NegotiatedMinor: backendplugin.ProtocolMinorAccountingEvidenceV2 - 1,
			EnabledFeatures: []string{backendplugin.FeatureCancellationHandshake},
		},
	}
	ms := &v2EconomicManaged{
		legacy: []backendplugin.AccountingEvidence{legacy},
		events: []aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: "visible"}},
	}
	if err := backendplugin.ForwardExecute(stream, func(context.Context, backendplugin.Invocation, aipapi.Call) (aipapi.ManagedEventStream, error) {
		return ms, nil
	}); err != nil {
		t.Fatalf("ForwardExecute: %v", err)
	}
	if len(stream.sent) < 4 || stream.sent[1].Accounting == nil || stream.sent[1].Accounting.DedupeKey != legacy.DedupeKey {
		t.Fatalf("old-host frames = %+v, want legacy V1 evidence before content", stream.sent)
	}
	if stream.sent[2].Kind != backendplugin.ServerFrameEvent || stream.sent[2].Event == nil || stream.sent[2].Event.Delta == nil || *stream.sent[2].Event.Delta != "visible" {
		t.Fatalf("canonical event was not forwarded after empty V2 drain: %+v", stream.sent)
	}
}

func v2ForwardNegotiation() backendplugin.Negotiation {
	return backendplugin.Negotiation{
		Compatible: true, NegotiatedMinor: backendplugin.ProtocolMinorAccountingEvidenceV2,
		EnabledFeatures: []string{backendplugin.FeatureAccountingEvidenceV2, backendplugin.FeatureCancellationHandshake},
	}
}

type v2NegotiatedStream struct {
	*fakeExecuteStream
	neg backendplugin.Negotiation
}

func (s *v2NegotiatedStream) Negotiation() backendplugin.Negotiation { return s.neg }

type v2EconomicManaged struct {
	evidence []backendplugin.AccountingEvidenceV2
	legacy   []backendplugin.AccountingEvidence
	events   []aipapi.Event
	index    int
}

func (m *v2EconomicManaged) Recv(context.Context) (aipapi.Event, error) {
	if m.index >= len(m.events) {
		return aipapi.Event{}, io.EOF
	}
	ev := m.events[m.index]
	m.index++
	return ev, nil
}

func (m *v2EconomicManaged) Send(aipapi.Event) error { return nil }
func (m *v2EconomicManaged) Close() error            { return nil }
func (m *v2EconomicManaged) Cancel(context.Context, aipapi.CancelCause) aipapi.CancelResult {
	return aipapi.CancelResult{Mode: aipapi.CancelModeCloseOnly}
}

func (m *v2EconomicManaged) DrainAccountingEvidenceV2() []backendplugin.AccountingEvidenceV2 {
	out := append([]backendplugin.AccountingEvidenceV2(nil), m.evidence...)
	m.evidence = nil
	return out
}

func (m *v2EconomicManaged) DrainAccountingEvidence() []backendplugin.AccountingEvidence {
	out := append([]backendplugin.AccountingEvidence(nil), m.legacy...)
	m.legacy = nil
	return out
}
