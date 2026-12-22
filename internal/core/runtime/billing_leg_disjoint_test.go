package runtime

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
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

func disjointUsageMeasure(component string, direction sdkmetering.FlowDirection, coefficient string, scale uint8) sdkmetering.Measure {
	decimal := sdkmetering.Decimal{Coefficient: coefficient, Scale: scale}
	return sdkmetering.Measure{
		Key: sdkmetering.ComponentKey{
			Direction: direction, Component: component, Unit: sdkmetering.UnitToken,
			SchemaID: "test.usage.v2",
		},
		Value: &decimal, Quality: sdkmetering.QualityObserved,
	}
}

func disjointProviderObservation(revision uint64, mapping, source string, measures ...sdkmetering.Measure) sdkmetering.Observation {
	callID := usageevidence.BillingCallID("bc_0123456789abcdef0123456789abcdef")
	now := time.Unix(100, 0).UTC()
	return sdkmetering.Observation{
		Version:        sdkmetering.ObservationVersionV2,
		ID:             "obs-" + source + "-" + strconv.FormatUint(revision, 10),
		SourceEventKey: source, Revision: revision, StreamID: mapping, Sequence: revision,
		Origin: sdkmetering.OriginProvider, Acquisition: sdkmetering.AcquisitionProviderResponse,
		Authority: sdkmetering.AuthorityObservedClaim, Perspective: sdkmetering.PerspectiveOperator,
		Boundary: sdkmetering.BoundaryBackendEgress, Lifecycle: sdkmetering.LifecycleBackendAttempt,
		Subject: sdkmetering.SubjectRef{
			Kind: sdkmetering.SubjectBLeg, StoreID: "store-disjoint", ALegID: "a-leg-disjoint",
			BillingCallID: callID.String(), BLegID: "b-leg-disjoint", AttemptSeq: 1,
		},
		Correlation: sdkmetering.CorrelationV2{
			StoreID: "store-disjoint", BillingCallID: callID.String(),
			ALegID: "a-leg-disjoint", BLegID: "b-leg-disjoint", AttemptSeq: 1,
		},
		Semantics: sdkmetering.SemanticsDelta, ObservedAt: now, ReceivedAt: now,
		MappingRef: mapping, Measures: measures,
	}
}

func disjointOpenAIUsageMeasures(input, total string) []sdkmetering.Measure {
	return []sdkmetering.Measure{
		disjointUsageMeasure(sdkmetering.ComponentInputToken, sdkmetering.DirectionInput, input, 0),
		disjointUsageMeasure(sdkmetering.ComponentOutputToken, sdkmetering.DirectionOutput, "500", 0),
		disjointUsageMeasure(sdkmetering.ComponentCacheReadInputToken, sdkmetering.DirectionInput, "200", 0),
		disjointUsageMeasure(sdkmetering.ComponentCacheWriteInputToken, sdkmetering.DirectionInput, "100", 0),
		disjointUsageMeasure(sdkmetering.ComponentReasoningOutputToken, sdkmetering.DirectionOutput, "150", 0),
		disjointUsageMeasure(sdkmetering.ComponentTotalToken, sdkmetering.DirectionNone, total, 0),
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

func TestBillingLegRecord_DerivedLegUsageUsesCanonicalEconomicObservation(t *testing.T) {
	t.Parallel()
	// Decimal scale 1 is valid and canonicalizes to scale 0; the raw economic
	// observation must not overwrite the canonical observation used for LegUsage.
	observation := disjointProviderObservation(1, "gemini.generate.v2", "gemini-economic",
		disjointUsageMeasure(sdkmetering.ComponentInputToken, sdkmetering.DirectionInput, "1200", 1),
		disjointUsageMeasure(sdkmetering.ComponentCacheReadInputToken, sdkmetering.DirectionInput, "300", 1),
		disjointUsageMeasure(sdkmetering.ComponentOutputToken, sdkmetering.DirectionOutput, "550", 1),
		disjointUsageMeasure(sdkmetering.ComponentTotalToken, sdkmetering.DirectionNone, "1820", 1),
		disjointUsageMeasure("grounded_tool_token", sdkmetering.DirectionInput, "70", 1),
	)
	draft := disjointTestDraft(aipapi.Event{}, nil)
	draft.economicObservations = []execbackend.EconomicEvidence{{Observation: observation}}
	record := billingLegRecord(draft)
	if len(record.Observations) != 1 {
		t.Fatalf("record observations = %d, want 1", len(record.Observations))
	}
	lu := record.LegUsage
	if lu == nil || lu.Source != usageevidence.LegUsageSourceProvider || lu.ConflictReason != "" {
		t.Fatalf("LegUsage = %+v, want clean provider from canonical observation", lu)
	}
	if lu.Family != "gemini.generate.v2" {
		t.Fatalf("LegUsage family = %q, want gemini.generate.v2", lu.Family)
	}
	if lu.InputUncached != (usageevidence.Quantity{Value: 90, Present: true}) ||
		lu.CacheRead != (usageevidence.Quantity{Value: 30, Present: true}) ||
		lu.OutputVisible != (usageevidence.Quantity{Value: 55, Present: true}) ||
		lu.ToolTokens != (usageevidence.Quantity{Value: 7, Present: true}) ||
		lu.TotalTokens != (usageevidence.Quantity{Value: 182, Present: true}) {
		t.Fatalf("LegUsage quantities = %+v, want 90/30/55/7/182", lu)
	}
	if _, err := record.Seal(); err != nil {
		t.Fatalf("record with canonical economic observation must seal: %v", err)
	}
}

func TestBillingLegRecord_RejectedEconomicObservationDoesNotDriveLegUsage(t *testing.T) {
	t.Parallel()
	observation := disjointProviderObservation(1, "openai.chat.v2", "invalid-economic",
		disjointOpenAIUsageMeasures("1000", "1500")...)
	observation.Version = 0
	draft := disjointTestDraft(aipapi.Event{}, nil)
	draft.economicObservations = []execbackend.EconomicEvidence{{Observation: observation}}
	record := billingLegRecord(draft)
	if len(record.Observations) != 0 {
		t.Fatalf("record observations = %d, want 0 for rejected economic observation", len(record.Observations))
	}
	if record.LegUsage == nil || record.LegUsage.Source != usageevidence.LegUsageSourceUnavailable {
		t.Fatalf("LegUsage = %+v, want unavailable from rejected economic observation", record.LegUsage)
	}
}

func TestBillingLegRecord_RejectedLocalObservationDoesNotDriveLegUsage(t *testing.T) {
	t.Parallel()
	local := disjointTestLocalObservations(321, 45)
	for i := range local {
		local[i].Version = 0
	}
	record := billingLegRecord(disjointTestDraft(aipapi.Event{}, local))
	if len(record.Observations) != 0 {
		t.Fatalf("record observations = %d, want 0 for rejected local observations", len(record.Observations))
	}
	if record.LegUsage == nil || record.LegUsage.Source != usageevidence.LegUsageSourceUnavailable {
		t.Fatalf("LegUsage = %+v, want unavailable from rejected local observations", record.LegUsage)
	}
}

func TestBillingLegRecord_DerivesLegUsageFromOverflowedCanonicalEconomicObservation(t *testing.T) {
	t.Parallel()
	draft := disjointTestDraft(aipapi.Event{}, nil)
	economic := make([]execbackend.EconomicEvidence, 0, usageevidence.MaxCallLegEvidenceObservations+1)
	for revision := uint64(1); revision <= uint64(usageevidence.MaxCallLegEvidenceObservations)+1; revision++ {
		input := int64(1000) + int64(revision)
		observation := disjointProviderObservation(revision, "openai.chat.v2", "overflow-economic",
			disjointOpenAIUsageMeasures(strconv.FormatInt(input, 10), strconv.FormatInt(input+500, 10))...)
		economic = append(economic, execbackend.EconomicEvidence{Observation: observation})
	}
	draft.economicObservations = economic
	record := billingLegRecord(draft)
	if len(record.Observations) > usageevidence.MaxCallLegEvidenceObservations {
		t.Fatalf("record observations = %d, exceeds envelope cap %d", len(record.Observations), usageevidence.MaxCallLegEvidenceObservations)
	}
	lu := record.LegUsage
	if lu == nil || lu.Source != usageevidence.LegUsageSourceProvider || lu.ConflictReason != "" {
		t.Fatalf("LegUsage = %+v, want clean provider from overflowed evidence", lu)
	}
	latestInput := int64(1000) + int64(usageevidence.MaxCallLegEvidenceObservations) + 1
	if lu.InputUncached != (usageevidence.Quantity{Value: latestInput - 300, Present: true}) ||
		lu.TotalTokens != (usageevidence.Quantity{Value: latestInput + 500, Present: true}) {
		t.Fatalf("LegUsage = %+v, want latest input %d uncached %d total %d", lu, latestInput, latestInput-300, latestInput+500)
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

// Finding 2 (post-#3338 batch review): overflowed canonical observations
// must keep replay/conflict identity tracking. A conflicting duplicate in
// the overflow tail is a conflict (first payload wins, as under the cap);
// an exact replay in the tail is not a second drop.
func TestAppendCanonicalObservationsOverflowReplayAndConflict(t *testing.T) {
	t.Parallel()
	variant := func(id, key, coefficient string) sdkmetering.Observation {
		obs := EconomicObservation(id)
		obs.SourceEventKey = key
		obs.StreamID = "stream-" + key
		obs.Measures[0].Value = &sdkmetering.Decimal{Coefficient: coefficient, Scale: 0}
		return obs
	}
	filler := EconomicObservation("obs-overflow-filler")

	t.Run("conflicting duplicate beyond cap", func(t *testing.T) {
		t.Parallel()
		collector := newLegObservationCollector(nil)
		first := variant("obs-overflow-dup", "dup-source", "2")
		second := variant("obs-overflow-dup", "dup-source", "5")
		collector.addObservations([]sdkmetering.Observation{filler, first, second})
		if len(collector.conflicts) != 1 {
			t.Fatalf("conflicts = %d, want 1 (%+v)", len(collector.conflicts), collector.conflicts)
		}
		_, _, dropped := collector.envelope(len(collector.entries), 1, 1)
		if dropped != 1 {
			t.Fatalf("dropped=%d, want 1", dropped)
		}
		full := collector.observations()
		if len(full) != 2 || full[1].Measures[0].Value.Coefficient != "2" {
			t.Fatalf("full evidence = %d entries, first-seen payload = %q, want 2/first-seen \"2\"", len(full), full[len(full)-1].Measures[0].Value.Coefficient)
		}
	})
	t.Run("exact replay beyond cap", func(t *testing.T) {
		t.Parallel()
		collector := newLegObservationCollector(nil)
		collector.addObservations([]sdkmetering.Observation{filler, variant("obs-overflow-replay", "replay-source", "2"), variant("obs-overflow-replay", "replay-source", "2")})
		if len(collector.conflicts) != 0 {
			t.Fatalf("conflicts = %d, want 0", len(collector.conflicts))
		}
		_, _, dropped := collector.envelope(len(collector.entries), 1, 1)
		if dropped != 1 || len(collector.observations()) != 2 {
			t.Fatalf("dropped=%d full=%d, want 1/2 for one replayed identity", dropped, len(collector.observations()))
		}
	})
}

func TestAppendCanonicalEconomicObservationsOverflowReplayAndConflict(t *testing.T) {
	t.Parallel()
	variant := func(id, key, coefficient string) execbackend.EconomicEvidence {
		obs := EconomicObservation(id)
		obs.SourceEventKey = key
		obs.StreamID = "stream-" + key
		obs.Measures[0].Value = &sdkmetering.Decimal{Coefficient: coefficient, Scale: 0}
		return execbackend.EconomicEvidence{Observation: obs}
	}
	filler := EconomicObservation("obs-overflow-eco-filler")

	t.Run("conflicting duplicate beyond cap", func(t *testing.T) {
		t.Parallel()
		collector := newLegObservationCollector(nil)
		collector.addEconomicEvidence([]execbackend.EconomicEvidence{
			{Observation: filler},
			variant("obs-overflow-eco-dup", "eco-dup-source", "2"),
			variant("obs-overflow-eco-dup", "eco-dup-source", "5"),
		})
		if len(collector.conflicts) != 1 {
			t.Fatalf("conflicts = %d, want 1 (%+v)", len(collector.conflicts), collector.conflicts)
		}
		_, dispositions, dropped := collector.envelope(len(collector.entries), 1, 1)
		if dropped != 1 || len(dispositions) != 1 || dispositions[0].ObservationIdentity != filler.IdentityKey() {
			t.Fatalf("dropped=%d dispositions=%+v, want 1/only retained filler disposition", dropped, dispositions)
		}
		full := collector.observations()
		if len(full) != 2 || full[1].Measures[0].Value.Coefficient != "2" {
			t.Fatalf("full evidence = %d entries, first-seen payload = %q, want 2/first-seen \"2\"", len(full), full[len(full)-1].Measures[0].Value.Coefficient)
		}
	})
	t.Run("exact replay beyond cap", func(t *testing.T) {
		t.Parallel()
		collector := newLegObservationCollector(nil)
		collector.addEconomicEvidence([]execbackend.EconomicEvidence{
			{Observation: filler},
			variant("obs-overflow-eco-replay", "eco-replay-source", "2"),
			variant("obs-overflow-eco-replay", "eco-replay-source", "2"),
		})
		if len(collector.conflicts) != 0 {
			t.Fatalf("conflicts = %d, want 0", len(collector.conflicts))
		}
		_, dispositions, dropped := collector.envelope(len(collector.entries), 1, 1)
		if dropped != 1 || len(dispositions) != 1 || len(collector.observations()) != 2 {
			t.Fatalf("dropped=%d dispositions=%d full=%d, want 1/1/2 for one replayed identity", dropped, len(dispositions), len(collector.observations()))
		}
	})
}

// Finding 2: the V1-lifted observations truncated by the local reserve
// (observations[nonLocalLimit:]) must still feed LegUsage derivation.
func TestBillingLegRecord_LegUsageUsesV1TailBeyondLocalReserve(t *testing.T) {
	t.Parallel()
	draft := disjointTestDraft(aipapi.Event{}, disjointTestLocalObservations(321, 45))
	for i := 1; i <= usageevidence.MaxCallLegEvidenceObservations; i++ {
		input, total := 1000, 1500
		if i == usageevidence.MaxCallLegEvidenceObservations {
			input, total = 2000, 2500
		}
		ev := aipapi.Event{
			Kind:        aipapi.EventUsageDelta,
			InputTokens: input, OutputTokens: 500, CacheReadTokens: 200,
			CacheWriteTokens: 100, ReasoningTokens: 150, TotalTokens: total,
			UsagePresence: aipapi.UsagePresence{
				InputTokens: true, OutputTokens: true, CacheReadTokens: true,
				CacheWriteTokens: true, ReasoningTokens: true, TotalTokens: true,
			},
			Accounting: aipapi.UsageAccountingMetadata{
				Plane:  aipapi.UsagePlaneProviderBillable,
				Source: aipapi.UsageSourceProviderReported, Authority: aipapi.UsageAuthorityAuthoritative,
				DedupeKey: "v1-tail-" + strconv.Itoa(i),
			},
		}
		draft.evidenceEvents = append(draft.evidenceEvents, capturedBillingEvidence{event: ev, role: billingEvidenceRoleStream})
	}
	record := billingLegRecord(draft)
	if len(record.Observations) > usageevidence.MaxCallLegEvidenceObservations {
		t.Fatalf("record observations = %d, exceeds envelope cap", len(record.Observations))
	}
	lu := record.LegUsage
	if lu == nil || lu.Source != usageevidence.LegUsageSourceProvider || lu.ConflictReason != "" {
		t.Fatalf("LegUsage = %+v, want clean provider", lu)
	}
	// The final V1 observation (input 2000) sits beyond nonLocalLimit: the
	// local reserve keeps it out of the envelope but not out of derivation.
	if lu.InputUncached != (usageevidence.Quantity{Value: 1700, Present: true}) ||
		lu.TotalTokens != (usageevidence.Quantity{Value: 2500, Present: true}) {
		t.Fatalf("LegUsage = %+v, want input uncached 1700 total 2500 from V1 tail", lu)
	}
}

// Finding 2: the independent-leg fallback must derive LegUsage from
// overflowed local observations too, not only the retained envelope.
func TestAppendIndependentTerminalLeg_LegUsageUsesOverflowedLocalObservation(t *testing.T) {
	t.Parallel()
	capture := &abortJoinCapture{}
	ex := TestExecutor()
	wireAbortBilling(ex, capture)
	callID, err := usageevidence.ParseBillingCallID("bc_0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	state := &billingCallState{callID: callID}
	started := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	bleg := b2bua.BLegRecord{BLegID: "b-leg-disjoint", ALegID: "a-leg-disjoint", Seq: 1}
	base := disjointTestLocalObservations(1, 0)[0]
	locals := make([]sdkmetering.Observation, 0, usageevidence.MaxCallLegEvidenceObservations+1)
	for seq := uint64(1); seq <= uint64(usageevidence.MaxCallLegEvidenceObservations)+1; seq++ {
		obs := base.Clone()
		obs.ID = "local-overflow-" + strconv.FormatUint(seq, 10)
		obs.SourceEventKey = "local-overflow-" + strconv.FormatUint(seq, 10)
		obs.Sequence = seq
		obs.Revision = seq
		for i := range obs.Measures {
			if obs.Measures[i].Key.Component == sdkmetering.ComponentTextToken {
				obs.Measures[i].Value = &sdkmetering.Decimal{Coefficient: strconv.FormatInt(1000+int64(seq), 10), Scale: 0}
			}
		}
		locals = append(locals, obs)
	}
	ex.appendIndependentTerminalLegWithObservations(context.Background(), state, "a-leg-disjoint", bleg,
		routing.Primary{Backend: "backend", Model: "model"}, started, started.Add(time.Second),
		usageevidence.LegOutcomeFailed, locals)
	_, legs := capture.snapshot()
	if len(legs) != 1 {
		t.Fatalf("captured legs = %d, want 1", len(legs))
	}
	leg := legs[0]
	if len(leg.Observations) > usageevidence.MaxCallLegEvidenceObservations {
		t.Fatalf("leg observations = %d, exceeds envelope cap", len(leg.Observations))
	}
	want := int64(1000) + int64(usageevidence.MaxCallLegEvidenceObservations) + 1
	if leg.LegUsage == nil || leg.LegUsage.Source != usageevidence.LegUsageSourceEstimated ||
		leg.LegUsage.InputUncached != (usageevidence.Quantity{Value: want, Present: true}) {
		t.Fatalf("LegUsage = %+v, want estimated input %d from overflowed local observation", leg.LegUsage, want)
	}
}

// Finding 6 (runtime half): exclusion flags must come from a
// provider-sourced V1 event, not an arbitrary local-estimator finalize
// event that merely carries usage presence.
func TestBillingLegRecord_ProviderStreamExclusionFlagsGovernV2Observation(t *testing.T) {
	t.Parallel()
	stream := aipapi.Event{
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
			InputTokensExcludeCacheRead: true, InputTokensExcludeCacheWrite: true,
		},
	}
	localFinalize := aipapi.Event{
		Kind: aipapi.EventUsageDelta, InputTokens: 321,
		UsagePresence: aipapi.UsagePresence{InputTokens: true},
		Accounting: aipapi.UsageAccountingMetadata{
			Plane:  aipapi.UsagePlaneProviderBillable,
			Source: aipapi.UsageSourceLocalEstimator, Authority: aipapi.UsageAuthorityEstimated,
		},
	}
	draft := disjointTestDraft(stream, nil)
	draft.finalize = localFinalize
	draft.economicObservations = []execbackend.EconomicEvidence{{Observation: disjointProviderObservation(1, "custom.chat.v2", "flags-economic",
		disjointUsageMeasure(sdkmetering.ComponentInputToken, sdkmetering.DirectionInput, "800", 0),
		disjointUsageMeasure(sdkmetering.ComponentOutputToken, sdkmetering.DirectionOutput, "500", 0),
		disjointUsageMeasure(sdkmetering.ComponentCacheReadInputToken, sdkmetering.DirectionInput, "200", 0),
		disjointUsageMeasure(sdkmetering.ComponentCacheWriteInputToken, sdkmetering.DirectionInput, "100", 0),
		disjointUsageMeasure(sdkmetering.ComponentReasoningOutputToken, sdkmetering.DirectionOutput, "150", 0),
		disjointUsageMeasure(sdkmetering.ComponentTotalToken, sdkmetering.DirectionNone, "1300", 0),
	)}}
	record := billingLegRecord(draft)
	lu := record.LegUsage
	if lu == nil || lu.Source != usageevidence.LegUsageSourceProvider || lu.ConflictReason != "" {
		t.Fatalf("LegUsage = %+v, want clean provider", lu)
	}
	// Exclusive flags from the provider stream: input stays uncached and
	// the disjoint sum 800+200+100+350+150=1600 is the total. Inclusive
	// (local finalize) flags would wrongly subtract to 500/1300.
	if lu.InputUncached != (usageevidence.Quantity{Value: 800, Present: true}) ||
		lu.TotalTokens != (usageevidence.Quantity{Value: 1600, Present: true}) {
		t.Fatalf("LegUsage = %+v, want exclusive 800/1600", lu)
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

// Regression: exclusion declarations belong to the provider event that
// supplies the input quantity. An output-only provider finalizer must not
// detach the input producer's exclusive flags.
func TestBillingLegRecord_ProviderOutputOnlyFinalizeKeepsInputExclusionFlags(t *testing.T) {
	t.Parallel()
	stream := aipapi.Event{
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
			InputTokensExcludeCacheRead: true, InputTokensExcludeCacheWrite: true,
		},
	}
	finalize := aipapi.Event{
		Kind: aipapi.EventUsageDelta, OutputTokens: 500,
		UsagePresence: aipapi.UsagePresence{OutputTokens: true},
		Accounting: aipapi.UsageAccountingMetadata{
			Plane:  aipapi.UsagePlaneProviderBillable,
			Source: aipapi.UsageSourceProviderReported, Authority: aipapi.UsageAuthorityAuthoritative,
		},
	}
	draft := disjointTestDraft(stream, nil)
	draft.finalize = finalize
	draft.economicObservations = []execbackend.EconomicEvidence{{Observation: disjointProviderObservation(1, "custom.chat.v2", "finalize-flags-economic",
		disjointUsageMeasure(sdkmetering.ComponentInputToken, sdkmetering.DirectionInput, "800", 0),
		disjointUsageMeasure(sdkmetering.ComponentOutputToken, sdkmetering.DirectionOutput, "500", 0),
		disjointUsageMeasure(sdkmetering.ComponentCacheReadInputToken, sdkmetering.DirectionInput, "200", 0),
		disjointUsageMeasure(sdkmetering.ComponentCacheWriteInputToken, sdkmetering.DirectionInput, "100", 0),
		disjointUsageMeasure(sdkmetering.ComponentReasoningOutputToken, sdkmetering.DirectionOutput, "150", 0),
		disjointUsageMeasure(sdkmetering.ComponentTotalToken, sdkmetering.DirectionNone, "1300", 0),
	)}}
	record := billingLegRecord(draft)
	lu := record.LegUsage
	if lu == nil || lu.Source != usageevidence.LegUsageSourceProvider || lu.ConflictReason != "" {
		t.Fatalf("LegUsage = %+v, want clean provider", lu)
	}
	if lu.InputUncached != (usageevidence.Quantity{Value: 800, Present: true}) ||
		lu.TotalTokens != (usageevidence.Quantity{Value: 1600, Present: true}) {
		t.Fatalf("LegUsage = %+v, want exclusive input 800 total 1600", lu)
	}
}

// Regression: overflowed economic observations still carry a first-seen
// disposition for replay comparison. A differing coverage disposition on an
// identical payload must surface as a conflict even beyond the envelope cap.
func TestAppendCanonicalEconomicObservationsOverflowCoverageConflict(t *testing.T) {
	t.Parallel()
	collector := newLegObservationCollector(nil)
	filler := EconomicObservation("obs-overflow-coverage-filler")
	collector.addEconomicEvidence([]execbackend.EconomicEvidence{{Observation: filler}})
	observation := EconomicObservation("obs-overflow-coverage")
	observation.SourceEventKey = "overflow-coverage-source"
	observation.StreamID = "overflow-coverage-stream"
	complete := execbackend.EconomicEvidence{Observation: observation, Coverage: usageevidence.EconomicEvidenceCoverageComplete}
	partial := execbackend.EconomicEvidence{
		Observation: observation, Coverage: usageevidence.EconomicEvidenceCoveragePartial,
		CoverageReason: "legacy V1 token-only evidence",
	}
	collector.addEconomicEvidence([]execbackend.EconomicEvidence{complete, partial})
	_, dispositions, dropped := collector.envelope(len(collector.entries), 1, 1)
	if dropped != 1 || len(dispositions) != 1 || dispositions[0].ObservationIdentity != filler.IdentityKey() {
		t.Fatalf("dropped=%d dispositions=%+v, want 1/only retained filler disposition", dropped, dispositions)
	}
	if len(collector.conflicts) != 1 {
		t.Fatalf("conflicts = %d, want 1 (%+v)", len(collector.conflicts), collector.conflicts)
	}
	conflicts := collector.conflicts
	if conflicts[0].ExistingCoverage != usageevidence.EconomicEvidenceCoverageComplete ||
		conflicts[0].IncomingCoverage != usageevidence.EconomicEvidenceCoveragePartial ||
		conflicts[0].IncomingCoverageReason != "legacy V1 token-only evidence" {
		t.Fatalf("coverage conflict = %+v, want complete->partial disposition change", conflicts[0])
	}
}

// Regression: the independent terminal path derives LegUsage from overflowed
// local observations, so the record envelope must carry the reserved loss
// disposition for the observations it withheld.
func TestAppendIndependentTerminalLeg_RecordsOverflowEnvelopeLoss(t *testing.T) {
	t.Parallel()
	capture := &abortJoinCapture{}
	ex := TestExecutor()
	wireAbortBilling(ex, capture)
	callID, err := usageevidence.ParseBillingCallID("bc_0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	state := &billingCallState{callID: callID}
	started := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	bleg := b2bua.BLegRecord{BLegID: "b-leg-disjoint", ALegID: "a-leg-disjoint", Seq: 1}
	base := disjointTestLocalObservations(1, 0)[0]
	locals := make([]sdkmetering.Observation, 0, usageevidence.MaxCallLegEvidenceObservations+1)
	for seq := uint64(1); seq <= uint64(usageevidence.MaxCallLegEvidenceObservations)+1; seq++ {
		obs := base.Clone()
		obs.ID = "local-overflow-" + strconv.FormatUint(seq, 10)
		obs.SourceEventKey = "local-overflow-" + strconv.FormatUint(seq, 10)
		obs.Sequence = seq
		obs.Revision = seq
		locals = append(locals, obs)
	}
	ex.appendIndependentTerminalLegWithObservations(context.Background(), state, "a-leg-disjoint", bleg,
		routing.Primary{Backend: "backend", Model: "model"}, started, started.Add(time.Second),
		usageevidence.LegOutcomeFailed, locals)
	_, legs := capture.snapshot()
	if len(legs) != 1 {
		t.Fatalf("captured legs = %d, want 1", len(legs))
	}
	leg := legs[0]
	if len(leg.Observations) > usageevidence.MaxCallLegEvidenceObservations {
		t.Fatalf("leg observations = %d, exceeds envelope cap", len(leg.Observations))
	}
	if !f4bHasEnvelopeLossMarker(leg) {
		t.Fatalf("overflowed independent terminal leg lacks envelope loss marker: %+v", leg.EvidenceConflicts)
	}
}

// Regression: an overflowed V1-provider observation must still participate in
// canonical replay/conflict identity tracking against a later economic
// observation. Cutting the V1 tail before canonicalization loses the conflict.
func TestBillingLegRecord_OverflowV1DuplicateConflictsWithEconomicObservation(t *testing.T) {
	t.Parallel()
	draft := disjointTestDraft(aipapi.Event{}, nil)
	for i := 1; i <= usageevidence.MaxCallLegEvidenceObservations+1; i++ {
		key := "v1-overflow-" + strconv.Itoa(i)
		plane := aipapi.UsagePlaneProviderBillable
		if i == usageevidence.MaxCallLegEvidenceObservations+1 {
			key = "overflow-dup-source"
			// ProxyBillable keeps directEvidenceCoveredByEconomicObservation
			// from removing the V1 source when the economic duplicate exists.
			plane = aipapi.UsagePlaneProxyBillable
		}
		ev := aipapi.Event{
			Kind:        aipapi.EventUsageDelta,
			InputTokens: 1000, OutputTokens: 500, CacheReadTokens: 200,
			CacheWriteTokens: 100, ReasoningTokens: 150, TotalTokens: 1500,
			UsagePresence: aipapi.UsagePresence{
				InputTokens: true, OutputTokens: true, CacheReadTokens: true,
				CacheWriteTokens: true, ReasoningTokens: true, TotalTokens: true,
			},
			Accounting: aipapi.UsageAccountingMetadata{
				Plane: plane, Source: aipapi.UsageSourceProviderReported, Authority: aipapi.UsageAuthorityAuthoritative,
				DedupeKey: key,
			},
		}
		draft.evidenceEvents = append(draft.evidenceEvents, capturedBillingEvidence{event: ev, role: billingEvidenceRoleStream})
	}
	lastEvent := draft.evidenceEvents[len(draft.evidenceEvents)-1].event
	v1Obs, ok := billingObservationFromEvent(draft, billingObservationInput{
		event: lastEvent, role: billingEvidenceRoleStream, sequence: uint64(len(draft.evidenceEvents)),
	})
	if !ok {
		t.Fatal("fixture V1 observation was rejected")
	}
	economic := v1Obs.Clone()
	economic.Measures[0].Value = &sdkmetering.Decimal{Coefficient: "9999", Scale: 0}
	draft.economicObservations = []execbackend.EconomicEvidence{{
		Observation: economic, Coverage: usageevidence.EconomicEvidenceCoverageComplete,
	}}

	record := billingLegRecord(draft)
	identity := v1Obs.IdentityKey()
	found := false
	for _, conflict := range record.EvidenceConflicts {
		if conflict.Identity == identity && conflict.ExistingHash != conflict.IncomingHash {
			found = true
		}
	}
	if !found {
		t.Fatalf("overflow V1 duplicate conflict not surfaced: identity=%q conflicts=%+v", identity, record.EvidenceConflicts)
	}
}
