package usageevidence

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

func legImageMeasure(direction metering.FlowDirection, value int64, dims ...metering.Dimension) metering.Measure {
	decimal := metering.Decimal{Coefficient: itoa(value)}
	return metering.Measure{
		Key:     metering.ComponentKey{Direction: direction, Component: metering.ComponentImage, Unit: metering.UnitImage, SchemaID: "test.schema.v1", Dimensions: dims},
		Value:   &decimal,
		Quality: metering.QualityObserved,
	}
}

func legOpenAITokenMeasures() []metering.Measure {
	return []metering.Measure{
		legMeasure(metering.ComponentInputToken, metering.DirectionInput, 1000),
		legMeasure(metering.ComponentOutputToken, metering.DirectionOutput, 500),
		legMeasure(metering.ComponentCacheReadInputToken, metering.DirectionInput, 200),
		legMeasure(metering.ComponentCacheWriteInputToken, metering.DirectionInput, 100),
		legMeasure(metering.ComponentReasoningOutputToken, metering.DirectionOutput, 150),
		legMeasure(metering.ComponentTotalToken, metering.DirectionNone, 1500),
	}
}

// Counted image units are a different unit from tokens: they ride the same
// provider observation but never enter the token totals. The carrier must
// surface them disjointly (image_in/image_out) while token normalization
// stays byte-identical to the no-image report.
func TestDeriveLegUsage_ImageCountsFromProviderObservation(t *testing.T) {
	t.Parallel()
	measures := append(legOpenAITokenMeasures(),
		legImageMeasure(metering.DirectionInput, 3),
		legImageMeasure(metering.DirectionOutput, 2),
	)
	obs := legProviderObs("openai.chat.v2", 9, measures...)
	lu := DeriveLegUsage(LegUsageInput{MappingRef: "openai.chat.v2", Observations: []metering.Observation{obs}})
	if lu.Source != LegUsageSourceProvider {
		t.Fatalf("source = %q, want provider (%+v)", lu.Source, lu)
	}
	wantQ(t, "InputUncached", lu.InputUncached, 700, true)
	wantQ(t, "TotalTokens", lu.TotalTokens, 1500, true)
	wantQ(t, CountedImageIn, lu.Counted[CountedImageIn], 3, true)
	wantQ(t, CountedImageOut, lu.Counted[CountedImageOut], 2, true)
	if lu.ConflictReason != "" {
		t.Fatalf("ConflictReason = %q, want empty", lu.ConflictReason)
	}
}

func TestDeriveLegUsage_ImageCountExplicitZeroStaysPresent(t *testing.T) {
	t.Parallel()
	measures := append(legOpenAITokenMeasures(), legImageMeasure(metering.DirectionInput, 0))
	obs := legProviderObs("openai.chat.v2", 9, measures...)
	lu := DeriveLegUsage(LegUsageInput{MappingRef: "openai.chat.v2", Observations: []metering.Observation{obs}})
	wantQ(t, CountedImageIn, lu.Counted[CountedImageIn], 0, true)
	wantQ(t, CountedImageOut, lu.Counted[CountedImageOut], 0, false)
}

func TestDeriveLegUsage_ImageCountsGemini(t *testing.T) {
	t.Parallel()
	obs := legProviderObs("gemini.generate.v2", 5,
		legMeasure("grounded_tool_token", metering.DirectionInput, 7),
		legImageMeasure(metering.DirectionInput, 4),
	)
	lu := DeriveLegUsage(LegUsageInput{
		Evidence:     legEvidence(legQ(120, true), legQ(55, true), legQ(30, true), legQ(0, false), legQ(10, true), legQ(182, true)),
		MappingRef:   "gemini.generate.v2",
		Observations: []metering.Observation{obs},
	})
	if lu.Source != LegUsageSourceProvider {
		t.Fatalf("source = %q, want provider (%+v)", lu.Source, lu)
	}
	wantQ(t, "ToolTokens", lu.ToolTokens, 7, true)
	wantQ(t, CountedImageIn, lu.Counted[CountedImageIn], 4, true)
	wantQ(t, CountedImageOut, lu.Counted[CountedImageOut], 0, false)
}

// A later provider source replaces the earlier image count wholesale, the
// same replacement rule as grounded tool tokens and TTL buckets: mixing
// snapshots would fabricate a count no single report stated.
func TestDeriveLegUsage_LaterImageCountSourceReplaces(t *testing.T) {
	t.Parallel()
	first := legProviderObs("openai.chat.v2", 1, append(legOpenAITokenMeasures(), legImageMeasure(metering.DirectionInput, 3))...)
	second := legProviderObs("openai.chat.v2", 2, append(legOpenAITokenMeasures(), legImageMeasure(metering.DirectionInput, 5))...)
	lu := DeriveLegUsage(LegUsageInput{MappingRef: "openai.chat.v2", Observations: []metering.Observation{first, second}})
	wantQ(t, CountedImageIn, lu.Counted[CountedImageIn], 5, true)
}

// Duplicate differing image counts inside one observation are a malformed
// report: derivation fails closed to the estimated/unavailable carrier with
// the conflict named, never picking one silently.
func TestDeriveLegUsage_ConflictingImageCountsFailClosed(t *testing.T) {
	t.Parallel()
	measures := append(legOpenAITokenMeasures(),
		legImageMeasure(metering.DirectionInput, 3),
		legImageMeasure(metering.DirectionInput, 4),
	)
	obs := legProviderObs("openai.chat.v2", 9, measures...)

	withLocal := DeriveLegUsage(LegUsageInput{
		MappingRef:   "openai.chat.v2",
		Observations: append([]metering.Observation{obs}, legLocalPair(321, 45)...),
	})
	if withLocal.Source != LegUsageSourceEstimated {
		t.Fatalf("source = %q, want estimated (%+v)", withLocal.Source, withLocal)
	}
	if withLocal.ConflictReason != LegUsageConflictMalformedMeasure {
		t.Fatalf("ConflictReason = %q, want %q", withLocal.ConflictReason, LegUsageConflictMalformedMeasure)
	}
	wantQ(t, CountedImageIn, withLocal.Counted[CountedImageIn], 0, false)

	withoutLocal := DeriveLegUsage(LegUsageInput{MappingRef: "openai.chat.v2", Observations: []metering.Observation{obs}})
	if withoutLocal.Source != LegUsageSourceUnavailable {
		t.Fatalf("source = %q, want unavailable (%+v)", withoutLocal.Source, withoutLocal)
	}
	if withoutLocal.ConflictReason != LegUsageConflictMalformedMeasure {
		t.Fatalf("ConflictReason = %q, want %q", withoutLocal.ConflictReason, LegUsageConflictMalformedMeasure)
	}
	wantQ(t, CountedImageIn, withoutLocal.Counted[CountedImageIn], 0, false)
}

// Dimensioned image measures (per-quality sub-counts) and wrong-unit image
// components are not the dimension-less counted total this carrier prices;
// like dimensioned grounded measures they are ignored, not summed and not
// a conflict. Only dimension-less UnitImage measures are extracted.
func TestDeriveLegUsage_DimensionedAndWrongUnitImageMeasuresIgnored(t *testing.T) {
	t.Parallel()
	wrongUnit := legMeasure(metering.ComponentImage, metering.DirectionInput, 9)
	measures := append(legOpenAITokenMeasures(),
		legImageMeasure(metering.DirectionInput, 9, metering.Dimension{Name: "quality", Value: "high"}),
		wrongUnit,
	)
	obs := legProviderObs("openai.chat.v2", 9, measures...)
	lu := DeriveLegUsage(LegUsageInput{MappingRef: "openai.chat.v2", Observations: []metering.Observation{obs}})
	if lu.Source != LegUsageSourceProvider {
		t.Fatalf("source = %q, want provider (%+v)", lu.Source, lu)
	}
	wantQ(t, CountedImageIn, lu.Counted[CountedImageIn], 0, false)
	wantQ(t, CountedImageOut, lu.Counted[CountedImageOut], 0, false)
	if lu.ConflictReason != "" {
		t.Fatalf("ConflictReason = %q, want empty", lu.ConflictReason)
	}
}

// The counted-image carrier extension is additive: records sealed before it
// (no image fields) keep their exact stored fingerprints. Golden values
// captured from the pre-extension canonical writer with a fixed call ID.
func TestLegUsageFingerprint_ImageFieldsAdditiveGolden(t *testing.T) {
	t.Parallel()
	callID := BillingCallID("bc_0123456789abcdef0123456789abcdef")

	withLeg := testCallLegUsageRecord(callID, "b-golden")
	withLeg.LegUsage = &LegUsage{
		Source: "provider", Family: "openai.chat.v2",
		InputUncached: Quantity{Value: 600, Present: true},
		CacheRead:     Quantity{Value: 200, Present: true},
		OutputVisible: Quantity{Value: 300, Present: true},
	}
	sealed, err := withLeg.Seal()
	if err != nil {
		t.Fatal(err)
	}
	const goldenWithLegUsage = "4efabba462c2769a5e069320ac3d252e5adc69aa7921df07a39e7793adaa4428"
	if sealed.Fingerprint != goldenWithLegUsage {
		t.Fatalf("pre-extension fingerprint changed:\n got %s\nwant %s", sealed.Fingerprint, goldenWithLegUsage)
	}

	bare := testCallLegUsageRecord(callID, "b-golden")
	sealedBare, err := bare.Seal()
	if err != nil {
		t.Fatal(err)
	}
	const goldenBare = "1923ae6550d38bbd4ec661521c2c3a2df95f73f3edb23b3cacf31676611e26cd"
	if sealedBare.Fingerprint != goldenBare {
		t.Fatalf("bare fingerprint changed:\n got %s\nwant %s", sealedBare.Fingerprint, goldenBare)
	}

	// Present counted dimensions participate in identity: priced evidence
	// must not collide with the same record lacking the counts, and an
	// explicit zero is distinct from absent. The per-modality fingerprint
	// tags are superseded by the unified counted section (#3403).
	withImages := testCallLegUsageRecord(callID, "b-golden")
	withImages.LegUsage = &LegUsage{
		Source: "provider", Family: "openai.chat.v2",
		InputUncached: Quantity{Value: 600, Present: true},
		CacheRead:     Quantity{Value: 200, Present: true},
		OutputVisible: Quantity{Value: 300, Present: true},
		Counted: map[string]Quantity{
			CountedImageIn:  {Value: 3, Present: true},
			CountedImageOut: {Value: 2, Present: true},
		},
	}
	sealedImages, err := withImages.Seal()
	if err != nil {
		t.Fatal(err)
	}
	if sealedImages.Fingerprint == sealed.Fingerprint {
		t.Fatal("image counts must participate in the fingerprint")
	}

	withZero := testCallLegUsageRecord(callID, "b-golden")
	withZero.LegUsage = &LegUsage{
		Source: "provider", Family: "openai.chat.v2",
		InputUncached: Quantity{Value: 600, Present: true},
		CacheRead:     Quantity{Value: 200, Present: true},
		OutputVisible: Quantity{Value: 300, Present: true},
		Counted: map[string]Quantity{
			CountedImageIn: {Value: 0, Present: true},
		},
	}
	sealedZero, err := withZero.Seal()
	if err != nil {
		t.Fatal(err)
	}
	if sealedZero.Fingerprint == sealed.Fingerprint {
		t.Fatal("explicit zero image count must differ from absent in the fingerprint")
	}
}

// A provider observation that reports only counted images (no token
// counters anywhere) is provider usage on its own: the counts must reach
// the carrier instead of being dropped to the estimated/unavailable
// fallback with an empty conflict reason.
func TestDeriveLegUsage_ImageOnlyProviderObservation(t *testing.T) {
	t.Parallel()
	obs := legProviderObs("openai.chat.v2", 9, legImageMeasure(metering.DirectionOutput, 2))
	lu := DeriveLegUsage(LegUsageInput{MappingRef: "openai.chat.v2", Observations: []metering.Observation{obs}})
	if lu.Source != LegUsageSourceProvider {
		t.Fatalf("source = %q, want provider (%+v)", lu.Source, lu)
	}
	wantQ(t, CountedImageOut, lu.Counted[CountedImageOut], 2, true)
	wantQ(t, CountedImageIn, lu.Counted[CountedImageIn], 0, false)
	wantQ(t, "InputUncached", lu.InputUncached, 0, false)
	wantQ(t, "OutputVisible", lu.OutputVisible, 0, false)
	wantQ(t, "TotalTokens", lu.TotalTokens, 0, false)
	if lu.ConflictReason != "" {
		t.Fatalf("ConflictReason = %q, want empty", lu.ConflictReason)
	}
}

// The image-only provider report wins over local boundary estimates: the
// reported counts price as provider usage, not as estimated text tokens.
func TestDeriveLegUsage_ImageOnlyWinsOverLocalEstimate(t *testing.T) {
	t.Parallel()
	obs := legProviderObs("openai.chat.v2", 9, legImageMeasure(metering.DirectionOutput, 2))
	lu := DeriveLegUsage(LegUsageInput{
		MappingRef:   "openai.chat.v2",
		Observations: append([]metering.Observation{obs}, legLocalPair(321, 45)...),
	})
	if lu.Source != LegUsageSourceProvider {
		t.Fatalf("source = %q, want provider (%+v)", lu.Source, lu)
	}
	wantQ(t, CountedImageOut, lu.Counted[CountedImageOut], 2, true)
	wantQ(t, "InputUncached", lu.InputUncached, 0, false)
}

// An explicit-zero-only image report with no token counters carries no
// billable quantity and must not suppress the local estimate: compatible
// producers that always emit input_image_count: 0 on text responses keep
// their estimated fallback.
func TestDeriveLegUsage_ZeroCountImageOnlyFallsBackToEstimate(t *testing.T) {
	t.Parallel()
	obs := legProviderObs("openai.chat.v2", 9, legImageMeasure(metering.DirectionInput, 0))
	lu := DeriveLegUsage(LegUsageInput{
		MappingRef:   "openai.chat.v2",
		Observations: append([]metering.Observation{obs}, legLocalPair(321, 45)...),
	})
	if lu.Source != LegUsageSourceEstimated {
		t.Fatalf("source = %q, want estimated (%+v)", lu.Source, lu)
	}
	wantQ(t, CountedImageIn, lu.Counted[CountedImageIn], 0, false)
	wantQ(t, "InputUncached", lu.InputUncached, 321, true)
}

// Gemini image-only: normalization must not fabricate a zero cache-read
// quantity when no Gemini scalar usage was reported at all.
func TestDeriveLegUsage_GeminiImageOnlyNoFabricatedCacheRead(t *testing.T) {
	t.Parallel()
	obs := legProviderObs("gemini.generate.v2", 5, legImageMeasure(metering.DirectionOutput, 1))
	lu := DeriveLegUsage(LegUsageInput{MappingRef: "gemini.generate.v2", Observations: []metering.Observation{obs}})
	if lu.Source != LegUsageSourceProvider {
		t.Fatalf("source = %q, want provider (%+v)", lu.Source, lu)
	}
	wantQ(t, CountedImageOut, lu.Counted[CountedImageOut], 1, true)
	wantQ(t, "CacheRead", lu.CacheRead, 0, false)
	wantQ(t, "TotalTokens", lu.TotalTokens, 0, false)
}

// Image-only provider normalization starts from an empty counter set: a
// non-provider V1 token projection must not leak into the provider leg.
func TestDeriveLegUsage_ImageOnlyIgnoresNonProviderV1Tokens(t *testing.T) {
	t.Parallel()
	obs := legProviderObs("openai.chat.v2", 9, legImageMeasure(metering.DirectionInput, 3))
	lu := DeriveLegUsage(LegUsageInput{
		Evidence: FinalBillingEvidence{
			InputTokens:  legQ(999, true),
			OutputTokens: legQ(888, true),
			Source:       EvidenceSourceLocalTokenizer,
		},
		MappingRef:   "openai.chat.v2",
		Observations: []metering.Observation{obs},
	})
	if lu.Source != LegUsageSourceProvider {
		t.Fatalf("source = %q, want provider (%+v)", lu.Source, lu)
	}
	wantQ(t, CountedImageIn, lu.Counted[CountedImageIn], 3, true)
	wantQ(t, "InputUncached", lu.InputUncached, 0, false)
	wantQ(t, "TotalTokens", lu.TotalTokens, 0, false)
}

func TestLegUsageValidation_NegativeImageCountRejected(t *testing.T) {
	t.Parallel()
	rec := testCallLegUsageRecord(BillingCallID("bc_0123456789abcdef0123456789abcdef"), "b-neg")
	rec.LegUsage = &LegUsage{
		Source: "provider",
		Counted: map[string]Quantity{
			CountedImageIn: {Value: -1, Present: true},
		},
	}
	if _, err := rec.Seal(); err == nil {
		t.Fatal("negative image_in must fail validation")
	}
}
