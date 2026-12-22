package usageevidence

import (
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

func legQ(value int64, present bool) Quantity {
	if !present {
		return Quantity{}
	}
	return Quantity{Value: value, Present: true}
}

func legEvidence(in, out, cr, cw, reas, total Quantity) FinalBillingEvidence {
	return FinalBillingEvidence{
		InputTokens: in, OutputTokens: out, CacheReadTokens: cr,
		CacheWriteTokens: cw, ReasoningTokens: reas, TotalTokens: total,
		Source: EvidenceSourceProviderReported, Authority: EvidenceAuthorityAuthoritative,
	}
}

func legMeasure(component string, direction metering.FlowDirection, value int64, dims ...metering.Dimension) metering.Measure {
	decimal := metering.Decimal{Coefficient: itoa(value)}
	return metering.Measure{
		Key:     metering.ComponentKey{Direction: direction, Component: component, Unit: metering.UnitToken, SchemaID: "test.schema.v1", Dimensions: dims},
		Value:   &decimal,
		Quality: metering.QualityObserved,
	}
}

func itoa(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var digits []byte
	for v > 0 {
		digits = append([]byte{byte('0' + v%10)}, digits...)
		v /= 10
	}
	if neg {
		return "-" + string(digits)
	}
	return string(digits)
}

func legProviderObs(mapping string, seq uint64, measures ...metering.Measure) metering.Observation {
	return metering.Observation{
		Version: 2, ID: "obs-" + mapping, SourceEventKey: "src-" + mapping, StreamID: mapping,
		Sequence: seq, Revision: 1, Origin: metering.OriginProvider,
		Acquisition: metering.AcquisitionProviderResponse, Authority: metering.AuthorityObservedClaim,
		MappingRef: mapping, ObservedAt: time.Unix(100, 0).UTC(), ReceivedAt: time.Unix(100, 0).UTC(),
		Measures: measures,
	}
}

func legLocalObs(boundary metering.Boundary, textTokens *int64) metering.Observation {
	obs := metering.Observation{
		Version: 2, ID: "local-" + string(boundary), SourceEventKey: "local-" + string(boundary),
		Origin: metering.OriginLocal, Acquisition: metering.AcquisitionLocalMeasurement,
		Authority: metering.AuthorityEstimatedClaim, Boundary: boundary,
		MappingRef: "aip.local.boundary.v1", ObservedAt: time.Unix(100, 0).UTC(), ReceivedAt: time.Unix(100, 0).UTC(),
	}
	if textTokens != nil {
		direction := metering.DirectionInput
		if boundary == metering.BoundaryBackendIngress {
			direction = metering.DirectionOutput
		}
		obs.Measures = []metering.Measure{legMeasure(metering.ComponentTextToken, direction, *textTokens)}
	}
	return obs
}

func legLocalPair(input, output int64) []metering.Observation {
	return []metering.Observation{
		legLocalObs(metering.BoundaryBackendEgress, &input),
		legLocalObs(metering.BoundaryBackendIngress, &output),
	}
}

func wantQ(t *testing.T, name string, got Quantity, value int64, present bool) {
	t.Helper()
	if got != legQ(value, present) {
		t.Fatalf("%s = %+v, want value=%d present=%v", name, got, value, present)
	}
}

func disjointSum(lu LegUsage) (int64, bool) {
	parts := []Quantity{lu.InputUncached, lu.CacheRead, lu.CacheWrite, lu.OutputVisible, lu.Reasoning, lu.ToolTokens}
	var sum int64
	for _, p := range parts {
		if !p.Present {
			continue
		}
		sum += p.Value
	}
	return sum, true
}

func TestDeriveLegUsage_OpenAIInclusive(t *testing.T) {
	t.Parallel()
	lu := DeriveLegUsage(LegUsageInput{
		Evidence:   legEvidence(legQ(1000, true), legQ(500, true), legQ(200, true), legQ(100, true), legQ(150, true), legQ(1500, true)),
		MappingRef: "openai.chat.v2",
	})
	if lu.Source != LegUsageSourceProvider {
		t.Fatalf("source = %q, want provider: %+v", lu.Source, lu)
	}
	wantQ(t, "InputUncached", lu.InputUncached, 700, true)
	wantQ(t, "CacheRead", lu.CacheRead, 200, true)
	wantQ(t, "CacheWrite", lu.CacheWrite, 100, true)
	wantQ(t, "OutputVisible", lu.OutputVisible, 350, true)
	wantQ(t, "Reasoning", lu.Reasoning, 150, true)
	wantQ(t, "TotalTokens", lu.TotalTokens, 1500, true)
	if sum, _ := disjointSum(lu); sum != 1500 {
		t.Fatalf("disjoint sum = %d, want provider total 1500", sum)
	}
}

func TestDeriveLegUsage_OpenAIFailsClosedNeverClamps(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		evidence FinalBillingEvidence
		reason   string
	}{
		"over-subset cache": {legEvidence(legQ(1000, true), legQ(500, true), legQ(800, true), legQ(300, true), legQ(150, true), legQ(1500, true)), LegUsageConflictCacheOverSubset},
		"reasoning overrun": {legEvidence(legQ(1000, true), legQ(100, true), legQ(200, true), legQ(100, true), legQ(150, true), legQ(1100, true)), LegUsageConflictReasoningOverrun},
		"total mismatch":    {legEvidence(legQ(1000, true), legQ(500, true), legQ(200, true), legQ(100, true), legQ(150, true), legQ(9999, true)), LegUsageConflictTotalMismatch},
		"negative counter":  {legEvidence(legQ(-5, true), legQ(500, true), legQ(0, true), legQ(0, true), legQ(0, true), legQ(500, true)), LegUsageConflictNegativeCounter},
	}
	for name, tc := range cases {
		ev := tc.evidence
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			withLocal := DeriveLegUsage(LegUsageInput{
				Evidence: ev, MappingRef: "openai.chat.v2",
				Observations: legLocalPair(321, 45),
			})
			if withLocal.Source != LegUsageSourceEstimated {
				t.Fatalf("with local: source = %q, want estimated (%+v)", withLocal.Source, withLocal)
			}
			// The fallback is a surfaced provider conflict, never a silent
			// estimate indistinguishable from merely missing usage.
			if withLocal.ConflictReason != tc.reason {
				t.Fatalf("with local: ConflictReason = %q, want %q (%+v)", withLocal.ConflictReason, tc.reason, withLocal)
			}
			wantQ(t, "estimated InputUncached", withLocal.InputUncached, 321, true)
			wantQ(t, "estimated OutputVisible", withLocal.OutputVisible, 45, true)
			// No quantity may be a clamped negative residual.
			for _, q := range []Quantity{withLocal.InputUncached, withLocal.CacheRead, withLocal.CacheWrite, withLocal.OutputVisible, withLocal.Reasoning} {
				if q.Value < 0 {
					t.Fatalf("negative quantity emitted: %+v", withLocal)
				}
			}
			withoutLocal := DeriveLegUsage(LegUsageInput{Evidence: ev, MappingRef: "openai.responses.v2"})
			if withoutLocal.Source != LegUsageSourceUnavailable {
				t.Fatalf("without local: source = %q, want unavailable (%+v)", withoutLocal.Source, withoutLocal)
			}
			if withoutLocal.ConflictReason != tc.reason {
				t.Fatalf("without local: ConflictReason = %q, want %q (%+v)", withoutLocal.ConflictReason, tc.reason, withoutLocal)
			}
			wantQ(t, "unavailable InputUncached", withoutLocal.InputUncached, 0, false)
		})
	}
}

func TestDeriveLegUsage_OpenAIMissingCacheCounterUnknownSplit(t *testing.T) {
	t.Parallel()
	lu := DeriveLegUsage(LegUsageInput{
		Evidence:   legEvidence(legQ(1000, true), legQ(500, true), legQ(0, false), legQ(100, true), legQ(150, true), legQ(0, false)),
		MappingRef: "openresponses.compat.v2",
	})
	if lu.Source != LegUsageSourceProvider {
		t.Fatalf("source = %q, want provider", lu.Source)
	}
	// The prompt total includes an unknown cached subset, so the uncached
	// remainder is unavailable rather than silently the whole prompt, but
	// the known prompt+output total is carried with an explicit
	// unknown-split marker instead of being discarded.
	wantQ(t, "InputUncached", lu.InputUncached, 0, false)
	wantQ(t, "CacheRead", lu.CacheRead, 0, false)
	wantQ(t, "CacheWrite", lu.CacheWrite, 100, true)
	wantQ(t, "OutputVisible", lu.OutputVisible, 350, true)
	wantQ(t, "TotalTokens", lu.TotalTokens, 1500, true)
	if !lu.InputSplitUnknown {
		t.Fatalf("InputSplitUnknown = false, want true (%+v)", lu)
	}
}

func TestDeriveLegUsage_AnthropicExclusiveWithTTLAndServerTools(t *testing.T) {
	t.Parallel()
	obs := legProviderObs(
		"anthropic.messages.v2", 7,
		legMeasure(metering.ComponentCacheWriteInputToken, metering.DirectionInput, 60, metering.Dimension{Name: "cache_lifetime", Value: "5m"}),
		legMeasure(metering.ComponentCacheWriteInputToken, metering.DirectionInput, 40, metering.Dimension{Name: "cache_lifetime", Value: "1h"}),
		legMeasure(metering.ComponentToolQuery, metering.DirectionNone, 3, metering.Dimension{Name: "tool", Value: "web_search"}),
		legMeasure(metering.ComponentToolQuery, metering.DirectionNone, 1, metering.Dimension{Name: "tool", Value: "web_fetch"}),
	)
	// The canonical anthropic total (input+output only) is a synthesized
	// convenience counter, not the provider total; it must be ignored.
	lu := DeriveLegUsage(LegUsageInput{
		Evidence:     legEvidence(legQ(800, true), legQ(500, true), legQ(200, true), legQ(100, true), legQ(150, true), legQ(1300, true)),
		MappingRef:   "anthropic.messages.v2",
		Observations: []metering.Observation{obs},
	})
	if lu.Source != LegUsageSourceProvider {
		t.Fatalf("source = %q, want provider (%+v)", lu.Source, lu)
	}
	wantQ(t, "InputUncached", lu.InputUncached, 800, true)
	wantQ(t, "CacheRead", lu.CacheRead, 200, true)
	// TTL ownership: the generic quantity is absent when the TTL split is
	// present; the TTL sum (60+40) is the generic cache-write quantity.
	wantQ(t, "CacheWrite", lu.CacheWrite, 0, false)
	wantQ(t, "CacheWrite5m", lu.CacheWrite5m, 60, true)
	wantQ(t, "CacheWrite1h", lu.CacheWrite1h, 40, true)
	wantQ(t, "OutputVisible", lu.OutputVisible, 350, true)
	wantQ(t, "Reasoning", lu.Reasoning, 150, true)
	wantQ(t, "TotalTokens", lu.TotalTokens, 1600, true)
	if lu.ToolCalls["web_search"] != 3 || lu.ToolCalls["web_fetch"] != 1 {
		t.Fatalf("ToolCalls = %v, want web_search=3 web_fetch=1", lu.ToolCalls)
	}
	// Disjoint sum with the TTL split standing in for generic cache write:
	// 800+200+(60+40)+350+150 = 1600.
	if sum := lu.InputUncached.Value + lu.CacheRead.Value + lu.CacheWrite5m.Value + lu.CacheWrite1h.Value + lu.OutputVisible.Value + lu.Reasoning.Value; sum != 1600 {
		t.Fatalf("disjoint sum = %d, want 1600", sum)
	}
}

func TestDeriveLegUsage_BedrockReasoningUnavailable(t *testing.T) {
	t.Parallel()
	obs := legProviderObs(
		"bedrock.converse.v2", 3,
		legMeasure(metering.ComponentCacheWriteInputToken, metering.DirectionInput, 70, metering.Dimension{Name: "cache_lifetime", Value: "FIVE_MINUTES"}),
		legMeasure(metering.ComponentCacheWriteInputToken, metering.DirectionInput, 30, metering.Dimension{Name: "cache_lifetime", Value: "ONE_HOUR"}),
	)
	lu := DeriveLegUsage(LegUsageInput{
		Evidence:     legEvidence(legQ(800, true), legQ(500, true), legQ(200, true), legQ(100, true), legQ(0, false), legQ(1600, true)),
		MappingRef:   "bedrock.converse.v2",
		Observations: []metering.Observation{obs},
	})
	if lu.Source != LegUsageSourceProvider {
		t.Fatalf("source = %q, want provider (%+v)", lu.Source, lu)
	}
	wantQ(t, "InputUncached", lu.InputUncached, 800, true)
	wantQ(t, "OutputVisible", lu.OutputVisible, 500, true)
	// Converse usage has no reasoning counter: unavailable, never zero.
	wantQ(t, "Reasoning", lu.Reasoning, 0, false)
	// TTL ownership: generic cache_write stays absent beside the split.
	wantQ(t, "CacheWrite", lu.CacheWrite, 0, false)
	wantQ(t, "CacheWrite5m", lu.CacheWrite5m, 70, true)
	wantQ(t, "CacheWrite1h", lu.CacheWrite1h, 30, true)
	wantQ(t, "TotalTokens", lu.TotalTokens, 1600, true)
}

func TestDeriveLegUsage_GeminiPlacement(t *testing.T) {
	t.Parallel()
	grounded := legProviderObs(
		"gemini.generate.v2", 5,
		legMeasure("grounded_tool_token", metering.DirectionInput, 7),
	)
	// prompt=120 includes cached=30; canonical output=55 is
	// candidates=45 + thoughts=10; total=182 =
	// prompt + candidates + thoughts + toolUse(7).
	ev := legEvidence(legQ(120, true), legQ(55, true), legQ(30, true), legQ(0, false), legQ(10, true), legQ(182, true))
	for name, obs := range map[string][]metering.Observation{
		"grounded measure": {grounded},
		"total residual":   nil,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lu := DeriveLegUsage(LegUsageInput{Evidence: ev, MappingRef: "gemini.generate.v2", Observations: obs})
			if lu.Source != LegUsageSourceProvider {
				t.Fatalf("source = %q, want provider (%+v)", lu.Source, lu)
			}
			wantQ(t, "InputUncached", lu.InputUncached, 90, true)
			wantQ(t, "CacheRead", lu.CacheRead, 30, true)
			wantQ(t, "CacheWrite", lu.CacheWrite, 0, false)
			wantQ(t, "OutputVisible", lu.OutputVisible, 45, true)
			wantQ(t, "Reasoning", lu.Reasoning, 10, true)
			wantQ(t, "ToolTokens", lu.ToolTokens, 7, true)
			wantQ(t, "TotalTokens", lu.TotalTokens, 182, true)
		})
	}
	// Absent cache counter on the scalar Gemini adapter means zero cached
	// tokens, so the whole prompt is uncached.
	noCache := DeriveLegUsage(LegUsageInput{
		Evidence:   legEvidence(legQ(120, true), legQ(55, true), legQ(0, false), legQ(0, false), legQ(10, true), legQ(189, true)),
		MappingRef: "gemini.generate.v2",
	})
	wantQ(t, "no-cache CacheRead", noCache.CacheRead, 0, true)
	wantQ(t, "no-cache InputUncached", noCache.InputUncached, 120, true)
	wantQ(t, "no-cache ToolTokens", noCache.ToolTokens, 14, true)
	// A total smaller than prompt+candidates+thoughts fails closed.
	bad := DeriveLegUsage(LegUsageInput{
		Evidence:   legEvidence(legQ(120, true), legQ(55, true), legQ(30, true), legQ(0, false), legQ(10, true), legQ(100, true)),
		MappingRef: "gemini.generate.v2",
	})
	if bad.Source == LegUsageSourceProvider {
		t.Fatalf("impossible gemini total yielded provider usage: %+v", bad)
	}
}

func TestDeriveLegUsage_GenericExcludeFlags(t *testing.T) {
	t.Parallel()
	lu := DeriveLegUsage(LegUsageInput{
		Evidence:          legEvidence(legQ(800, true), legQ(500, true), legQ(200, true), legQ(100, true), legQ(150, true), legQ(1650, true)),
		ExcludeCacheRead:  true,
		ExcludeCacheWrite: true,
	})
	if lu.Source != LegUsageSourceProvider || lu.Family != LegUsageFamilyGeneric {
		t.Fatalf("source/family = %q/%q, want provider/generic (%+v)", lu.Source, lu.Family, lu)
	}
	wantQ(t, "InputUncached", lu.InputUncached, 800, true)
	wantQ(t, "TotalTokens", lu.TotalTokens, 1600, true)
}

func TestDeriveLegUsage_CountersFromProviderObservationOnly(t *testing.T) {
	t.Parallel()
	obs := legProviderObs(
		"openai.chat.v2", 9,
		legMeasure(metering.ComponentInputToken, metering.DirectionInput, 1000),
		legMeasure(metering.ComponentOutputToken, metering.DirectionOutput, 500),
		legMeasure(metering.ComponentCacheReadInputToken, metering.DirectionInput, 200),
		legMeasure(metering.ComponentCacheWriteInputToken, metering.DirectionInput, 100),
		legMeasure(metering.ComponentReasoningOutputToken, metering.DirectionOutput, 150),
		legMeasure(metering.ComponentTotalToken, metering.DirectionNone, 1500),
	)
	lu := DeriveLegUsage(LegUsageInput{MappingRef: "openai.chat.v2", Observations: []metering.Observation{obs}})
	if lu.Source != LegUsageSourceProvider {
		t.Fatalf("source = %q, want provider (%+v)", lu.Source, lu)
	}
	wantQ(t, "InputUncached", lu.InputUncached, 700, true)
	wantQ(t, "TotalTokens", lu.TotalTokens, 1500, true)
}

func TestDeriveLegUsage_EstimatedFallback(t *testing.T) {
	t.Parallel()
	zeroOut := int64(0)
	lu := DeriveLegUsage(LegUsageInput{
		Evidence:     FinalBillingEvidence{Source: EvidenceSourceUnavailable, Authority: EvidenceAuthorityUnavailable},
		Observations: []metering.Observation{legLocalObs(metering.BoundaryBackendEgress, func() *int64 { v := int64(321); return &v }()), legLocalObs(metering.BoundaryBackendIngress, &zeroOut)},
	})
	if lu.Source != LegUsageSourceEstimated {
		t.Fatalf("source = %q, want estimated (%+v)", lu.Source, lu)
	}
	wantQ(t, "InputUncached", lu.InputUncached, 321, true)
	// No token reached the client: output is an honest present zero.
	wantQ(t, "OutputVisible", lu.OutputVisible, 0, true)
	wantQ(t, "CacheRead", lu.CacheRead, 0, false)
	wantQ(t, "Reasoning", lu.Reasoning, 0, false)
	// A legitimate missing-evidence estimate carries no conflict reason.
	if lu.ConflictReason != "" {
		t.Fatalf("missing-evidence estimate ConflictReason = %q, want empty", lu.ConflictReason)
	}

	none := DeriveLegUsage(LegUsageInput{})
	if none.Source != LegUsageSourceUnavailable {
		t.Fatalf("empty source = %q, want unavailable", none.Source)
	}
	wantQ(t, "empty InputUncached", none.InputUncached, 0, false)
}

// TestDeriveLegUsage_AbsentReasoningKeepsOutputVisible pins the reviewer
// probe per family: when reasoning is absent the whole output stays
// visible (billable at the output rate) instead of vanishing, reasoning
// stays unavailable, and the provider total still reconstructs.
func TestDeriveLegUsage_AbsentReasoningKeepsOutputVisible(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		input    LegUsageInput
		uncached int64
		visible  int64
		total    int64
	}{
		// Reviewer probe shape: in=1000, out=500, cache present,
		// reasoning absent, total=1500 -> output billed 500.
		"openai": {
			input:    LegUsageInput{Evidence: legEvidence(legQ(1000, true), legQ(500, true), legQ(200, true), legQ(100, true), legQ(0, false), legQ(1500, true)), MappingRef: "openai.chat.v2"},
			uncached: 700, visible: 500, total: 1500,
		},
		"anthropic": {
			input:    LegUsageInput{Evidence: legEvidence(legQ(800, true), legQ(500, true), legQ(200, true), legQ(100, true), legQ(0, false), legQ(1300, true)), MappingRef: "anthropic.messages.v2"},
			uncached: 800, visible: 500, total: 1600,
		},
		"gemini": {
			// A grounded measure pins the positive total residual to tool
			// tokens (see the ungrounded-residual test below), so the whole
			// output still stays visible with reasoning unavailable.
			input:    LegUsageInput{Evidence: legEvidence(legQ(120, true), legQ(55, true), legQ(30, true), legQ(0, false), legQ(0, false), legQ(182, true)), MappingRef: "gemini.generate.v2", Observations: []metering.Observation{legProviderObs("gemini.generate.v2", 5, legMeasure("grounded_tool_token", metering.DirectionInput, 7))}},
			uncached: 90, visible: 55, total: 182,
		},
		"generic": {
			input:    LegUsageInput{Evidence: legEvidence(legQ(800, true), legQ(500, true), legQ(200, true), legQ(100, true), legQ(0, false), legQ(1600, true)), ExcludeCacheRead: true, ExcludeCacheWrite: true},
			uncached: 800, visible: 500, total: 1600,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lu := DeriveLegUsage(tc.input)
			if lu.Source != LegUsageSourceProvider {
				t.Fatalf("source = %q, want provider (%+v)", lu.Source, lu)
			}
			wantQ(t, "InputUncached", lu.InputUncached, tc.uncached, true)
			wantQ(t, "OutputVisible", lu.OutputVisible, tc.visible, true)
			wantQ(t, "Reasoning", lu.Reasoning, 0, false)
			wantQ(t, "TotalTokens", lu.TotalTokens, tc.total, true)
			if lu.ConflictReason != "" || lu.InputSplitUnknown {
				t.Fatalf("unexpected conflict/marker: %+v", lu)
			}
			if name == "gemini" {
				// The grounded measure (cross-checked against the total
				// residual) derives tool tokens when thoughts are folded
				// into the visible slice.
				wantQ(t, "ToolTokens", lu.ToolTokens, 7, true)
			}
		})
	}
}

func TestDeriveLegUsage_UnknownCacheSplitBothCountersAbsent(t *testing.T) {
	t.Parallel()
	for name, total := range map[string]Quantity{"provider total": legQ(1500, true), "prompt+output": legQ(0, false)} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lu := DeriveLegUsage(LegUsageInput{
				Evidence:   legEvidence(legQ(1000, true), legQ(500, true), legQ(0, false), legQ(0, false), legQ(150, true), total),
				MappingRef: "openai.responses.v2",
			})
			if lu.Source != LegUsageSourceProvider {
				t.Fatalf("source = %q, want provider (%+v)", lu.Source, lu)
			}
			if !lu.InputSplitUnknown {
				t.Fatalf("InputSplitUnknown = false, want true (%+v)", lu)
			}
			wantQ(t, "InputUncached", lu.InputUncached, 0, false)
			wantQ(t, "CacheRead", lu.CacheRead, 0, false)
			wantQ(t, "CacheWrite", lu.CacheWrite, 0, false)
			wantQ(t, "OutputVisible", lu.OutputVisible, 350, true)
			// Known prompt+output is carried despite the unknown split.
			wantQ(t, "TotalTokens", lu.TotalTokens, 1500, true)
		})
	}
}

func TestDeriveLegUsage_TTLBreakdownMismatchFailsClosed(t *testing.T) {
	t.Parallel()
	ttlObs := func(mapping string, buckets ...metering.Measure) metering.Observation {
		return legProviderObs(mapping, 7, buckets...)
	}
	bucket := func(value int64, lifetime string) metering.Measure {
		return legMeasure(metering.ComponentCacheWriteInputToken, metering.DirectionInput, value, metering.Dimension{Name: "cache_lifetime", Value: lifetime})
	}
	anthropicEvidence := legEvidence(legQ(800, true), legQ(500, true), legQ(200, true), legQ(100, true), legQ(150, true), legQ(1300, true))
	cases := map[string]LegUsageInput{
		"anthropic full split mismatch": {
			Evidence: anthropicEvidence, MappingRef: "anthropic.messages.v2",
			Observations: []metering.Observation{ttlObs("anthropic.messages.v2", bucket(60, "5m"), bucket(30, "1h"))},
		},
		// Reviewer probe shape: generic cache_write=100 with only 5m=60
		// reported must not silently bill 60 and lose the other 40.
		"anthropic partial split mismatch": {
			Evidence: anthropicEvidence, MappingRef: "anthropic.messages.v2",
			Observations: []metering.Observation{ttlObs("anthropic.messages.v2", bucket(60, "5m"))},
		},
		"bedrock partial split mismatch": {
			Evidence:     legEvidence(legQ(800, true), legQ(500, true), legQ(200, true), legQ(100, true), legQ(0, false), legQ(1600, true)),
			MappingRef:   "bedrock.converse.v2",
			Observations: []metering.Observation{ttlObs("bedrock.converse.v2", bucket(60, "FIVE_MINUTES"))},
		},
		"openai partial split mismatch": {
			Evidence:     legEvidence(legQ(1000, true), legQ(500, true), legQ(200, true), legQ(100, true), legQ(150, true), legQ(1500, true)),
			MappingRef:   "openai.chat.v2",
			Observations: []metering.Observation{ttlObs("openai.chat.v2", bucket(60, "5m"))},
		},
		"gemini partial split mismatch": {
			Evidence:     legEvidence(legQ(120, true), legQ(55, true), legQ(30, true), legQ(100, true), legQ(10, true), legQ(182, true)),
			MappingRef:   "gemini.generate.v2",
			Observations: []metering.Observation{ttlObs("gemini.generate.v2", bucket(60, "5m"))},
		},
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			withoutLocal := DeriveLegUsage(in)
			if withoutLocal.Source != LegUsageSourceUnavailable || withoutLocal.ConflictReason != LegUsageConflictTTLBreakdown {
				t.Fatalf("without local = %+v, want unavailable with %q", withoutLocal, LegUsageConflictTTLBreakdown)
			}
			withLocalIn := in
			withLocalIn.Observations = append(append([]metering.Observation{}, in.Observations...), legLocalPair(321, 45)...)
			withLocal := DeriveLegUsage(withLocalIn)
			if withLocal.Source != LegUsageSourceEstimated || withLocal.ConflictReason != LegUsageConflictTTLBreakdown {
				t.Fatalf("with local = %+v, want estimated with %q", withLocal, LegUsageConflictTTLBreakdown)
			}
		})
	}

	// A single present bucket carrying the whole generic quantity is a
	// complete split in one bucket and stays provider usage.
	lu := DeriveLegUsage(LegUsageInput{
		Evidence:     anthropicEvidence,
		MappingRef:   "anthropic.messages.v2",
		Observations: []metering.Observation{ttlObs("anthropic.messages.v2", bucket(100, "5m"))},
	})
	if lu.Source != LegUsageSourceProvider {
		t.Fatalf("single-complete TTL split = %+v, want provider", lu)
	}
	wantQ(t, "CacheWrite", lu.CacheWrite, 0, false)
	wantQ(t, "CacheWrite5m", lu.CacheWrite5m, 100, true)
	wantQ(t, "CacheWrite1h", lu.CacheWrite1h, 0, false)
	wantQ(t, "TotalTokens", lu.TotalTokens, 1600, true)
	if lu.ConflictReason != "" {
		t.Fatalf("single-complete ConflictReason = %q, want empty (%+v)", lu.ConflictReason, lu)
	}
}

func TestDeriveLegUsage_PartialTTLWithoutGenericKeepsBucketWithDisposition(t *testing.T) {
	t.Parallel()
	bucket := func(value int64, lifetime string) metering.Measure {
		return legMeasure(metering.ComponentCacheWriteInputToken, metering.DirectionInput, value, metering.Dimension{Name: "cache_lifetime", Value: lifetime})
	}
	noGeneric := legEvidence(legQ(800, true), legQ(500, true), legQ(200, true), legQ(0, false), legQ(150, true), legQ(1300, true))
	lu := DeriveLegUsage(LegUsageInput{
		Evidence:     noGeneric,
		MappingRef:   "anthropic.messages.v2",
		Observations: []metering.Observation{legProviderObs("anthropic.messages.v2", 7, bucket(60, "5m"))},
	})
	if lu.Source != LegUsageSourceProvider {
		t.Fatalf("source = %q, want provider (%+v)", lu.Source, lu)
	}
	// The present bucket is kept; the missing bucket stays unavailable,
	// never a fabricated zero, and the carrier is stamped partial so the
	// present bucket is never priced as a complete split.
	wantQ(t, "CacheWrite", lu.CacheWrite, 0, false)
	wantQ(t, "CacheWrite5m", lu.CacheWrite5m, 60, true)
	wantQ(t, "CacheWrite1h", lu.CacheWrite1h, 0, false)
	wantQ(t, "TotalTokens", lu.TotalTokens, 0, false)
	if lu.ConflictReason != LegUsageConflictTTLPartial {
		t.Fatalf("ConflictReason = %q, want %q (%+v)", lu.ConflictReason, LegUsageConflictTTLPartial, lu)
	}

	// Both buckets present without a generic counter is a complete split
	// and carries no disposition.
	complete := DeriveLegUsage(LegUsageInput{
		Evidence:     noGeneric,
		MappingRef:   "anthropic.messages.v2",
		Observations: []metering.Observation{legProviderObs("anthropic.messages.v2", 7, bucket(60, "5m"), bucket(40, "1h"))},
	})
	if complete.Source != LegUsageSourceProvider || complete.ConflictReason != "" {
		t.Fatalf("complete split without generic = %+v, want clean provider", complete)
	}
	wantQ(t, "complete CacheWrite5m", complete.CacheWrite5m, 60, true)
	wantQ(t, "complete CacheWrite1h", complete.CacheWrite1h, 40, true)
	wantQ(t, "complete TotalTokens", complete.TotalTokens, 1600, true)
}

func TestDeriveLegUsage_GeminiAbsentReasoningUngroundedResidualFailsClosed(t *testing.T) {
	t.Parallel()
	// Reviewer probe shape: prompt=120, candidates=55, cacheRead=30,
	// total=182, reasoning absent. The positive residual (7) may be
	// unreported thoughts rather than tool tokens, so it must fail
	// closed instead of being attributed to ToolTokens.
	probe := legEvidence(legQ(120, true), legQ(55, true), legQ(30, true), legQ(0, false), legQ(0, false), legQ(182, true))
	withoutLocal := DeriveLegUsage(LegUsageInput{Evidence: probe, MappingRef: "gemini.generate.v2"})
	if withoutLocal.Source != LegUsageSourceUnavailable || withoutLocal.ConflictReason != LegUsageConflictToolResidual {
		t.Fatalf("without local = %+v, want unavailable with %q", withoutLocal, LegUsageConflictToolResidual)
	}
	wantQ(t, "ToolTokens", withoutLocal.ToolTokens, 0, false)
	withLocal := DeriveLegUsage(LegUsageInput{
		Evidence: probe, MappingRef: "gemini.generate.v2",
		Observations: legLocalPair(321, 45),
	})
	if withLocal.Source != LegUsageSourceEstimated || withLocal.ConflictReason != LegUsageConflictToolResidual {
		t.Fatalf("with local = %+v, want estimated with %q", withLocal, LegUsageConflictToolResidual)
	}

	// A real grounded measure pins the residual to tool tokens, so the
	// same probe shape stays provider usage.
	grounded := DeriveLegUsage(LegUsageInput{
		Evidence:     probe,
		MappingRef:   "gemini.generate.v2",
		Observations: []metering.Observation{legProviderObs("gemini.generate.v2", 5, legMeasure("grounded_tool_token", metering.DirectionInput, 7))},
	})
	if grounded.Source != LegUsageSourceProvider || grounded.ConflictReason != "" {
		t.Fatalf("grounded probe = %+v, want clean provider", grounded)
	}
	wantQ(t, "grounded OutputVisible", grounded.OutputVisible, 55, true)
	wantQ(t, "grounded Reasoning", grounded.Reasoning, 0, false)
	wantQ(t, "grounded ToolTokens", grounded.ToolTokens, 7, true)
	wantQ(t, "grounded TotalTokens", grounded.TotalTokens, 182, true)

	// A zero residual is forced: unreported thoughts and tool tokens
	// would both have to be zero, so absent reasoning stays provider.
	zeroResidual := DeriveLegUsage(LegUsageInput{
		Evidence:   legEvidence(legQ(120, true), legQ(55, true), legQ(30, true), legQ(0, false), legQ(0, false), legQ(175, true)),
		MappingRef: "gemini.generate.v2",
	})
	if zeroResidual.Source != LegUsageSourceProvider || zeroResidual.ConflictReason != "" {
		t.Fatalf("zero residual = %+v, want clean provider", zeroResidual)
	}
	wantQ(t, "zero-residual ToolTokens", zeroResidual.ToolTokens, 0, true)
	wantQ(t, "zero-residual TotalTokens", zeroResidual.TotalTokens, 175, true)
}

func TestLegProviderSourcesDeterministicOnSequenceTies(t *testing.T) {
	t.Parallel()
	var observations []metering.Observation
	wantOrder := []string{"a-stream/aaa", "a-stream/zzz", "b-stream/mid", "c-stream/mid"}
	for _, id := range []string{"c-stream/mid", "a-stream/zzz", "b-stream/mid", "a-stream/aaa"} {
		stream, key, _ := strings.Cut(id, "/")
		observations = append(observations, metering.Observation{
			Version: 2, ID: "obs-" + id, StreamID: stream, SourceEventKey: key,
			Sequence: 5, Revision: 1, Origin: metering.OriginProvider, MappingRef: "anthropic.messages.v2",
		})
	}
	for attempt := range 25 {
		sources := legProviderSources(observations)
		if len(sources) != len(wantOrder) {
			t.Fatalf("attempt %d: sources = %d, want %d", attempt, len(sources), len(wantOrder))
		}
		for i, want := range wantOrder {
			if got := sources[i].StreamID + "/" + sources[i].SourceEventKey; got != want {
				t.Fatalf("attempt %d: source[%d] = %q, want %q (order must not depend on map iteration)", attempt, i, got, want)
			}
		}
	}
}

func TestLegUsageValidationAndSeal(t *testing.T) {
	t.Parallel()
	callID := BillingCallID("bc_0123456789abcdef0123456789abcdef")
	base := testCallLegUsageRecord(callID, "b-leg-legusage")
	if _, err := base.Seal(); err != nil {
		t.Fatalf("baseline record seal: %v", err)
	}
	lu := LegUsage{
		Source: LegUsageSourceProvider, Family: "openai.chat.v2",
		InputUncached: legQ(600, true), CacheRead: legQ(200, true), TotalTokens: legQ(1500, true),
	}
	withLU := base
	withLU.LegUsage = &lu
	sealed, err := withLU.Seal()
	if err != nil {
		t.Fatalf("record with leg usage seal: %v", err)
	}
	if sealed.LegUsage == nil || sealed.LegUsage.Source != LegUsageSourceProvider {
		t.Fatalf("sealed leg usage = %+v", sealed.LegUsage)
	}
	// The additive carrier participates in replay identity: tampering with
	// quantities under the same key is a fingerprint conflict, while the
	// legacy no-carrier record keeps its historical fingerprint.
	if err := CheckCallLegUsageReplay(sealed, withLU); err == nil {
		t.Fatal("unsealed leg-usage record replayed against sealed record")
	}
	baselineSealed, err := base.Seal()
	if err != nil {
		t.Fatal(err)
	}
	again, err := base.Seal()
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckCallLegUsageReplay(baselineSealed, again); err != nil {
		t.Fatalf("legacy record without leg usage must still replay: %v", err)
	}
	bad := []LegUsage{
		{Source: "bogus", InputUncached: legQ(1, true)},
		{Source: LegUsageSourceProvider, InputUncached: Quantity{Value: -1, Present: true}},
		{Source: LegUsageSourceProvider, InputUncached: Quantity{Value: 5, Present: false}},
		{Source: LegUsageSourceProvider, ToolCalls: map[string]int64{"web_search": -1}},
		// TTL ownership: generic cache_write beside a TTL breakdown.
		{Source: LegUsageSourceProvider, CacheWrite: legQ(100, true), CacheWrite5m: legQ(60, true)},
		// Unknown-split marker beside a present uncached quantity.
		{Source: LegUsageSourceProvider, InputUncached: legQ(5, true), InputSplitUnknown: true},
	}
	for i, badLU := range bad {
		rec := base
		rec.LegUsage = &badLU
		if _, err := rec.Seal(); err == nil {
			t.Fatalf("bad leg usage %d sealed without error: %+v", i, badLU)
		}
	}
	// Clone owns the carrier, including the disposition fields.
	cloned := sealed.Clone()
	cloned.LegUsage.InputUncached.Value = 1
	if sealed.LegUsage.InputUncached.Value == 1 {
		t.Fatal("Clone shares LegUsage with the original")
	}
	marked := LegUsage{
		Source: LegUsageSourceEstimated, Family: LegUsageFamilyLocal,
		InputSplitUnknown: true, ConflictReason: LegUsageConflictCacheOverSubset,
		TotalTokens: legQ(1500, true),
	}
	markedRecord := base
	markedRecord.LegUsage = &marked
	markedSealed, err := markedRecord.Seal()
	if err != nil {
		t.Fatalf("record with conflict disposition seal: %v", err)
	}
	markedClone := markedSealed.Clone()
	if !markedClone.LegUsage.InputSplitUnknown || markedClone.LegUsage.ConflictReason != LegUsageConflictCacheOverSubset {
		t.Fatalf("Clone lost disposition fields: %+v", markedClone.LegUsage)
	}
	// The disposition participates in replay identity: clearing it under
	// the same key is a fingerprint conflict, not a silent replay.
	cleared := marked
	cleared.ConflictReason = ""
	clearedRecord := base
	clearedRecord.LegUsage = &cleared
	clearedSealed, err := clearedRecord.Seal()
	if err != nil {
		t.Fatal(err)
	}
	if markedSealed.Fingerprint == clearedSealed.Fingerprint {
		t.Fatal("ConflictReason does not participate in the fingerprint")
	}
	if err := CheckCallLegUsageReplay(markedSealed, clearedSealed); err == nil {
		t.Fatal("record with cleared conflict reason replayed against marked record")
	}
}
