package runtime

import (
	"context"
	"sync"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/internal/core/billingport"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/execview"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	"github.com/stretchr/testify/require"
)

type settlementRecordingProvider struct {
	id           string
	mu           sync.Mutex
	admitCalls   int
	settleCalls  int
	releaseCalls int
	lastFacts    []metering.Fact
	lastHandles  []string
}

func (p *settlementRecordingProvider) AdmitRequest(_ context.Context, in authority.RequestAdmission) (authority.Decision, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.admitCalls++
	return authority.Decision{
		Kind: authority.DecisionAllow,
		Reservations: []authority.Reservation{{
			Handle: p.id + "-reservation",
			Kind:   authority.ReservationQuota,
			Quantity: &metering.Quantity{
				Component: metering.ComponentInputToken,
				Unit:      metering.UnitToken,
				Value:     10,
				Present:   true,
			},
		}},
	}, nil
}

func (p *settlementRecordingProvider) SettleRequest(_ context.Context, in authority.RequestSettlement) (authority.Settlement, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.settleCalls++
	p.lastFacts = append([]metering.Fact(nil), in.Facts...)
	p.lastHandles = append([]string(nil), in.Handles...)
	return authority.OwnedFinalSettlement(in.Handles), nil
}

func (p *settlementRecordingProvider) ReleaseRequest(_ context.Context, in authority.RequestRelease) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.releaseCalls++
	return nil
}

func (p *settlementRecordingProvider) Counts() (admit, settle, release int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.admitCalls, p.settleCalls, p.releaseCalls
}

func (p *settlementRecordingProvider) Facts() []metering.Fact {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]metering.Fact(nil), p.lastFacts...)
}

func (p *settlementRecordingProvider) Handles() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.lastHandles...)
}

type stubExposureAdmission struct {
	exposure billingport.CallExposure
	err      error
}

func (s stubExposureAdmission) Admit(ctx context.Context, in BillingExposureAdmissionInput) (billingport.CallExposure, error) {
	if s.err != nil {
		return billingport.CallExposure{}, s.err
	}
	if s.exposure.AccountID != "" {
		return s.exposure, nil
	}
	return billingport.CallExposure{AccountID: in.AccountID}, nil
}

func TestRequestAuthority_SettlesAndClosesCompletedCall(t *testing.T) {
	testScript := []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: "hello differential authority parity"},
		{Kind: aipapi.EventUsageDelta, InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
		{Kind: aipapi.EventResponseFinished},
	}

	pricingRef := usageevidence.VersionRef{ID: "price-parity-v1", Version: "1"}
	chargePolicyRef := usageevidence.VersionRef{ID: "policy-parity-v1", Version: "1"}

	// 1. Canonical path execution
	exCanonical, _, _ := setupTestExecutor(t)
	provCanonical := &settlementRecordingProvider{id: "coord-canonical"}
	recCanonical := &recordingMeter{}
	exCanonical.MeteringRecorder = recCanonical
	exCanonical.RequestCoordinator = &authoritycoord.RequestCoordinator{
		Slots: []authoritycoord.RequestSlot{{
			ID: "quota", Class: authoritycoord.PriorityQuotaBudgetRate, Provider: provCanonical, Strength: authority.StrengthRequired,
		}},
	}
	exCanonical.BillingExposureAdmission = stubExposureAdmission{
		exposure: billingport.CallExposure{
			AccountID:       "acct-parity",
			PricingRef:      pricingRef,
			ChargePolicyRef: chargePolicyRef,
		},
	}
	var canonicalCalls []usageevidence.CallUsageRecord
	var cCallsMu sync.Mutex
	exCanonical.TerminalUsageSink = testTerminalSink{
		appendCall: func(ctx context.Context, record usageevidence.CallUsageRecord) error {
			cCallsMu.Lock()
			canonicalCalls = append(canonicalCalls, record)
			cCallsMu.Unlock()
			return nil
		},
	}
	exCanonical.Backends = map[string]execbackend.Backend{
		"default": {
			Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
			Open: func(ctx context.Context, call aipapi.Call, cand routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				return aipapi.CloseOnlyManagedStream{Stream: aipapi.NewFixedEventStream(testScript)}, nil
			},
		},
	}

	principal := execview.PrincipalView{ID: "usr-parity-test"}
	canonicalCtx := execview.WithPrincipal(context.Background(), principal)
	canonicalCall := &aipapi.Call{
		Route: aipapi.RouteIntent{Selector: "default:gpt-4o"},
		Messages: []aipapi.Message{{
			Role:  aipapi.RoleUser,
			Parts: []aipapi.Part{aipapi.TextPart("hello parity test")},
		}},
	}

	cStream, err := exCanonical.Execute(canonicalCtx, canonicalCall)
	require.NoError(t, err)
	defer func() { _ = cStream.Close() }()

	var canonicalEvents []aipapi.Event
	for {
		ev, rerr := cStream.Recv(canonicalCtx)
		if rerr != nil {
			break
		}
		canonicalEvents = append(canonicalEvents, ev)
	}
	require.NoError(t, cStream.Close())
	require.NotEmpty(t, canonicalEvents, "canonical path must produce events")

	cAdmit, cSettle, cRelease := provCanonical.Counts()
	require.Equal(t, 1, cAdmit, "canonical must admit exactly once")
	require.Equal(t, 1, cSettle, "canonical must settle exactly once")
	require.Equal(t, 0, cRelease, "canonical must not release on success")
	cFacts := provCanonical.Facts()
	require.Len(t, cFacts, 1, "canonical must pass frontend-egress fact into settlement")
	require.Equal(t, metering.BoundaryFrontendEgress, cFacts[0].Boundary)
	require.Equal(t, metering.PerspectiveCustomer, cFacts[0].Perspective)
	cHandles := provCanonical.Handles()
	require.NotEmpty(t, cHandles, "canonical must settle with reservation handles")

	cCallsMu.Lock()
	require.Len(t, canonicalCalls, 1, "one terminal call closure")
	cCall := canonicalCalls[0]
	cCallsMu.Unlock()
	require.Equal(t, "acct-parity", cCall.AccountID)
	require.Equal(t, pricingRef, cCall.CustomerPricingRef)
	require.Equal(t, chargePolicyRef, cCall.ChargePolicyRef)
	require.NotEmpty(t, cCall.CallID)
}
