package conformance

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
)

type accountingStubBehavior int

const (
	stubEmitWhenNegotiated accountingStubBehavior = iota
	stubEmitAlways
	stubEmitNever
	stubEmitAfterUsage
	stubEmitMismatched
	stubEmitV2Only
	stubEmitV2BeforeV1AfterUsage
	stubEmitDroppedCounters
	stubEmitSplitUsage
	stubEmitSnapshotSplitUsage
	stubEmitSummedSnapshotTotals
	stubEmitSecondConflictingV1
)

type accountingStubService struct {
	advertise         bool
	requireAccounting bool
	behavior          accountingStubBehavior
	lastInstance      *accountingStubInstance
}

func (s *accountingStubService) Describe(context.Context) (backendplugin.PluginDescriptor, error) {
	features := []backendplugin.Feature{{Name: backendplugin.FeatureOrderedItems}}
	if s.advertise {
		features = append(features, backendplugin.Feature{Name: backendplugin.FeatureAccountingEvidence, Required: s.requireAccounting})
	}
	return backendplugin.PluginDescriptor{
		ProtocolMajor: backendplugin.ProtocolMajorV2,
		ProtocolMinor: backendplugin.ProtocolMinorRawToolResult,
		PluginID:      "test-accounting",
		Version:       "0.1.0",
		Features:      features,
		Factories: []backendplugin.FactoryDescriptor{{
			Kind:           "fake-acct",
			CredentialMode: backendplugin.CredentialModeNone,
			AccessScope:    backendplugin.AccessScopeLocalOnly,
			ProcessSharing: backendplugin.ProcessSharingPerInstance,
		}},
	}, nil
}

func (s *accountingStubService) Configure(_ context.Context, req backendplugin.ConfigureRequest) (backendplugin.ConfiguredInstance, error) {
	if s.requireAccounting && !slices.Contains(req.Negotiation.EnabledFeatures, backendplugin.FeatureAccountingEvidence) {
		return nil, errors.New("required accounting evidence feature was not negotiated")
	}
	inst := &accountingStubInstance{behavior: s.behavior, neg: req.Negotiation}
	s.lastInstance = inst
	return inst, nil
}

type accountingStubInstance struct {
	behavior accountingStubBehavior
	neg      backendplugin.Negotiation
	closes   int
}

func (s *accountingStubInstance) Resolve(context.Context, *string) (backendplugin.ResolvedProfile, error) {
	return backendplugin.ResolvedProfile{}, nil
}

func (s *accountingStubInstance) ListModels(context.Context, uint32) (backendplugin.ListModelsResponse, error) {
	return backendplugin.ListModelsResponse{}, nil
}

func (s *accountingStubInstance) Close(context.Context) error { s.closes++; return nil }

func (s *accountingStubInstance) emits() bool {
	switch s.behavior {
	case stubEmitAlways, stubEmitAfterUsage, stubEmitMismatched, stubEmitV2Only, stubEmitV2BeforeV1AfterUsage, stubEmitDroppedCounters, stubEmitSplitUsage, stubEmitSnapshotSplitUsage, stubEmitSummedSnapshotTotals, stubEmitSecondConflictingV1:
		return true
	case stubEmitWhenNegotiated:
		return backendplugin.AccountingEvidenceNegotiated(s.neg)
	default:
		return false
	}
}

func (s *accountingStubInstance) Execute(stream backendplugin.ExecuteStream) error {
	start, err := stream.Recv()
	if err != nil {
		return err
	}
	if start.Kind != backendplugin.ClientFrameStart {
		return backendplugin.ErrInvalidFrame
	}
	if err := stream.Send(backendplugin.ServerFrame{Kind: backendplugin.ServerFrameAccepted}); err != nil {
		return err
	}
	seq := uint64(1)
	sendEvent := func(ev *backendplugin.CanonicalEvent) error {
		if err := stream.Send(backendplugin.ServerFrame{Kind: backendplugin.ServerFrameEvent, Sequence: seq, Event: ev}); err != nil {
			return err
		}
		seq++
		return nil
	}
	text := "ok"
	for _, ev := range []*backendplugin.CanonicalEvent{
		{Kind: backendplugin.EventResponseStarted},
		{Kind: backendplugin.EventMessageStarted},
		{Kind: backendplugin.EventTextDelta, Delta: &text},
	} {
		if err := sendEvent(ev); err != nil {
			return err
		}
	}
	sendSideband := func() error {
		if !s.emits() {
			return nil
		}
		in, out, total := int64(3), int64(7), int64(10)
		if s.behavior == stubEmitMismatched {
			in = 99
		}
		if s.behavior == stubEmitSummedSnapshotTotals {
			total = 13
		}
		evidence := backendplugin.AccountingEvidence{
			InputTokens: &in, OutputTokens: &out, TotalTokens: &total,
			Presence:  backendplugin.UsagePresence{InputTokens: true, OutputTokens: true, TotalTokens: true},
			Source:    backendplugin.AccountingSourceProviderReported,
			Authority: backendplugin.AccountingAuthorityAuthoritative,
			Plane:     backendplugin.AccountingPlaneProviderBillable,
			DedupeKey: "stub.usage:stream",
		}
		if s.behavior == stubEmitDroppedCounters {
			evidence.OutputTokens, evidence.TotalTokens = nil, nil
			evidence.Presence.OutputTokens, evidence.Presence.TotalTokens = false, false
		}
		if err := stream.Send(backendplugin.ServerFrame{Kind: backendplugin.ServerFrameAccountingEvidence, Sequence: seq, Accounting: &evidence}); err != nil {
			return err
		}
		seq++
		return nil
	}
	sendV2Sideband := func() error {
		if !s.emits() {
			return nil
		}
		evidence := economicV2Fixtures()[0].Evidence
		if err := stream.Send(backendplugin.ServerFrame{Kind: backendplugin.ServerFrameAccountingEvidence, Sequence: seq, AccountingV2: &evidence}); err != nil {
			return err
		}
		seq++
		return nil
	}
	switch s.behavior {
	case stubEmitV2Only, stubEmitV2BeforeV1AfterUsage:
		if err := sendV2Sideband(); err != nil {
			return err
		}
	case stubEmitAfterUsage:
	default:
		if err := sendSideband(); err != nil {
			return err
		}
	}
	in, out, total := int64(3), int64(7), int64(10)
	if s.behavior == stubEmitSplitUsage || s.behavior == stubEmitSnapshotSplitUsage || s.behavior == stubEmitSummedSnapshotTotals {
		// Split usage frames: input first, then output+total. The sideband
		// (already sent above) carries the folded totals. The snapshot
		// variants additionally declare the running total on the first
		// frame (3, then the inclusive 10), as snapshot-total producers do.
		firstUsage := backendplugin.UsageEvidence{
			InputTokens:  &in,
			Presence:     backendplugin.UsagePresence{InputTokens: true},
			RawUsageJSON: backendplugin.RawJSONAbsentValue(),
		}
		if s.behavior != stubEmitSplitUsage {
			firstTotal := int64(3)
			firstUsage.TotalTokens = &firstTotal
			firstUsage.Presence.TotalTokens = true
		}
		if err := sendEvent(&backendplugin.CanonicalEvent{
			Kind:  backendplugin.EventUsageDelta,
			Usage: &firstUsage,
		}); err != nil {
			return err
		}
		if err := sendEvent(&backendplugin.CanonicalEvent{
			Kind: backendplugin.EventUsageDelta,
			Usage: &backendplugin.UsageEvidence{
				OutputTokens: &out, TotalTokens: &total,
				Presence:     backendplugin.UsagePresence{OutputTokens: true, TotalTokens: true},
				RawUsageJSON: backendplugin.RawJSONAbsentValue(),
			},
		}); err != nil {
			return err
		}
	} else if err := sendEvent(&backendplugin.CanonicalEvent{
		Kind: backendplugin.EventUsageDelta,
		Usage: &backendplugin.UsageEvidence{
			InputTokens: &in, OutputTokens: &out, TotalTokens: &total,
			Presence:     backendplugin.UsagePresence{InputTokens: true, OutputTokens: true, TotalTokens: true},
			RawUsageJSON: backendplugin.RawJSONAbsentValue(),
		},
	}); err != nil {
		return err
	}
	if s.behavior == stubEmitAfterUsage || s.behavior == stubEmitV2BeforeV1AfterUsage {
		if err := sendSideband(); err != nil {
			return err
		}
	}
	if s.behavior == stubEmitSecondConflictingV1 {
		conflictIn, conflictOut, conflictTotal := int64(99), int64(7), int64(10)
		conflicting := backendplugin.AccountingEvidence{
			InputTokens: &conflictIn, OutputTokens: &conflictOut, TotalTokens: &conflictTotal,
			Presence:  backendplugin.UsagePresence{InputTokens: true, OutputTokens: true, TotalTokens: true},
			Source:    backendplugin.AccountingSourceProviderReported,
			Authority: backendplugin.AccountingAuthorityAuthoritative,
			Plane:     backendplugin.AccountingPlaneProviderBillable,
			DedupeKey: "stub.usage:second",
		}
		if err := stream.Send(backendplugin.ServerFrame{Kind: backendplugin.ServerFrameAccountingEvidence, Sequence: seq, Accounting: &conflicting}); err != nil {
			return err
		}
		seq++
	}
	if err := sendEvent(&backendplugin.CanonicalEvent{Kind: backendplugin.EventResponseFinished}); err != nil {
		return err
	}
	return stream.Send(backendplugin.ServerFrame{
		Kind: backendplugin.ServerFrameTerminal, Sequence: seq,
		Terminal: &backendplugin.Terminal{Status: backendplugin.TerminalSuccess},
	})
}

func TestCaseAccountingEvidenceNegotiated(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name              string
		advertise         bool
		requireAccounting bool
		behavior          accountingStubBehavior
		want              bool
	}{
		{name: "negotiated sideband before usage passes", advertise: true, behavior: stubEmitWhenNegotiated, want: true},
		{name: "always sideband before usage passes", advertise: true, behavior: stubEmitAlways, want: true},
		{name: "advertised but omitted sideband fails", advertise: true, behavior: stubEmitNever, want: false},
		{name: "sideband after usage fails", advertise: true, behavior: stubEmitAfterUsage, want: false},
		{name: "sideband counters mismatch fails", advertise: true, behavior: stubEmitMismatched, want: false},
		{name: "not advertised is not applicable", advertise: false, behavior: stubEmitWhenNegotiated, want: true},
		{name: "V2-only sideband when V1 advertised fails", advertise: true, behavior: stubEmitV2Only, want: false},
		{name: "V2 before usage and V1 after usage fails", advertise: true, behavior: stubEmitV2BeforeV1AfterUsage, want: false},
		{name: "sideband dropping billable counters fails", advertise: true, behavior: stubEmitDroppedCounters, want: false},
		{name: "required accounting negotiated sideband passes", advertise: true, requireAccounting: true, behavior: stubEmitWhenNegotiated, want: true},
		{name: "split usage deltas folded against sideband passes", advertise: true, behavior: stubEmitSplitUsage, want: true},
		{name: "snapshot totals in split frames fold to latest total", advertise: true, behavior: stubEmitSnapshotSplitUsage, want: true},
		{name: "summed snapshot totals in sideband fails", advertise: true, behavior: stubEmitSummedSnapshotTotals, want: false},
		{name: "second conflicting V1 sideband fails", advertise: true, behavior: stubEmitSecondConflictingV1, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			svc := &accountingStubService{advertise: tc.advertise, requireAccounting: tc.requireAccounting, behavior: tc.behavior}
			got := caseAccountingEvidenceNegotiated(context.Background(), svc, Options{})
			if got.Passed != tc.want {
				t.Fatalf("Passed = %v, want %v (detail: %s)", got.Passed, tc.want, got.Detail)
			}
		})
	}
}

// Both accounting cases configure a real instance; the conformance harness
// must release it deterministically instead of leaking the configured
// instance (whose Close owns transports and workers in real connectors).
func TestCaseAccountingEvidence_ClosesConfiguredInstance(t *testing.T) {
	t.Parallel()
	negotiated := &accountingStubService{advertise: true, behavior: stubEmitWhenNegotiated}
	if got := caseAccountingEvidenceNegotiated(context.Background(), negotiated, Options{}); !got.Passed {
		t.Fatalf("negotiated case = %+v, want pass", got)
	}
	if negotiated.lastInstance == nil || negotiated.lastInstance.closes == 0 {
		t.Fatal("negotiated case must close the configured instance")
	}
	unnegotiated := &accountingStubService{advertise: true, behavior: stubEmitWhenNegotiated}
	if got := caseAccountingEvidenceUnnegotiated(context.Background(), unnegotiated, Options{}); !got.Passed {
		t.Fatalf("unnegotiated case = %+v, want pass", got)
	}
	if unnegotiated.lastInstance == nil || unnegotiated.lastInstance.closes == 0 {
		t.Fatal("unnegotiated case must close the configured instance")
	}
}

func TestCaseAccountingEvidenceUnnegotiated(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name              string
		advertise         bool
		requireAccounting bool
		behavior          accountingStubBehavior
		want              bool
	}{
		{name: "negotiated-only emitter omits passes", advertise: true, behavior: stubEmitWhenNegotiated, want: true},
		{name: "always emitter fails", advertise: true, behavior: stubEmitAlways, want: false},
		{name: "never emitter passes", advertise: true, behavior: stubEmitNever, want: true},
		{name: "unadvertised always emitter fails", advertise: false, behavior: stubEmitAlways, want: false},
		{name: "required accounting feature is not applicable", advertise: true, requireAccounting: true, behavior: stubEmitAlways, want: true},
		{name: "split usage always emitter fails", advertise: false, behavior: stubEmitSplitUsage, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			svc := &accountingStubService{advertise: tc.advertise, requireAccounting: tc.requireAccounting, behavior: tc.behavior}
			got := caseAccountingEvidenceUnnegotiated(context.Background(), svc, Options{})
			if got.Passed != tc.want {
				t.Fatalf("Passed = %v, want %v (detail: %s)", got.Passed, tc.want, got.Detail)
			}
		})
	}
}
