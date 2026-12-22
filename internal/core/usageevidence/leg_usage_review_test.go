package usageevidence

import (
	"fmt"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

func legDecimalMeasure(component string, direction metering.FlowDirection, coefficient string, scale uint8, dims ...metering.Dimension) metering.Measure {
	return metering.Measure{
		Key: metering.ComponentKey{
			Direction: direction, Component: component, Unit: metering.UnitToken,
			SchemaID: "test.schema.v1", Dimensions: dims,
		},
		Value:   &metering.Decimal{Coefficient: coefficient, Scale: scale},
		Quality: metering.QualityObserved,
	}
}

func TestDeriveLegUsage_ProviderObservationSupersedesNonProviderV1Evidence(t *testing.T) {
	t.Parallel()
	ev := FinalBillingEvidence{
		InputTokens: legQ(999, true),
		Source:      EvidenceSourceLocalEstimator,
		Authority:   EvidenceAuthorityEstimated,
	}
	obs := legProviderObs("openai.chat.v2", 2,
		legMeasure(metering.ComponentInputToken, metering.DirectionInput, 1000),
		legMeasure(metering.ComponentOutputToken, metering.DirectionOutput, 500),
		legMeasure(metering.ComponentCacheReadInputToken, metering.DirectionInput, 200),
		legMeasure(metering.ComponentCacheWriteInputToken, metering.DirectionInput, 100),
		legMeasure(metering.ComponentReasoningOutputToken, metering.DirectionOutput, 150),
		legMeasure(metering.ComponentTotalToken, metering.DirectionNone, 1500),
	)
	lu := DeriveLegUsage(LegUsageInput{Evidence: ev, MappingRef: "openai.chat.v2", Observations: []metering.Observation{obs}})
	if lu.Source != LegUsageSourceProvider {
		t.Fatalf("source = %q (%+v), want provider", lu.Source, lu)
	}
	wantQ(t, "InputUncached", lu.InputUncached, 700, true)
	wantQ(t, "CacheRead", lu.CacheRead, 200, true)
	wantQ(t, "CacheWrite", lu.CacheWrite, 100, true)
	wantQ(t, "OutputVisible", lu.OutputVisible, 350, true)
	wantQ(t, "Reasoning", lu.Reasoning, 150, true)
	wantQ(t, "TotalTokens", lu.TotalTokens, 1500, true)
	if lu.InputSplitUnknown {
		t.Fatalf("InputSplitUnknown = true, want false (%+v)", lu)
	}
}

func TestDeriveLegUsage_V2NativeCacheWriteSuppliesMissingV1Counter(t *testing.T) {
	t.Parallel()
	ev := legEvidence(legQ(1000, true), legQ(500, true), legQ(200, true), Quantity{}, legQ(150, true), legQ(1500, true))
	obs := legProviderObs("openai.chat.v2", 2,
		legMeasure(metering.ComponentCacheWriteInputToken, metering.DirectionInput, 100),
	)
	lu := DeriveLegUsage(LegUsageInput{Evidence: ev, MappingRef: "openai.chat.v2", Observations: []metering.Observation{obs}})
	if lu.Source != LegUsageSourceProvider {
		t.Fatalf("source = %q (%+v), want provider", lu.Source, lu)
	}
	wantQ(t, "InputUncached", lu.InputUncached, 700, true)
	wantQ(t, "CacheWrite", lu.CacheWrite, 100, true)
	wantQ(t, "TotalTokens", lu.TotalTokens, 1500, true)
	if lu.InputSplitUnknown {
		t.Fatalf("InputSplitUnknown = true, want false (%+v)", lu)
	}
}

func TestDeriveLegUsage_InclusiveCacheWriteOverPromptFailsClosed(t *testing.T) {
	t.Parallel()
	ev := legEvidence(legQ(100, true), legQ(50, true), Quantity{}, legQ(500, true), Quantity{}, legQ(150, true))
	lu := DeriveLegUsage(LegUsageInput{Evidence: ev, MappingRef: "openai.chat.v2"})
	if lu.Source == LegUsageSourceProvider || lu.ConflictReason != LegUsageConflictCacheOverSubset {
		t.Fatalf("leg usage = %+v, want fail closed with %q", lu, LegUsageConflictCacheOverSubset)
	}
}

func TestDeriveLegUsage_ProviderTotalBelowKnownInputFailsClosed(t *testing.T) {
	t.Parallel()
	t.Run("inclusive unknown split", func(t *testing.T) {
		t.Parallel()
		ev := legEvidence(legQ(1000, true), Quantity{}, legQ(200, true), Quantity{}, Quantity{}, legQ(500, true))
		lu := DeriveLegUsage(LegUsageInput{Evidence: ev, MappingRef: "openai.chat.v2"})
		if lu.Source == LegUsageSourceProvider || lu.ConflictReason != LegUsageConflictTotalMismatch {
			t.Fatalf("leg usage = %+v, want fail closed with %q", lu, LegUsageConflictTotalMismatch)
		}
	})
	t.Run("gemini without output", func(t *testing.T) {
		t.Parallel()
		ev := legEvidence(legQ(120, true), Quantity{}, legQ(30, true), Quantity{}, Quantity{}, legQ(100, true))
		lu := DeriveLegUsage(LegUsageInput{Evidence: ev, MappingRef: "gemini.generate.v2"})
		if lu.Source == LegUsageSourceProvider || lu.ConflictReason != LegUsageConflictTotalMismatch {
			t.Fatalf("leg usage = %+v, want fail closed with %q", lu, LegUsageConflictTotalMismatch)
		}
	})
}

func TestDeriveLegUsage_CompleteTTLWithoutGenericReconstructsTotal(t *testing.T) {
	t.Parallel()
	ev := legEvidence(legQ(800, true), legQ(500, true), legQ(200, true), Quantity{}, legQ(150, true), legQ(1300, true))
	obs := legProviderObs("anthropic.messages.v2", 7,
		legMeasure(metering.ComponentCacheWriteInputToken, metering.DirectionInput, 60, metering.Dimension{Name: "cache_lifetime", Value: "5m"}),
		legMeasure(metering.ComponentCacheWriteInputToken, metering.DirectionInput, 40, metering.Dimension{Name: "cache_lifetime", Value: "1h"}),
	)
	lu := DeriveLegUsage(LegUsageInput{Evidence: ev, MappingRef: "anthropic.messages.v2", Observations: []metering.Observation{obs}})
	if lu.Source != LegUsageSourceProvider || lu.ConflictReason != "" {
		t.Fatalf("leg usage = %+v, want clean provider", lu)
	}
	wantQ(t, "CacheWrite5m", lu.CacheWrite5m, 60, true)
	wantQ(t, "CacheWrite1h", lu.CacheWrite1h, 40, true)
	wantQ(t, "TotalTokens", lu.TotalTokens, 1600, true)
}

func TestDeriveLegUsage_ExclusiveFamiliesReconstructTotalWithoutCacheCounters(t *testing.T) {
	t.Parallel()
	ev := legEvidence(legQ(800, true), legQ(500, true), Quantity{}, Quantity{}, Quantity{}, legQ(1300, true))
	for _, mapping := range []string{"anthropic.messages.v2", "bedrock.converse.v2", "bedrock.batch.v2"} {
		t.Run(mapping, func(t *testing.T) {
			t.Parallel()
			lu := DeriveLegUsage(LegUsageInput{Evidence: ev, MappingRef: mapping})
			if lu.Source != LegUsageSourceProvider || lu.ConflictReason != "" {
				t.Fatalf("leg usage = %+v, want clean provider", lu)
			}
			wantQ(t, "InputUncached", lu.InputUncached, 800, true)
			wantQ(t, "OutputVisible", lu.OutputVisible, 500, true)
			wantQ(t, "TotalTokens", lu.TotalTokens, 1300, true)
		})
	}
}

func TestDeriveLegUsage_MalformedProviderExtrasFailClosed(t *testing.T) {
	t.Parallel()
	anthropic := legEvidence(legQ(800, true), legQ(500, true), legQ(200, true), legQ(100, true), legQ(150, true), legQ(1300, true))
	cached := func(m metering.Measure) LegUsageInput {
		return LegUsageInput{
			Evidence:     anthropic,
			MappingRef:   "anthropic.messages.v2",
			Observations: []metering.Observation{legProviderObs("anthropic.messages.v2", 7, m)},
		}
	}
	cases := map[string]struct {
		in     LegUsageInput
		reason string
	}{
		"negative ttl bucket": {
			in:     cached(legDecimalMeasure(metering.ComponentCacheWriteInputToken, metering.DirectionInput, "-60", 0, metering.Dimension{Name: "cache_lifetime", Value: "5m"})),
			reason: LegUsageConflictNegativeCounter,
		},
		"unknown ttl lifetime": {
			in:     cached(legDecimalMeasure(metering.ComponentCacheWriteInputToken, metering.DirectionInput, "60", 0, metering.Dimension{Name: "cache_lifetime", Value: "24h"})),
			reason: LegUsageConflictTTLBreakdown,
		},
		"non-integer ttl bucket": {
			in:     cached(legDecimalMeasure(metering.ComponentCacheWriteInputToken, metering.DirectionInput, "6", 1, metering.Dimension{Name: "cache_lifetime", Value: "5m"})),
			reason: LegUsageConflictMalformedMeasure,
		},
		"overflow ttl bucket": {
			in:     cached(legDecimalMeasure(metering.ComponentCacheWriteInputToken, metering.DirectionInput, "99999999999999999999", 0, metering.Dimension{Name: "cache_lifetime", Value: "5m"})),
			reason: LegUsageConflictCheckedSumOverflow,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lu := DeriveLegUsage(tc.in)
			if lu.Source == LegUsageSourceProvider || lu.ConflictReason != tc.reason {
				t.Fatalf("leg usage = %+v, want fail closed with %q", lu, tc.reason)
			}
		})
	}
}

func TestDeriveLegUsage_TooManyProviderToolKindsFailsClosed(t *testing.T) {
	t.Parallel()
	measures := make([]metering.Measure, 0, 65)
	for i := range 65 {
		measures = append(measures, legMeasure(metering.ComponentToolQuery, metering.DirectionNone, 1, metering.Dimension{Name: "tool", Value: fmt.Sprintf("tool_%d", i)}))
	}
	lu := DeriveLegUsage(LegUsageInput{
		Evidence:     legEvidence(legQ(800, true), legQ(500, true), legQ(200, true), legQ(100, true), legQ(150, true), legQ(1300, true)),
		MappingRef:   "anthropic.messages.v2",
		Observations: []metering.Observation{legProviderObs("anthropic.messages.v2", 7, measures...)},
	})
	if lu.Source == LegUsageSourceProvider || lu.ConflictReason != LegUsageConflictMalformedMeasure {
		t.Fatalf("leg usage = %+v, want fail closed with %q", lu, LegUsageConflictMalformedMeasure)
	}
}

func TestDeriveLegUsage_V2MalformedBaseCounterFailsClosed(t *testing.T) {
	t.Parallel()
	obs := legProviderObs("openai.chat.v2", 2,
		legDecimalMeasure(metering.ComponentInputToken, metering.DirectionInput, "99999999999999999999", 0),
	)
	lu := DeriveLegUsage(LegUsageInput{MappingRef: "openai.chat.v2", Observations: []metering.Observation{obs}})
	if lu.Source == LegUsageSourceProvider || lu.ConflictReason != LegUsageConflictCheckedSumOverflow {
		t.Fatalf("leg usage = %+v, want fail closed with %q", lu, LegUsageConflictCheckedSumOverflow)
	}
}

func TestDeriveLegUsage_LaterProviderSourceReplacesTTLPairAtomically(t *testing.T) {
	t.Parallel()
	first := legProviderObs("anthropic.messages.v2", 1,
		legMeasure(metering.ComponentCacheWriteInputToken, metering.DirectionInput, 60, metering.Dimension{Name: "cache_lifetime", Value: "5m"}),
		legMeasure(metering.ComponentCacheWriteInputToken, metering.DirectionInput, 40, metering.Dimension{Name: "cache_lifetime", Value: "1h"}),
	)
	first.ID, first.StreamID, first.SourceEventKey = "obs-first", "first", "first"
	second := legProviderObs("anthropic.messages.v2", 2,
		legMeasure(metering.ComponentCacheWriteInputToken, metering.DirectionInput, 100, metering.Dimension{Name: "cache_lifetime", Value: "5m"}),
	)
	second.ID, second.StreamID, second.SourceEventKey = "obs-second", "second", "second"
	lu := DeriveLegUsage(LegUsageInput{
		Evidence:     legEvidence(legQ(800, true), legQ(500, true), legQ(200, true), legQ(100, true), legQ(150, true), legQ(1300, true)),
		MappingRef:   "anthropic.messages.v2",
		Observations: []metering.Observation{first, second},
	})
	if lu.Source != LegUsageSourceProvider || lu.ConflictReason != "" {
		t.Fatalf("leg usage = %+v, want clean provider", lu)
	}
	wantQ(t, "CacheWrite", lu.CacheWrite, 0, false)
	wantQ(t, "CacheWrite5m", lu.CacheWrite5m, 100, true)
	wantQ(t, "CacheWrite1h", lu.CacheWrite1h, 0, false)
	wantQ(t, "TotalTokens", lu.TotalTokens, 1600, true)
}

func TestDeriveLegUsage_LocalEstimateIgnoresDimensionedTokensAndOlderRevision(t *testing.T) {
	t.Parallel()
	inputNew := legLocalObs(metering.BoundaryBackendEgress, func() *int64 { v := int64(100); return &v }())
	inputNew.Sequence, inputNew.Revision = 5, 2
	inputOld := legLocalObs(metering.BoundaryBackendEgress, func() *int64 { v := int64(200); return &v }())
	inputOld.Sequence, inputOld.Revision = 5, 1
	inputOld.ID, inputOld.SourceEventKey = "local-old", "local-old"
	output := legLocalObs(metering.BoundaryBackendIngress, func() *int64 { v := int64(50); return &v }())
	output.Sequence, output.Revision = 5, 1
	lu := DeriveLegUsage(LegUsageInput{Observations: []metering.Observation{inputNew, inputOld, output}})
	if lu.Source != LegUsageSourceEstimated {
		t.Fatalf("source = %q (%+v), want estimated", lu.Source, lu)
	}
	wantQ(t, "InputUncached", lu.InputUncached, 100, true)
	wantQ(t, "OutputVisible", lu.OutputVisible, 50, true)

	dimensioned := legLocalObs(metering.BoundaryBackendEgress, func() *int64 { v := int64(777); return &v }())
	dimensioned.Measures[0].Key.Dimensions = []metering.Dimension{{Name: "modality", Value: "text"}}
	lu = DeriveLegUsage(LegUsageInput{Observations: []metering.Observation{dimensioned}})
	if lu.Source != LegUsageSourceUnavailable {
		t.Fatalf("dimensioned local tokens yielded %+v, want unavailable", lu)
	}
}

func TestCallLegUsageRecord_SealOwnsLegUsageCarrier(t *testing.T) {
	t.Parallel()
	callID := mustBillingCallID(t)
	lu := &LegUsage{
		Source:        LegUsageSourceProvider,
		InputUncached: legQ(7, true),
		ToolCalls:     map[string]int64{"web_search": 2},
	}
	record := testCallLegUsageRecord(callID, "b-seal-owns-leg-usage")
	record.LegUsage = lu
	sealed, err := record.Seal()
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	lu.InputUncached.Value = 99
	lu.ToolCalls["web_search"] = 99
	if sealed.LegUsage.InputUncached.Value != 7 || sealed.LegUsage.ToolCalls["web_search"] != 2 {
		t.Fatalf("sealed record aliases caller LegUsage: %+v", sealed.LegUsage)
	}
	if err := validateSealedCallLegUsage(sealed); err != nil {
		t.Fatalf("sealed record fingerprint no longer matches after caller mutation: %v", err)
	}
}

func TestCallLegUsageRecord_SealAcceptsMalformedMeasureConflict(t *testing.T) {
	t.Parallel()
	callID := mustBillingCallID(t)
	record := testCallLegUsageRecord(callID, "b-seal-malformed-reason")
	record.LegUsage = &LegUsage{
		Source:         LegUsageSourceEstimated,
		ConflictReason: LegUsageConflictMalformedMeasure,
	}
	if _, err := record.Seal(); err != nil {
		t.Fatalf("Seal rejected bounded conflict reason %q: %v", LegUsageConflictMalformedMeasure, err)
	}
}

func TestDeriveLegUsage_EmptyProviderV1EvidenceFallsBackToLocalEstimate(t *testing.T) {
	t.Parallel()
	for _, mapping := range []string{"openai.chat.v2", "gemini.generate.v2"} {
		t.Run(mapping, func(t *testing.T) {
			t.Parallel()
			lu := DeriveLegUsage(LegUsageInput{
				Evidence: FinalBillingEvidence{
					Source:    EvidenceSourceProviderReported,
					Authority: EvidenceAuthorityAuthoritative,
				},
				MappingRef:   mapping,
				Observations: legLocalPair(321, 45),
			})
			if lu.Source != LegUsageSourceEstimated {
				t.Fatalf("source = %q (%+v), want estimated", lu.Source, lu)
			}
			if lu.ConflictReason != "" {
				t.Fatalf("ConflictReason = %q, want empty (%+v)", lu.ConflictReason, lu)
			}
			wantQ(t, "InputUncached", lu.InputUncached, 321, true)
			wantQ(t, "OutputVisible", lu.OutputVisible, 45, true)
		})
	}

	none := DeriveLegUsage(LegUsageInput{
		Evidence:   FinalBillingEvidence{Source: EvidenceSourceProviderReported},
		MappingRef: "openai.chat.v2",
	})
	if none.Source != LegUsageSourceUnavailable {
		t.Fatalf("source = %q (%+v), want unavailable without local evidence", none.Source, none)
	}
}

func TestDeriveLegUsage_InclusivePartialTTLValidatesTotalAndBounds(t *testing.T) {
	t.Parallel()
	ttlBucket := func(mapping string, value int64) metering.Observation {
		return legProviderObs(mapping, 7, legMeasure(
			metering.ComponentCacheWriteInputToken, metering.DirectionInput, value,
			metering.Dimension{Name: "cache_lifetime", Value: "5m"},
		))
	}
	t.Run("total mismatch fails closed", func(t *testing.T) {
		t.Parallel()
		lu := DeriveLegUsage(LegUsageInput{
			Evidence:     legEvidence(legQ(1000, true), legQ(500, true), legQ(200, true), legQ(0, false), legQ(0, false), legQ(1200, true)),
			MappingRef:   "openai.chat.v2",
			Observations: []metering.Observation{ttlBucket("openai.chat.v2", 60)},
		})
		if lu.Source == LegUsageSourceProvider || lu.ConflictReason != LegUsageConflictTotalMismatch {
			t.Fatalf("leg usage = %+v, want fail closed with %q", lu, LegUsageConflictTotalMismatch)
		}
	})
	t.Run("partial bucket exceeding uncached prompt fails closed", func(t *testing.T) {
		t.Parallel()
		lu := DeriveLegUsage(LegUsageInput{
			Evidence:     legEvidence(legQ(1000, true), legQ(500, true), legQ(600, true), legQ(0, false), legQ(0, false), legQ(1500, true)),
			MappingRef:   "openai.chat.v2",
			Observations: []metering.Observation{ttlBucket("openai.chat.v2", 500)},
		})
		if lu.Source == LegUsageSourceProvider || lu.ConflictReason != LegUsageConflictCacheOverSubset {
			t.Fatalf("leg usage = %+v, want fail closed with %q", lu, LegUsageConflictCacheOverSubset)
		}
	})
	t.Run("valid partial split keeps prompt plus output total", func(t *testing.T) {
		t.Parallel()
		lu := DeriveLegUsage(LegUsageInput{
			Evidence:     legEvidence(legQ(1000, true), legQ(500, true), legQ(200, true), legQ(0, false), legQ(0, false), legQ(1500, true)),
			MappingRef:   "openai.chat.v2",
			Observations: []metering.Observation{ttlBucket("openai.chat.v2", 60)},
		})
		if lu.Source != LegUsageSourceProvider || lu.ConflictReason != LegUsageConflictTTLPartial {
			t.Fatalf("leg usage = %+v, want provider with %q", lu, LegUsageConflictTTLPartial)
		}
		wantQ(t, "TotalTokens", lu.TotalTokens, 1500, true)
	})
}

func TestDeriveLegUsage_MergesProviderCountersAcrossAllSources(t *testing.T) {
	t.Parallel()
	providerSource := func(stream, source string, seq uint64, measures ...metering.Measure) metering.Observation {
		obs := legProviderObs("openai.chat.v2", seq, measures...)
		obs.StreamID, obs.SourceEventKey = stream, source
		return obs
	}
	t.Run("v1 provider evidence fills missing cache write from earlier native source", func(t *testing.T) {
		t.Parallel()
		ev := legEvidence(legQ(1000, true), legQ(500, true), legQ(200, true), legQ(0, false), legQ(150, true), legQ(1500, true))
		native := providerSource("openai.chat.v2", "native", 1,
			legMeasure(metering.ComponentCacheWriteInputToken, metering.DirectionInput, 100))
		trailing := providerSource("b-leg:b-leg:finalizer", "legacy", 2)
		lu := DeriveLegUsage(LegUsageInput{
			Evidence: ev, MappingRef: "openai.chat.v2",
			Observations: []metering.Observation{native, trailing},
		})
		if lu.Source != LegUsageSourceProvider || lu.ConflictReason != "" {
			t.Fatalf("leg usage = %+v, want clean provider", lu)
		}
		wantQ(t, "InputUncached", lu.InputUncached, 700, true)
		wantQ(t, "CacheWrite", lu.CacheWrite, 100, true)
		if lu.InputSplitUnknown {
			t.Fatalf("InputSplitUnknown = true, want false (%+v)", lu)
		}
		wantQ(t, "TotalTokens", lu.TotalTokens, 1500, true)
	})
	t.Run("non-provider v1 evidence keeps counters from earlier token source", func(t *testing.T) {
		t.Parallel()
		tokenSource := providerSource("openai.chat.v2", "native", 1,
			legMeasure(metering.ComponentInputToken, metering.DirectionInput, 1000),
			legMeasure(metering.ComponentOutputToken, metering.DirectionOutput, 500),
			legMeasure(metering.ComponentCacheReadInputToken, metering.DirectionInput, 200),
			legMeasure(metering.ComponentCacheWriteInputToken, metering.DirectionInput, 100),
			legMeasure(metering.ComponentReasoningOutputToken, metering.DirectionOutput, 150),
			legMeasure(metering.ComponentTotalToken, metering.DirectionNone, 1500),
		)
		trailing := providerSource("b-leg:b-leg:finalizer", "legacy", 2)
		lu := DeriveLegUsage(LegUsageInput{
			MappingRef:   "openai.chat.v2",
			Observations: []metering.Observation{tokenSource, trailing},
		})
		if lu.Source != LegUsageSourceProvider || lu.ConflictReason != "" {
			t.Fatalf("leg usage = %+v, want clean provider", lu)
		}
		wantQ(t, "InputUncached", lu.InputUncached, 700, true)
		wantQ(t, "TotalTokens", lu.TotalTokens, 1500, true)
	})
	t.Run("malformed base counter in earlier source fails closed", func(t *testing.T) {
		t.Parallel()
		malformed := providerSource("openai.chat.v2", "native", 1,
			legDecimalMeasure(metering.ComponentInputToken, metering.DirectionInput, "1", 1))
		valid := providerSource("b-leg:b-leg:finalizer", "legacy", 2,
			legMeasure(metering.ComponentInputToken, metering.DirectionInput, 1000),
			legMeasure(metering.ComponentOutputToken, metering.DirectionOutput, 500),
			legMeasure(metering.ComponentCacheReadInputToken, metering.DirectionInput, 200),
			legMeasure(metering.ComponentCacheWriteInputToken, metering.DirectionInput, 100),
			legMeasure(metering.ComponentReasoningOutputToken, metering.DirectionOutput, 150),
			legMeasure(metering.ComponentTotalToken, metering.DirectionNone, 1500),
		)
		lu := DeriveLegUsage(LegUsageInput{
			MappingRef:   "openai.chat.v2",
			Observations: []metering.Observation{malformed, valid},
		})
		if lu.Source == LegUsageSourceProvider || lu.ConflictReason != LegUsageConflictMalformedMeasure {
			t.Fatalf("leg usage = %+v, want fail closed with %q", lu, LegUsageConflictMalformedMeasure)
		}
	})
}

func TestDeriveLegUsage_ExclusiveIgnoresAbsentCacheValues(t *testing.T) {
	t.Parallel()
	lu := DeriveLegUsage(LegUsageInput{
		Evidence: legEvidence(legQ(800, true), legQ(500, true),
			Quantity{Value: 999, Present: false}, Quantity{}, legQ(0, false), legQ(1300, true)),
		MappingRef: "anthropic.messages.v2",
	})
	if lu.Source != LegUsageSourceProvider || lu.ConflictReason != "" {
		t.Fatalf("leg usage = %+v, want clean provider", lu)
	}
	wantQ(t, "InputUncached", lu.InputUncached, 800, true)
	wantQ(t, "OutputVisible", lu.OutputVisible, 500, true)
	wantQ(t, "TotalTokens", lu.TotalTokens, 1300, true)
}

func TestDeriveLegUsage_NilBaseMeasureDoesNotShadowPresentMeasure(t *testing.T) {
	t.Parallel()
	unavailableInput := metering.Measure{
		Key: metering.ComponentKey{
			Direction: metering.DirectionInput, Component: metering.ComponentInputToken,
			Unit: metering.UnitToken, SchemaID: "test.schema.unavailable",
		},
		Quality: metering.QualityUnavailable,
	}
	present := []metering.Measure{
		legMeasure(metering.ComponentInputToken, metering.DirectionInput, 1000),
		legMeasure(metering.ComponentOutputToken, metering.DirectionOutput, 500),
		legMeasure(metering.ComponentCacheReadInputToken, metering.DirectionInput, 200),
		legMeasure(metering.ComponentCacheWriteInputToken, metering.DirectionInput, 100),
		legMeasure(metering.ComponentReasoningOutputToken, metering.DirectionOutput, 150),
		legMeasure(metering.ComponentTotalToken, metering.DirectionNone, 1500),
	}
	measures := append([]metering.Measure{unavailableInput}, present...)
	lu := DeriveLegUsage(LegUsageInput{
		MappingRef:   "openai.chat.v2",
		Observations: []metering.Observation{legProviderObs("openai.chat.v2", 1, measures...)},
	})
	if lu.Source != LegUsageSourceProvider || lu.ConflictReason != "" {
		t.Fatalf("leg usage = %+v, want clean provider", lu)
	}
	wantQ(t, "InputUncached", lu.InputUncached, 700, true)
	wantQ(t, "TotalTokens", lu.TotalTokens, 1500, true)

	malformed := legDecimalMeasure(metering.ComponentInputToken, metering.DirectionInput, "1", 1)
	measures = append([]metering.Measure{unavailableInput, malformed}, present...)
	lu = DeriveLegUsage(LegUsageInput{
		MappingRef:   "openai.chat.v2",
		Observations: []metering.Observation{legProviderObs("openai.chat.v2", 1, measures...)},
	})
	if lu.Source == LegUsageSourceProvider || lu.ConflictReason != LegUsageConflictMalformedMeasure {
		t.Fatalf("leg usage = %+v, want fail closed with %q", lu, LegUsageConflictMalformedMeasure)
	}
}

// Finding 1 (post-#3338 batch review): a provider total below the minimum
// reconstructable from present counters must fail closed even when the
// prompt itself is absent or the split is unknown.
func TestDeriveLegUsage_TotalBelowKnownPartsFailsClosed(t *testing.T) {
	t.Parallel()
	t.Run("inclusive unknown split output absent reasoning present", func(t *testing.T) {
		t.Parallel()
		// Prompt 1000 includes cache-read 200; cache-write is absent so the
		// split is unknown. Reasoning 300 implies output >= 300, so the
		// minimum total is 1300 > 1100.
		ev := legEvidence(legQ(1000, true), Quantity{}, legQ(200, true), Quantity{}, legQ(300, true), legQ(1100, true))
		lu := DeriveLegUsage(LegUsageInput{Evidence: ev, MappingRef: "openai.chat.v2"})
		if lu.Source == LegUsageSourceProvider || lu.ConflictReason != LegUsageConflictTotalMismatch {
			t.Fatalf("leg usage = %+v, want fail closed with %q", lu, LegUsageConflictTotalMismatch)
		}
	})
	t.Run("inclusive input absent", func(t *testing.T) {
		t.Parallel()
		// Cache-read 200 is an included subset, so prompt >= 200; with
		// output 500 the minimum total is 700 > 100.
		ev := legEvidence(Quantity{}, legQ(500, true), legQ(200, true), Quantity{}, Quantity{}, legQ(100, true))
		lu := DeriveLegUsage(LegUsageInput{Evidence: ev, MappingRef: "openai.chat.v2"})
		if lu.Source == LegUsageSourceProvider || lu.ConflictReason != LegUsageConflictTotalMismatch {
			t.Fatalf("leg usage = %+v, want fail closed with %q", lu, LegUsageConflictTotalMismatch)
		}
	})
	t.Run("gemini input absent", func(t *testing.T) {
		t.Parallel()
		// Prompt >= cached 30, output 50, grounded tool 7: minimum 87 > 20.
		ev := legEvidence(Quantity{}, legQ(50, true), legQ(30, true), Quantity{}, Quantity{}, legQ(20, true))
		obs := legProviderObs("gemini.generate.v2", 5, legMeasure("grounded_tool_token", metering.DirectionInput, 7))
		lu := DeriveLegUsage(LegUsageInput{Evidence: ev, MappingRef: "gemini.generate.v2", Observations: []metering.Observation{obs}})
		if lu.Source == LegUsageSourceProvider || lu.ConflictReason != LegUsageConflictTotalMismatch {
			t.Fatalf("leg usage = %+v, want fail closed with %q", lu, LegUsageConflictTotalMismatch)
		}
	})
}

// Finding 3: Gemini's documented total identity has no cache-write slot.
// A present generic cache-write counter or TTL bucket under
// gemini.generate.v2 is contradictory evidence and must fail closed
// instead of being dropped while its buckets ride the carrier.
func TestDeriveLegUsage_GeminiCacheWriteFailsClosed(t *testing.T) {
	t.Parallel()
	t.Run("generic cache write", func(t *testing.T) {
		t.Parallel()
		ev := legEvidence(legQ(120, true), legQ(55, true), legQ(30, true), legQ(20, true), legQ(10, true), legQ(182, true))
		lu := DeriveLegUsage(LegUsageInput{Evidence: ev, MappingRef: "gemini.generate.v2"})
		if lu.Source == LegUsageSourceProvider || lu.ConflictReason != LegUsageConflictMalformedMeasure {
			t.Fatalf("leg usage = %+v, want fail closed with %q", lu, LegUsageConflictMalformedMeasure)
		}
	})
	t.Run("complete TTL split", func(t *testing.T) {
		t.Parallel()
		ev := legEvidence(legQ(120, true), legQ(55, true), legQ(30, true), Quantity{}, legQ(10, true), legQ(182, true))
		obs := legProviderObs("gemini.generate.v2", 7,
			legMeasure(metering.ComponentCacheWriteInputToken, metering.DirectionInput, 60, metering.Dimension{Name: "cache_lifetime", Value: "5m"}),
			legMeasure(metering.ComponentCacheWriteInputToken, metering.DirectionInput, 40, metering.Dimension{Name: "cache_lifetime", Value: "1h"}),
		)
		lu := DeriveLegUsage(LegUsageInput{Evidence: ev, MappingRef: "gemini.generate.v2", Observations: []metering.Observation{obs}})
		if lu.Source == LegUsageSourceProvider || lu.ConflictReason != LegUsageConflictMalformedMeasure {
			t.Fatalf("leg usage = %+v, want fail closed with %q", lu, LegUsageConflictMalformedMeasure)
		}
	})
}

// Finding 4: two matching measures inside one observation that disagree
// must fail closed; equal co-emission (neutral + native schemas) is fine.
func TestDeriveLegUsage_ConflictingDuplicateMeasuresFailClosed(t *testing.T) {
	t.Parallel()
	withSchema := func(m metering.Measure, schema string) metering.Measure {
		m.Key.SchemaID = schema
		return m
	}
	full := func(inputSecond int64) []metering.Measure {
		return []metering.Measure{
			legMeasure(metering.ComponentInputToken, metering.DirectionInput, 1000),
			withSchema(legMeasure(metering.ComponentInputToken, metering.DirectionInput, inputSecond), "test.schema.other"),
			legMeasure(metering.ComponentOutputToken, metering.DirectionOutput, 500),
			legMeasure(metering.ComponentCacheReadInputToken, metering.DirectionInput, 200),
			legMeasure(metering.ComponentCacheWriteInputToken, metering.DirectionInput, 100),
			legMeasure(metering.ComponentReasoningOutputToken, metering.DirectionOutput, 150),
			legMeasure(metering.ComponentTotalToken, metering.DirectionNone, 1500),
		}
	}
	t.Run("base counter conflict", func(t *testing.T) {
		t.Parallel()
		obs := legProviderObs("openai.chat.v2", 2, full(999)...)
		lu := DeriveLegUsage(LegUsageInput{MappingRef: "openai.chat.v2", Observations: []metering.Observation{obs}})
		if lu.Source == LegUsageSourceProvider || lu.ConflictReason != LegUsageConflictMalformedMeasure {
			t.Fatalf("leg usage = %+v, want fail closed with %q", lu, LegUsageConflictMalformedMeasure)
		}
	})
	t.Run("base counter equal co-emission", func(t *testing.T) {
		t.Parallel()
		obs := legProviderObs("openai.chat.v2", 2, full(1000)...)
		lu := DeriveLegUsage(LegUsageInput{MappingRef: "openai.chat.v2", Observations: []metering.Observation{obs}})
		if lu.Source != LegUsageSourceProvider || lu.ConflictReason != "" {
			t.Fatalf("leg usage = %+v, want clean provider", lu)
		}
		wantQ(t, "InputUncached", lu.InputUncached, 700, true)
	})
	t.Run("ttl alias conflict", func(t *testing.T) {
		t.Parallel()
		ev := legEvidence(legQ(800, true), legQ(500, true), legQ(200, true), Quantity{}, legQ(150, true), legQ(1300, true))
		obs := legProviderObs("anthropic.messages.v2", 7,
			legMeasure(metering.ComponentCacheWriteInputToken, metering.DirectionInput, 60, metering.Dimension{Name: "cache_lifetime", Value: "5m"}),
			legMeasure(metering.ComponentCacheWriteInputToken, metering.DirectionInput, 40, metering.Dimension{Name: "cache_lifetime", Value: "ephemeral_5m"}),
			legMeasure(metering.ComponentCacheWriteInputToken, metering.DirectionInput, 40, metering.Dimension{Name: "cache_lifetime", Value: "1h"}),
		)
		lu := DeriveLegUsage(LegUsageInput{Evidence: ev, MappingRef: "anthropic.messages.v2", Observations: []metering.Observation{obs}})
		if lu.Source == LegUsageSourceProvider || lu.ConflictReason != LegUsageConflictTTLBreakdown {
			t.Fatalf("leg usage = %+v, want fail closed with %q", lu, LegUsageConflictTTLBreakdown)
		}
	})
	t.Run("grounded conflict", func(t *testing.T) {
		t.Parallel()
		ev := legEvidence(legQ(120, true), legQ(55, true), legQ(30, true), Quantity{}, legQ(10, true), legQ(182, true))
		obs := legProviderObs("gemini.generate.v2", 5,
			legMeasure("grounded_tool_token", metering.DirectionInput, 7),
			withSchema(legMeasure("grounded_tool_token", metering.DirectionInput, 9), "test.schema.other"),
		)
		lu := DeriveLegUsage(LegUsageInput{Evidence: ev, MappingRef: "gemini.generate.v2", Observations: []metering.Observation{obs}})
		if lu.Source == LegUsageSourceProvider || lu.ConflictReason != LegUsageConflictMalformedMeasure {
			t.Fatalf("leg usage = %+v, want fail closed with %q", lu, LegUsageConflictMalformedMeasure)
		}
	})
	t.Run("grounded wrong direction does not pin residual", func(t *testing.T) {
		t.Parallel()
		// Reasoning absent: without a producer-identity grounded measure
		// the positive residual is ambiguous and must fail closed.
		ev := legEvidence(legQ(120, true), legQ(55, true), legQ(30, true), Quantity{}, Quantity{}, legQ(182, true))
		obs := legProviderObs("gemini.generate.v2", 5, legMeasure("grounded_tool_token", metering.DirectionOutput, 7))
		lu := DeriveLegUsage(LegUsageInput{Evidence: ev, MappingRef: "gemini.generate.v2", Observations: []metering.Observation{obs}})
		if lu.Source == LegUsageSourceProvider || lu.ConflictReason != LegUsageConflictToolResidual {
			t.Fatalf("leg usage = %+v, want fail closed with %q", lu, LegUsageConflictToolResidual)
		}
	})
}

// Finding 5: asymmetric exclusion declarations are valid. A non-cached
// request under an asymmetric producer must still reconstruct the total.
func TestDeriveLegUsage_AsymmetricExclusionReconstructsTotal(t *testing.T) {
	t.Parallel()
	t.Run("exclude read only", func(t *testing.T) {
		t.Parallel()
		lu := DeriveLegUsage(LegUsageInput{
			Evidence:         legEvidence(legQ(800, true), legQ(500, true), Quantity{}, legQ(100, true), Quantity{}, legQ(1300, true)),
			ExcludeCacheRead: true,
		})
		if lu.Source != LegUsageSourceProvider || lu.ConflictReason != "" {
			t.Fatalf("leg usage = %+v, want clean provider", lu)
		}
		wantQ(t, "InputUncached", lu.InputUncached, 700, true)
		wantQ(t, "TotalTokens", lu.TotalTokens, 1300, true)
	})
	t.Run("exclude write only", func(t *testing.T) {
		t.Parallel()
		lu := DeriveLegUsage(LegUsageInput{
			Evidence:          legEvidence(legQ(1000, true), legQ(500, true), legQ(200, true), Quantity{}, legQ(150, true), legQ(1500, true)),
			ExcludeCacheWrite: true,
		})
		if lu.Source != LegUsageSourceProvider || lu.ConflictReason != "" {
			t.Fatalf("leg usage = %+v, want clean provider", lu)
		}
		wantQ(t, "InputUncached", lu.InputUncached, 800, true)
		wantQ(t, "TotalTokens", lu.TotalTokens, 1500, true)
	})
}

// Finding 6 (usageevidence half): a preflight ProviderCountAPI V1 scalar
// must not override authoritative response V2 counters.
func TestDeriveLegUsage_CountAPIV1DoesNotOverrideResponseObservation(t *testing.T) {
	t.Parallel()
	ev := FinalBillingEvidence{
		InputTokens: legQ(950, true),
		Source:      EvidenceSourceProviderCountAPI, Authority: EvidenceAuthorityAuthoritative,
	}
	obs := legProviderObs("openai.chat.v2", 2,
		legMeasure(metering.ComponentInputToken, metering.DirectionInput, 1000),
		legMeasure(metering.ComponentOutputToken, metering.DirectionOutput, 500),
		legMeasure(metering.ComponentCacheReadInputToken, metering.DirectionInput, 200),
		legMeasure(metering.ComponentCacheWriteInputToken, metering.DirectionInput, 100),
		legMeasure(metering.ComponentReasoningOutputToken, metering.DirectionOutput, 150),
		legMeasure(metering.ComponentTotalToken, metering.DirectionNone, 1500),
	)
	lu := DeriveLegUsage(LegUsageInput{Evidence: ev, MappingRef: "openai.chat.v2", Observations: []metering.Observation{obs}})
	if lu.Source != LegUsageSourceProvider || lu.ConflictReason != "" {
		t.Fatalf("leg usage = %+v, want clean provider from response observation", lu)
	}
	wantQ(t, "InputUncached", lu.InputUncached, 700, true)
	wantQ(t, "TotalTokens", lu.TotalTokens, 1500, true)
}

// Regression: an excluded partial TTL split establishes a known cache-write
// quantity. Reconstructing prompt+output while ignoring that bucket would
// understate the total, so the total must stay unavailable instead.
func TestDeriveLegUsage_ExcludedPartialTTLDoesNotReconstructTotal(t *testing.T) {
	t.Parallel()
	obs := legProviderObs("openai.chat.v2", 7, legMeasure(
		metering.ComponentCacheWriteInputToken, metering.DirectionInput, 30,
		metering.Dimension{Name: "cache_lifetime", Value: "5m"},
	))
	lu := DeriveLegUsage(LegUsageInput{
		Evidence: legEvidence(
			legQ(100, true), legQ(20, true), Quantity{}, Quantity{}, Quantity{}, legQ(150, true),
		),
		MappingRef:        "openai.chat.v2",
		ExcludeCacheWrite: true,
		Observations:      []metering.Observation{obs},
	})
	if lu.Source != LegUsageSourceProvider || lu.ConflictReason != LegUsageConflictTTLPartial {
		t.Fatalf("leg usage = %+v, want provider carrying %q", lu, LegUsageConflictTTLPartial)
	}
	wantQ(t, "CacheWrite5m", lu.CacheWrite5m, 30, true)
	wantQ(t, "TotalTokens", lu.TotalTokens, 0, false)
}

// Regression: a trailing ProviderCountAPI observation must remain fallback
// evidence, never overriding authoritative response-acquired counters during
// cross-source counter merging.
func TestDeriveLegUsage_CountAPIObservationDoesNotOverrideResponseCounters(t *testing.T) {
	t.Parallel()
	response := legProviderObs("openai.chat.v2", 1,
		legMeasure(metering.ComponentInputToken, metering.DirectionInput, 1000),
		legMeasure(metering.ComponentOutputToken, metering.DirectionOutput, 500),
		legMeasure(metering.ComponentCacheReadInputToken, metering.DirectionInput, 200),
		legMeasure(metering.ComponentCacheWriteInputToken, metering.DirectionInput, 100),
		legMeasure(metering.ComponentReasoningOutputToken, metering.DirectionOutput, 150),
		legMeasure(metering.ComponentTotalToken, metering.DirectionNone, 1500),
	)
	response.SourceEventKey, response.StreamID = "response", "response"
	countAPI := legProviderObs("openai.chat.v2", 2,
		legMeasure(metering.ComponentInputToken, metering.DirectionInput, 950),
	)
	countAPI.SourceEventKey, countAPI.StreamID = "count-api", "count-api"
	countAPI.Acquisition = metering.AcquisitionProviderCountAPI

	cases := map[string]FinalBillingEvidence{
		"count api v1 scalar and trailing v2 observation": {
			InputTokens: legQ(950, true),
			Source:      EvidenceSourceProviderCountAPI, Authority: EvidenceAuthorityAuthoritative,
		},
		"count api v2 observation without v1 scalar": {},
	}
	for name, ev := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lu := DeriveLegUsage(LegUsageInput{
				Evidence: ev, MappingRef: "openai.chat.v2",
				Observations: []metering.Observation{response, countAPI},
			})
			if lu.Source != LegUsageSourceProvider || lu.ConflictReason != "" {
				t.Fatalf("leg usage = %+v, want clean provider from response counters", lu)
			}
			wantQ(t, "InputUncached", lu.InputUncached, 700, true)
			wantQ(t, "TotalTokens", lu.TotalTokens, 1500, true)
		})
	}
}

// Regression: the provider tool-kind cap counts distinct kinds in the union,
// not overlapping map lengths across sources.
func TestDeriveLegUsage_ToolKindLimitCountsDistinctKindsAcrossSources(t *testing.T) {
	t.Parallel()
	tool := func(i int) metering.Measure {
		return legMeasure(metering.ComponentToolQuery, metering.DirectionNone, 1,
			metering.Dimension{Name: "tool", Value: fmt.Sprintf("tool_%d", i)})
	}
	first := legProviderObs("anthropic.messages.v2", 1)
	first.SourceEventKey, first.StreamID = "first", "first"
	for i := range 63 {
		first.Measures = append(first.Measures, tool(i))
	}
	second := legProviderObs("anthropic.messages.v2", 2, tool(0), tool(63))
	second.SourceEventKey, second.StreamID = "second", "second"
	evidence := legEvidence(legQ(800, true), legQ(500, true), legQ(200, true), legQ(100, true), legQ(150, true), legQ(1300, true))

	t.Run("64 distinct kinds across overlapping sources", func(t *testing.T) {
		t.Parallel()
		lu := DeriveLegUsage(LegUsageInput{
			Evidence: evidence, MappingRef: "anthropic.messages.v2",
			Observations: []metering.Observation{first, second},
		})
		if lu.Source != LegUsageSourceProvider || lu.ConflictReason != "" {
			t.Fatalf("leg usage = %+v, want clean provider with 64 distinct tool kinds", lu)
		}
		if len(lu.ToolCalls) != 64 {
			t.Fatalf("ToolCalls = %d kinds, want 64", len(lu.ToolCalls))
		}
		if _, ok := lu.ToolCalls["tool_63"]; !ok {
			t.Fatalf("ToolCalls missing new kind tool_63: %+v", lu.ToolCalls)
		}
	})
	t.Run("65 distinct kinds fail closed", func(t *testing.T) {
		t.Parallel()
		secondExtra := second.Clone()
		secondExtra.Measures = append(secondExtra.Measures, tool(64))
		lu := DeriveLegUsage(LegUsageInput{
			Evidence: evidence, MappingRef: "anthropic.messages.v2",
			Observations: []metering.Observation{first, secondExtra},
		})
		if lu.Source == LegUsageSourceProvider || lu.ConflictReason != LegUsageConflictMalformedMeasure {
			t.Fatalf("leg usage = %+v, want fail closed with %q", lu, LegUsageConflictMalformedMeasure)
		}
	})
}

// A provider response observation carrying only extras does not supply the
// base counters; the CountAPI V1 scalars must still merge with the V2
// CountAPI counters instead of being discarded by the response-source check.
func TestDeriveLegUsage_CountAPIFallbackKeepsV1CountersWhenResponseCarriesOnlyExtras(t *testing.T) {
	t.Parallel()
	ev := FinalBillingEvidence{
		InputTokens:      legQ(950, true),
		OutputTokens:     legQ(450, true),
		CacheReadTokens:  legQ(0, true),
		CacheWriteTokens: legQ(0, true),
		TotalTokens:      legQ(1400, true),
		Source:           EvidenceSourceProviderCountAPI,
		Authority:        EvidenceAuthorityAuthoritative,
	}
	responseExtras := legProviderObs("openai.chat.v2", 1,
		legMeasure(metering.ComponentToolQuery, metering.DirectionNone, 3, metering.Dimension{Name: "tool", Value: "web_search"}),
	)
	responseExtras.ID, responseExtras.SourceEventKey, responseExtras.StreamID = "response-extras", "response-extras", "response-extras"
	countAPI := legProviderObs("openai.chat.v2", 2,
		legMeasure(metering.ComponentInputToken, metering.DirectionInput, 1000),
	)
	countAPI.ID, countAPI.SourceEventKey, countAPI.StreamID = "count-api", "count-api", "count-api"
	countAPI.Acquisition = metering.AcquisitionProviderCountAPI

	lu := DeriveLegUsage(LegUsageInput{
		Evidence: ev, MappingRef: "openai.chat.v2",
		Observations: []metering.Observation{responseExtras, countAPI},
	})
	if lu.Source != LegUsageSourceProvider || lu.ConflictReason != "" {
		t.Fatalf("leg usage = %+v, want clean provider", lu)
	}
	wantQ(t, "InputUncached", lu.InputUncached, 950, true)
	wantQ(t, "OutputVisible", lu.OutputVisible, 450, true)
	wantQ(t, "TotalTokens", lu.TotalTokens, 1400, true)
	if lu.ToolCalls["web_search"] != 3 {
		t.Fatalf("ToolCalls = %+v, want web_search=3", lu.ToolCalls)
	}
}
