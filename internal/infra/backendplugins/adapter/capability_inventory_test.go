package adapter_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/modelregistry"
	"github.com/aiproxer/aiproxer/internal/infra/backendplugins/adapter"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/modelinventory"
)

type flakyInventorySession struct {
	minimalSession
	fail     atomic.Bool
	deadline time.Time
	calls    int
}

func TestInventory_RegistryFetchTimeoutReachesGenericSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sess := &flakyInventorySession{}
		profile, _ := sess.Resolve(t.Context(), nil)
		provider := adapter.Build(sess, profile, adapter.Options{}).Backend.ModelInventory
		for _, budget := range []time.Duration{time.Minute, time.Second, 0} {
			want := budget
			if want == 0 {
				want = 5 * time.Second
			}
			result, err := modelregistry.Build(t.Context(), []modelregistry.BackendInventory{{
				BackendID: "fake", Kind: "fake", BackendPrefixes: []string{"fake"},
				Provider: provider, FetchTimeout: budget,
			}}, nil)
			if err != nil || result.Registry.Len() != 1 || !sess.deadline.Equal(time.Now().Add(want)) {
				t.Fatalf("budget %v: result=%+v deadline=%v err=%v", budget, result, sess.deadline, err)
			}
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := provider.LoadModels(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled inventory: %v", err)
		}
		calls := sess.calls
		var nilContext context.Context
		if _, err := provider.LoadModels(nilContext); !errors.Is(err, modelinventory.ErrNilContext) || sess.calls != calls {
			t.Fatalf("nil inventory: err=%v calls=%d want=%d", err, sess.calls, calls)
		}
	})
}

type reasoningReplaySession struct {
	minimalSession
}

func (s *reasoningReplaySession) Resolve(context.Context, *string) (backendplugin.ResolvedProfile, error) {
	return backendplugin.ResolvedProfile{
		Capabilities:             backendplugin.CapabilitySummary{Streaming: true, ReasoningReplay: true},
		ReasoningReplaySupported: true,
	}, nil
}

func TestCapability_ReasoningReplayReturnsExactResponsesDialect(t *testing.T) {
	t.Parallel()

	sess := &reasoningReplaySession{}
	profile, err := sess.Resolve(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	br := adapter.Build(sess, profile, adapter.Options{InstanceID: "reasoning"})
	if br.Backend.ResolveReplaySupport == nil {
		t.Fatal("expected replay support resolver")
	}
	support := br.Backend.ResolveReplaySupport(context.Background(), testCall(), testCand())
	if len(support.Dialects) != 1 || support.Dialects[0] != aipapi.ReasoningDialectOpenAIResponsesItemV1 {
		t.Fatalf("dialects = %v", support.Dialects)
	}
}

// Claim: the Backend Build constructs answers the same replay dialects
// from ResolveSupport and ResolveReplaySupport, claiming the
// openresponses dialect exactly when this call's openresponses reasoning
// is bridgeable and the exact-fields ABI is negotiated — the single
// eligibility definition execution enforces (#2886 plugin bridge
// follow-up). EffectiveSupport prefers ResolveSupport, so a stale
// ResolveSupport silently shadows the bridged claim at admission.
// Source: replaySupportForCall (one eligibility definition for admission
// and execution); execbackend.EffectiveSupport compound preference.
// Mutant: ResolveSupport falls back to replaySupportFromProfile ->
// bridgeable call claims openresponses via ResolveReplaySupport but not
// via ResolveSupport -> FAIL.
func TestBuild_ReplaySupportCallbacksAgreeOnOpenResponsesBridge2886(t *testing.T) {
	t.Parallel()

	exactNeg := backendplugin.Negotiation{Compatible: true, NegotiatedMinor: backendplugin.ProtocolMinorExactOpenResponsesFields, EnabledFeatures: []string{backendplugin.FeatureExactOpenResponsesFields}}
	embedded := func(id string) aipapi.Call {
		return aipapi.Call{Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, ID: "msg-0", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}},
			{Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
					ID:             id,
					Dialect:        aipapi.ReasoningDialectOpenResponsesItemV1,
					Summary:        json.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
					SummaryPresent: true,
				}},
				{Kind: aipapi.ContentPartText, Text: "answer"},
			}},
		}}
	}
	contains := func(support aipapi.ReasoningReplaySupport, d aipapi.ReasoningDialect) bool {
		for _, got := range support.Dialects {
			if aipapi.NormalizeReasoningDialect(got) == d {
				return true
			}
		}
		return false
	}
	for _, tt := range []struct {
		name              string
		call              aipapi.Call
		neg               backendplugin.Negotiation
		wantOpenResponses bool
	}{
		{"bridgeable with exact negotiation", embedded("rs_2"), exactNeg, true},
		{"unbridgeable ID-less part", embedded(""), exactNeg, false},
		{"bridgeable without exact negotiation", embedded("rs_2"), backendplugin.Negotiation{}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			sess := &reasoningReplaySession{}
			profile, err := sess.Resolve(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			br := adapter.Build(sess, profile, adapter.Options{InstanceID: "reasoning-bridge-callbacks", Negotiation: tt.neg})
			if br.Backend.ResolveSupport == nil || br.Backend.ResolveReplaySupport == nil {
				t.Fatal("expected both replay support callbacks")
			}
			viaSupport := br.Backend.ResolveSupport(context.Background(), tt.call, testCand()).Replay
			viaReplay := br.Backend.ResolveReplaySupport(context.Background(), tt.call, testCand())
			if !slices.Equal(viaSupport.Dialects, viaReplay.Dialects) {
				t.Fatalf("callbacks disagree: ResolveSupport dialects = %v, ResolveReplaySupport dialects = %v", viaSupport.Dialects, viaReplay.Dialects)
			}
			if !contains(viaSupport, aipapi.ReasoningDialectOpenAIResponsesItemV1) {
				t.Fatalf("replay-enabled backend must claim the responses dialect, got %v", viaSupport.Dialects)
			}
			if got := contains(viaSupport, aipapi.ReasoningDialectOpenResponsesItemV1); got != tt.wantOpenResponses {
				t.Fatalf("openresponses claimed = %v, want %v, dialects = %v", got, tt.wantOpenResponses, viaSupport.Dialects)
			}
		})
	}
}

func (s *flakyInventorySession) Resolve(context.Context, *string) (backendplugin.ResolvedProfile, error) {
	return backendplugin.ResolvedProfile{
		Capabilities:             backendplugin.CapabilitySummary{Streaming: true},
		SupportsDynamicInventory: true,
		EvidenceSource:           "test",
	}, nil
}

func (s *flakyInventorySession) ListModels(ctx context.Context, _ uint32) (backendplugin.ListModelsResponse, error) {
	s.calls++
	s.deadline, _ = ctx.Deadline()
	if err := ctx.Err(); err != nil {
		return backendplugin.ListModelsResponse{}, err
	}
	if s.fail.Load() {
		return backendplugin.ListModelsResponse{}, errors.New("refresh failed")
	}
	return backendplugin.ListModelsResponse{
		Models: []backendplugin.ModelDescriptor{{
			CanonicalModelID: "catalog/m1", NativeModelID: "m1", FactoryKind: "fake",
		}},
		InventorySource: "test",
		FetchedUnixMS:   1,
	}, nil
}

func TestInventory_RefreshFailureFailsClosed(t *testing.T) {
	t.Parallel()
	sess := &flakyInventorySession{}
	sess.fail.Store(true)
	profile, _ := sess.Resolve(context.Background(), nil)
	br := adapter.Build(sess, profile, adapter.Options{InstanceID: "inv"})
	if br.Backend.ModelInventory == nil {
		t.Fatal("expected inventory provider")
	}
	_, err := br.Backend.ModelInventory.LoadModels(context.Background())
	if err == nil {
		t.Fatal("refresh failure must surface")
	}
}

func TestInventory_ProvenancePreserved(t *testing.T) {
	t.Parallel()
	sess := &flakyInventorySession{}
	profile, _ := sess.Resolve(context.Background(), nil)
	br := adapter.Build(sess, profile, adapter.Options{InstanceID: "inv2"})
	snap, err := br.Backend.ModelInventory.LoadModels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.Source != modelinventory.Source("test") || len(snap.Models) != 1 {
		t.Fatalf("%+v", snap)
	}
}

type billingSession struct {
	minimalSession
	calls atomic.Int64
	keys  map[string]int
}

func (s *billingSession) Resolve(context.Context, *string) (backendplugin.ResolvedProfile, error) {
	return backendplugin.ResolvedProfile{
		Capabilities:            backendplugin.CapabilitySummary{Streaming: true},
		SupportsFinalizeBilling: true,
	}, nil
}

func (s *billingSession) FinalizeBilling(_ context.Context, req backendplugin.FinalizeBillingRequest) (backendplugin.FinalizeBillingResponse, error) {
	s.calls.Add(1)
	if s.keys == nil {
		s.keys = map[string]int{}
	}
	s.keys[req.IdempotencyKey]++
	n := int64(1)
	return backendplugin.FinalizeBillingResponse{
		Usage: backendplugin.UsageEvidence{
			InputTokens: &n,
			Presence:    backendplugin.UsagePresence{InputTokens: true},
		},
	}, nil
}

func TestFinalizeBilling_IdempotentKeyForwarded(t *testing.T) {
	t.Parallel()
	sess := &billingSession{}
	profile, _ := sess.Resolve(context.Background(), nil)
	br := adapter.Build(sess, profile, adapter.Options{InstanceID: "bill"})
	if br.Backend.FinalizeBilling == nil {
		t.Fatal("expected finalize")
	}
	_, err := br.Backend.FinalizeBilling(context.Background(), execbackend.BillingFinalizationInput{
		ALegID: "a", BLegID: "b", Model: "m", TraceID: "idem-1", Reason: "done",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = br.Backend.FinalizeBilling(context.Background(), execbackend.BillingFinalizationInput{
		ALegID: "a", BLegID: "b", Model: "m", TraceID: "idem-1", Reason: "done",
	})
	if err != nil {
		t.Fatal(err)
	}
	if sess.keys["finalize-billing:v1:idem-1:a:b"] != 2 {
		t.Fatalf("compound idempotency key not forwarded: %+v", sess.keys)
	}
}

func TestCapability_MaxOutputAndRoutePrefixes(t *testing.T) {
	t.Parallel()
	sess := &minimalSession{}
	profile := backendplugin.ResolvedProfile{
		Capabilities:     backendplugin.CapabilitySummary{Streaming: true},
		EnforceMaxOutput: true,
		RoutePrefixes:    []string{"from-profile"},
	}
	br := adapter.Build(sess, profile, adapter.Options{InstanceID: "cap"})
	if !br.Backend.EnforcesMaxOutputTokens {
		t.Fatal("max output enforcement missing")
	}
	if len(br.Backend.BackendPrefixes) != 1 || br.Backend.BackendPrefixes[0] != "from-profile" {
		t.Fatalf("%v", br.Backend.BackendPrefixes)
	}
	_ = aipapi.CapabilityStreaming
}
