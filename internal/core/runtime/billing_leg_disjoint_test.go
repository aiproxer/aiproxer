package runtime

import (
	"testing"
	"time"

	coremetering "github.com/aiproxer/aiproxer/internal/core/metering"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkmetering "github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	sdkterminal "github.com/aiproxer/aiproxer/pkg/aipsdk/terminal"
)

func disjointTestLocalObservations(inputTokens, outputTokens int64) []sdkmetering.Observation {
	snapshot := coremetering.BoundarySnapshot{
		Input: coremetering.PreparedInputSnapshot{
			Prepared: true, Attempted: true, AdapterProvided: true,
			TextTokens: inputTokens, TextTokensPresent: true, TextTokensEstimated: true,
		},
		ProviderOutput: coremetering.OutputSnapshot{
			TextTokens: outputTokens, TextTokensPresent: true, TextTokensEstimated: true,
		},
	}
	return snapshot.Observations(coremetering.ObservationIdentity{
		StoreID: "store-disjoint", BillingCallID: "bc_0123456789abcdef0123456789abcdef",
		BLegID: "b-leg-disjoint", AttemptSeq: 1,
		ObservedAt: time.Unix(100, 0).UTC(), ReceivedAt: time.Unix(100, 0).UTC(),
	})
}

func disjointTestDraft(stream aipapi.Event, local []sdkmetering.Observation) billingLegDraft {
	return billingLegDraft{
		callID:    usageevidence.BillingCallID("bc_0123456789abcdef0123456789abcdef"),
		aLegID:    "a-leg-disjoint",
		storeID:   "store-disjoint",
		bLegID:    "b-leg-disjoint",
		seq:       1,
		primary:   routing.Primary{Backend: "backend-disjoint", Model: "model-disjoint"},
		startedAt: time.Unix(100, 0).UTC(), finishedAt: time.Unix(101, 0).UTC(),
		command:           sdkterminal.CommandNormalFinish,
		surfaced:          usageevidence.SurfacedYes,
		finalize:          stream,
		stream:            stream,
		localObservations: local,
	}
}

func TestBillingLegRecord_DisjointUsageFromProviderEvent(t *testing.T) {
	t.Parallel()
	event := aipapi.Event{
		Kind:        aipapi.EventUsageDelta,
		InputTokens: 1000, OutputTokens: 500, CacheReadTokens: 200,
		CacheWriteTokens: 100, ReasoningTokens: 150, TotalTokens: 1500,
		UsagePresence: aipapi.UsagePresence{
			InputTokens: true, OutputTokens: true, CacheReadTokens: true,
			CacheWriteTokens: true, ReasoningTokens: true, TotalTokens: true,
		},
		Accounting: aipapi.UsageAccountingMetadata{
			Plane:  aipapi.UsagePlaneProviderBillable,
			Source: aipapi.UsageSourceProviderReported, Authority: aipapi.UsageAuthorityAuthoritative,
			DedupeKey: "openai.chat:stream",
		},
	}
	record := billingLegRecord(disjointTestDraft(event, disjointTestLocalObservations(999, 888)))
	if record.LegUsage == nil {
		t.Fatal("record carries no LegUsage")
	}
	lu := record.LegUsage
	if lu.Source != usageevidence.LegUsageSourceProvider {
		t.Fatalf("LegUsage source = %q (%+v), want provider", lu.Source, lu)
	}
	if lu.InputUncached.Value != 700 || !lu.InputUncached.Present {
		t.Fatalf("InputUncached = %+v, want 700 present", lu.InputUncached)
	}
	if lu.OutputVisible.Value != 350 || lu.TotalTokens.Value != 1500 {
		t.Fatalf("OutputVisible=%+v Total=%+v, want 350/1500", lu.OutputVisible, lu.TotalTokens)
	}
	if _, err := record.Seal(); err != nil {
		t.Fatalf("record with disjoint usage must seal: %v", err)
	}
}

func TestBillingLegRecord_DisjointUsageEstimatedOnDisconnect(t *testing.T) {
	t.Parallel()
	// No provider usage event survives the disconnect: the local boundary
	// estimates ride the leg and the output count is an honest zero because
	// no token reached the client.
	record := billingLegRecord(disjointTestDraft(aipapi.Event{}, disjointTestLocalObservations(321, 0)))
	if record.LegUsage == nil {
		t.Fatal("record carries no LegUsage")
	}
	lu := record.LegUsage
	if lu.Source != usageevidence.LegUsageSourceEstimated {
		t.Fatalf("LegUsage source = %q (%+v), want estimated", lu.Source, lu)
	}
	if lu.InputUncached.Value != 321 || !lu.InputUncached.Present {
		t.Fatalf("InputUncached = %+v, want estimated 321 present", lu.InputUncached)
	}
	if lu.OutputVisible.Value != 0 || !lu.OutputVisible.Present {
		t.Fatalf("OutputVisible = %+v, want present zero", lu.OutputVisible)
	}
	if lu.CacheRead.Present || lu.Reasoning.Present {
		t.Fatalf("cache/reasoning must stay unavailable under estimated: %+v", lu)
	}
	if _, err := record.Seal(); err != nil {
		t.Fatalf("estimated record must seal: %v", err)
	}
}

func TestBillingLegRecord_DisjointUsageExclusiveFlags(t *testing.T) {
	t.Parallel()
	event := aipapi.Event{
		Kind:        aipapi.EventUsageDelta,
		InputTokens: 800, OutputTokens: 500, CacheReadTokens: 200,
		CacheWriteTokens: 100, ReasoningTokens: 150, TotalTokens: 1300,
		UsagePresence: aipapi.UsagePresence{
			InputTokens: true, OutputTokens: true, CacheReadTokens: true,
			CacheWriteTokens: true, ReasoningTokens: true, TotalTokens: true,
		},
		Accounting: aipapi.UsageAccountingMetadata{
			Plane:  aipapi.UsagePlaneProviderBillable,
			Source: aipapi.UsageSourceProviderReported, Authority: aipapi.UsageAuthorityAuthoritative,
			DedupeKey:                   "anthropic.messages:stream",
			InputTokensExcludeCacheRead: true, InputTokensExcludeCacheWrite: true,
		},
	}
	record := billingLegRecord(disjointTestDraft(event, nil))
	lu := record.LegUsage
	if lu == nil || lu.Source != usageevidence.LegUsageSourceProvider {
		t.Fatalf("LegUsage = %+v, want provider", lu)
	}
	if lu.InputUncached.Value != 800 {
		t.Fatalf("InputUncached = %+v, want exclusive 800", lu.InputUncached)
	}
	if lu.TotalTokens.Value != 1600 || !lu.TotalTokens.Present {
		t.Fatalf("TotalTokens = %+v, want disjoint sum 1600", lu.TotalTokens)
	}
}

// Phase 6 (#3216): the runtime freezes its surfaced classification into the
// customer-charge carrier at record construction.
func TestBillingLegRecord_FreezesCustomerChargeCarrier(t *testing.T) {
	t.Parallel()
	stream := aipapi.Event{Kind: aipapi.EventUsageDelta}

	surfaced := billingLegRecord(disjointTestDraft(stream, nil))
	if surfaced.CustomerChargeApplies == nil || !*surfaced.CustomerChargeApplies {
		t.Fatalf("surfaced leg carrier = %v, want explicit true", surfaced.CustomerChargeApplies)
	}

	draft := disjointTestDraft(stream, nil)
	draft.surfaced = usageevidence.SurfacedNo
	draft.command = sdkterminal.CommandParallelLoser
	loser := billingLegRecord(draft)
	if loser.CustomerChargeApplies == nil || *loser.CustomerChargeApplies {
		t.Fatalf("loser leg carrier = %v, want explicit false", loser.CustomerChargeApplies)
	}
}
