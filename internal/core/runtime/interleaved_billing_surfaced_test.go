package runtime

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/billingport"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/internal/plugins/features/interleavedthinking"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// TestExecutor_HiddenInterleavedThinkerLegIsNotTheSurfacedTurn proves that a
// hidden thinker leg never claims the surfaced turn. A surfaced-turn charge
// selects exactly one surfaced B-leg per logical call, so a thinker leg that
// also claims surfacing makes the served continuation unpriceable and the
// customer is never charged for work the provider billed us.
func TestExecutor_HiddenInterleavedThinkerLegIsNotTheSurfacedTurn(t *testing.T) {
	t.Parallel()

	const (
		thinkerBackend  = "thinker-be"
		executorBackend = "exec-be"
		selector        = "[thinker]" + thinkerBackend + ":m^" + executorBackend + ":m"
	)
	var thinkerOpens, executorOpens atomic.Int32
	transport := aipapi.NewBackendTransportCaps(aipapi.OperationTransportSupport{
		Operation: aipapi.OperationOpenAIChatCompletions,
		Modes:     []aipapi.TransportMode{aipapi.TransportModeStreaming, aipapi.TransportModeNonStreaming},
	})
	caps := aipapi.NewBackendCaps(aipapi.CapabilityStreaming)
	backends := map[string]execbackend.Backend{
		thinkerBackend: {
			Caps: caps, TransportCaps: transport,
			Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				thinkerOpens.Add(1)
				return aipapi.NewFixedEventStream([]aipapi.Event{
					{Kind: aipapi.EventResponseStarted},
					{Kind: aipapi.EventMessageStarted},
					{Kind: aipapi.EventTextDelta, Delta: interleavedthinking.MemoOpenTag + "billing plan" + interleavedthinking.MemoCloseTag},
					{Kind: aipapi.EventResponseFinished},
				}), nil
			},
		},
		executorBackend: {
			Caps: caps, TransportCaps: transport,
			Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				executorOpens.Add(1)
				return aipapi.NewFixedEventStream([]aipapi.Event{
					{Kind: aipapi.EventResponseStarted},
					{Kind: aipapi.EventMessageStarted},
					{Kind: aipapi.EventTextDelta, Delta: "billing answer"},
					{Kind: aipapi.EventResponseFinished},
				}), nil
			},
		},
	}

	ex, _ := testInterleavedExecutor(t, backends)
	ex.BillingIdentity = testBillingIdentity()
	ex.BillingCreditGate = creditGateFunc(func(context.Context, string) error { return nil })
	ex.BillingExposureAdmission = exposureAdmissionFunc(func(_ context.Context, in BillingExposureAdmissionInput) (billingport.CallExposure, error) {
		return billingport.CallExposure{
			AccountID:       "acct",
			CallID:          in.CallID,
			PricingRef:      usageevidence.VersionRef{ID: "pricing:test", Version: "1"},
			ChargePolicyRef: usageevidence.VersionRef{ID: "policy:test", Version: "1"},
			Status:          billingport.ExposureOpen,
		}, nil
	})
	var mu sync.Mutex
	var legs []usageevidence.CallLegUsageRecord
	ex.BillingLegObserver = BillingLegObserverFunc(func(_ context.Context, record usageevidence.CallLegUsageRecord) {
		mu.Lock()
		legs = append(legs, record)
		mu.Unlock()
	})
	ex.TerminalUsageSink = testTerminalSink{appendCall: func(context.Context, usageevidence.CallUsageRecord) error { return nil }}

	first := &aipapi.Call{
		Route: aipapi.RouteIntent{Selector: selector},
		Messages: []aipapi.Message{{
			Role:  aipapi.RoleUser,
			Parts: []aipapi.Part{aipapi.TextPart("plan this")},
		}},
		Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions, DeliveryMode: aipapi.DeliveryModeNonStreaming},
		Session:    aipapi.SessionRef{AuthoritativeSessionID: "sess-billing-thinker", ContinuityKey: "sess-billing-thinker"},
	}
	firstStream, err := ex.Execute(context.Background(), first)
	if err != nil {
		t.Fatalf("first execute: %v", err)
	}
	if _, err := aipapi.Collect(context.Background(), firstStream); err != nil {
		t.Fatalf("first collect: %v", err)
	}

	// The second turn resumes the same A-leg, so the persisted thinker cycle
	// advances to the thinker branch and continues hidden into its executor.
	second := &aipapi.Call{
		Route: aipapi.RouteIntent{Selector: selector},
		Messages: []aipapi.Message{{
			Role:  aipapi.RoleUser,
			Parts: []aipapi.Part{aipapi.TextPart("plan this")},
		}},
		Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions, DeliveryMode: aipapi.DeliveryModeNonStreaming},
	}
	resumeTestInterleavedCall(first, second)
	secondStream, err := ex.Execute(context.Background(), second)
	if err != nil {
		t.Fatalf("second execute: %v", err)
	}
	if _, err := aipapi.Collect(context.Background(), secondStream); err != nil {
		t.Fatalf("second collect: %v", err)
	}

	if thinkerOpens.Load() != 1 || executorOpens.Load() != 2 {
		t.Fatalf("provider opens thinker=%d executor=%d, want 1 and 2", thinkerOpens.Load(), executorOpens.Load())
	}

	mu.Lock()
	got := append([]usageevidence.CallLegUsageRecord(nil), legs...)
	mu.Unlock()
	if len(got) != 3 {
		t.Fatalf("billing legs = %d, want 3: %+v", len(got), got)
	}
	byBackend := make(map[string][]usageevidence.CallLegUsageRecord, 2)
	for _, leg := range got {
		byBackend[leg.BackendID] = append(byBackend[leg.BackendID], leg)
	}
	thinkerLegs := byBackend[thinkerBackend]
	if len(thinkerLegs) != 1 {
		t.Fatalf("thinker legs = %d, want 1: %+v", len(thinkerLegs), got)
	}
	if thinkerLegs[0].Surfaced != usageevidence.SurfacedNo {
		t.Errorf("thinker leg surfaced = %q, want %q: the thinker is planning context, not the served turn",
			thinkerLegs[0].Surfaced, usageevidence.SurfacedNo)
	}
	executorLegs := byBackend[executorBackend]
	if len(executorLegs) != 2 {
		t.Fatalf("executor legs = %d, want 2: %+v", len(executorLegs), got)
	}
	for _, leg := range executorLegs {
		if leg.Surfaced != usageevidence.SurfacedYes {
			t.Errorf("executor leg %s surfaced = %q, want %q", leg.BLegID, leg.Surfaced, usageevidence.SurfacedYes)
		}
	}
	// The hidden thinker and its continuation executor are one logical client
	// call, so the surfaced-turn charge sees one surfaced B-leg in that call.
	continuationSurfaced := 0
	for _, leg := range executorLegs {
		if leg.CallID == thinkerLegs[0].CallID && leg.Surfaced == usageevidence.SurfacedYes {
			continuationSurfaced++
		}
	}
	if continuationSurfaced != 1 {
		t.Errorf("surfaced legs in the thinker call = %d, want exactly 1: %+v", continuationSurfaced, got)
	}
}
