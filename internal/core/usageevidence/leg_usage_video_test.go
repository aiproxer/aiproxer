package usageevidence

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

func legVideoMeasure(direction metering.FlowDirection, unit string, coefficient string, scale uint8) metering.Measure {
	decimal := metering.Decimal{Coefficient: coefficient, Scale: scale}
	return metering.Measure{
		Key:     metering.ComponentKey{Direction: direction, Component: metering.ComponentVideo, Unit: unit, SchemaID: "test.schema.v1"},
		Value:   &decimal,
		Quality: metering.QualityObserved,
	}
}

// Video seconds and frames are two distinct counted units on the same
// component: integral seconds and integral frames both ride the provider
// observation disjointly from tokens and from each other.
func TestDeriveLegUsage_VideoSecondsAndFramesCarried(t *testing.T) {
	t.Parallel()
	measures := append(legOpenAITokenMeasures(),
		legVideoMeasure(metering.DirectionInput, metering.UnitSecond, "9", 0),
		legVideoMeasure(metering.DirectionOutput, metering.UnitSecond, "40", 1), // 4.0s
		legVideoMeasure(metering.DirectionInput, metering.UnitFrame, "240", 0),
		legVideoMeasure(metering.DirectionOutput, metering.UnitFrame, "120", 0),
	)
	obs := legProviderObs("openai.chat.v2", 9, measures...)
	lu := DeriveLegUsage(LegUsageInput{MappingRef: "openai.chat.v2", Observations: []metering.Observation{obs}})
	if lu.Source != LegUsageSourceProvider {
		t.Fatalf("source = %q, want provider (%+v)", lu.Source, lu)
	}
	wantQ(t, "TotalTokens", lu.TotalTokens, 1500, true)
	wantQ(t, CountedVideoInSeconds, lu.Counted[CountedVideoInSeconds], 9, true)
	wantQ(t, CountedVideoOutSeconds, lu.Counted[CountedVideoOutSeconds], 4, true)
	wantQ(t, CountedVideoInFrames, lu.Counted[CountedVideoInFrames], 240, true)
	wantQ(t, CountedVideoOutFrames, lu.Counted[CountedVideoOutFrames], 120, true)
	if lu.ConflictReason != "" {
		t.Fatalf("ConflictReason = %q, want empty", lu.ConflictReason)
	}
}

// Fractional video seconds stay evidence-only (skipped) like fractional
// audio seconds; frames are integral counts and always carry when present.
func TestDeriveLegUsage_VideoFractionalSecondsSkippedFramesUnaffected(t *testing.T) {
	t.Parallel()
	measures := append(legOpenAITokenMeasures(),
		legVideoMeasure(metering.DirectionInput, metering.UnitSecond, "95", 1), // 9.5s
		legVideoMeasure(metering.DirectionInput, metering.UnitFrame, "240", 0),
	)
	obs := legProviderObs("openai.chat.v2", 9, measures...)
	lu := DeriveLegUsage(LegUsageInput{MappingRef: "openai.chat.v2", Observations: []metering.Observation{obs}})
	if lu.Source != LegUsageSourceProvider {
		t.Fatalf("source = %q, want provider (%+v)", lu.Source, lu)
	}
	wantQ(t, CountedVideoInSeconds, lu.Counted[CountedVideoInSeconds], 0, false)
	wantQ(t, CountedVideoInFrames, lu.Counted[CountedVideoInFrames], 240, true)
	if lu.ConflictReason != "" {
		t.Fatalf("ConflictReason = %q, want empty", lu.ConflictReason)
	}
}

func TestDeriveLegUsage_VideoConflictsFailClosed(t *testing.T) {
	t.Parallel()
	dupFrames := legProviderObs("openai.chat.v2", 9, append(legOpenAITokenMeasures(),
		legVideoMeasure(metering.DirectionInput, metering.UnitFrame, "240", 0),
		legVideoMeasure(metering.DirectionInput, metering.UnitFrame, "241", 0),
	)...)
	failed := DeriveLegUsage(LegUsageInput{
		MappingRef:   "openai.chat.v2",
		Observations: append([]metering.Observation{dupFrames}, legLocalPair(321, 45)...),
	})
	if failed.Source != LegUsageSourceEstimated || failed.ConflictReason != LegUsageConflictMalformedMeasure {
		t.Fatalf("duplicate frames = %+v, want estimated with malformed conflict", failed)
	}
	wantQ(t, CountedVideoInFrames, failed.Counted[CountedVideoInFrames], 0, false)

	negSeconds := legProviderObs("openai.chat.v2", 9, append(legOpenAITokenMeasures(),
		legVideoMeasure(metering.DirectionOutput, metering.UnitSecond, "-4", 0),
	)...)
	negLU := DeriveLegUsage(LegUsageInput{MappingRef: "openai.chat.v2", Observations: []metering.Observation{negSeconds}})
	if negLU.Source == LegUsageSourceProvider {
		t.Fatalf("negative video seconds yielded provider usage: %+v", negLU)
	}
	wantQ(t, CountedVideoOutSeconds, negLU.Counted[CountedVideoOutSeconds], 0, false)
}

// A provider observation that reports only counted video units (no
// token counters) is provider usage on its own, like counted images
// and audio seconds: it normalizes from an empty counter set instead
// of falling back to the estimated carrier.
func TestDeriveLegUsage_VideoOnlyProviderObservation(t *testing.T) {
	t.Parallel()
	obs := legProviderObs("openai.chat.v2", 9,
		legVideoMeasure(metering.DirectionInput, metering.UnitSecond, "9", 0),
		legVideoMeasure(metering.DirectionOutput, metering.UnitFrame, "120", 0),
	)
	lu := DeriveLegUsage(LegUsageInput{MappingRef: "openai.chat.v2", Observations: []metering.Observation{obs}})
	if lu.Source != LegUsageSourceProvider || lu.ConflictReason != "" {
		t.Fatalf("source/conflict = %q/%q, want provider/empty (%+v)", lu.Source, lu.ConflictReason, lu)
	}
	wantQ(t, CountedVideoInSeconds, lu.Counted[CountedVideoInSeconds], 9, true)
	wantQ(t, CountedVideoOutFrames, lu.Counted[CountedVideoOutFrames], 120, true)
	wantQ(t, "InputUncached", lu.InputUncached, 0, false)
	wantQ(t, "TotalTokens", lu.TotalTokens, 0, false)

	// The Gemini normalizer accepts the same empty-counter shape without
	// fabricating a cache-read quantity.
	geminiObs := legProviderObs("gemini.generate.v2", 5,
		legVideoMeasure(metering.DirectionInput, metering.UnitSecond, "9", 0),
	)
	geminiLU := DeriveLegUsage(LegUsageInput{MappingRef: "gemini.generate.v2", Observations: []metering.Observation{geminiObs}})
	if geminiLU.Source != LegUsageSourceProvider || geminiLU.ConflictReason != "" {
		t.Fatalf("gemini video-only source/conflict = %q/%q, want provider/empty (%+v)", geminiLU.Source, geminiLU.ConflictReason, geminiLU)
	}
	wantQ(t, CountedVideoInSeconds, geminiLU.Counted[CountedVideoInSeconds], 9, true)
	wantQ(t, "CacheRead", geminiLU.CacheRead, 0, false)
	wantQ(t, "TotalTokens", geminiLU.TotalTokens, 0, false)

	// An explicit-zero-only video report carries no billable quantity:
	// it must not suppress the estimated fallback.
	zeroObs := legProviderObs("openai.chat.v2", 9,
		legVideoMeasure(metering.DirectionInput, metering.UnitSecond, "0", 0),
	)
	zeroLU := DeriveLegUsage(LegUsageInput{
		MappingRef:   "openai.chat.v2",
		Observations: append([]metering.Observation{zeroObs}, legLocalPair(321, 45)...),
	})
	if zeroLU.Source != LegUsageSourceEstimated || zeroLU.ConflictReason != "" {
		t.Fatalf("zero-only video source/conflict = %q/%q, want estimated/empty (%+v)", zeroLU.Source, zeroLU.ConflictReason, zeroLU)
	}
	wantQ(t, CountedVideoInSeconds, zeroLU.Counted[CountedVideoInSeconds], 0, false)
	wantQ(t, "InputUncached", zeroLU.InputUncached, 321, true)
}

// Counted video seconds share the audio canonical-identity rules: a
// duplicate that disagrees — integral or fractional — conflicts, equal
// fractional duplicates are one report, and a newer fractional report
// replaces a stale integral count wholesale.
func TestDeriveLegUsage_VideoSecondsDuplicateFractionalConflicts(t *testing.T) {
	t.Parallel()
	conflict := legProviderObs("openai.chat.v2", 9, append(legOpenAITokenMeasures(),
		legVideoMeasure(metering.DirectionInput, metering.UnitSecond, "12", 0),
		legVideoMeasure(metering.DirectionInput, metering.UnitSecond, "125", 1),
	)...)
	failed := DeriveLegUsage(LegUsageInput{
		MappingRef:   "openai.chat.v2",
		Observations: append([]metering.Observation{conflict}, legLocalPair(321, 45)...),
	})
	if failed.Source != LegUsageSourceEstimated || failed.ConflictReason != LegUsageConflictMalformedMeasure {
		t.Fatalf("integral+fractional duplicate = %+v, want estimated with malformed conflict", failed)
	}
	wantQ(t, CountedVideoInSeconds, failed.Counted[CountedVideoInSeconds], 0, false)

	sameFraction := legProviderObs("openai.chat.v2", 9, append(legOpenAITokenMeasures(),
		legVideoMeasure(metering.DirectionInput, metering.UnitSecond, "125", 1),
		legVideoMeasure(metering.DirectionInput, metering.UnitSecond, "1250", 2),
	)...)
	lu := DeriveLegUsage(LegUsageInput{MappingRef: "openai.chat.v2", Observations: []metering.Observation{sameFraction}})
	if lu.Source != LegUsageSourceProvider || lu.ConflictReason != "" {
		t.Fatalf("equal fractional duplicate = %+v, want provider without conflict", lu)
	}
	wantQ(t, CountedVideoInSeconds, lu.Counted[CountedVideoInSeconds], 0, false)
}

func TestDeriveLegUsage_VideoSecondsNewerFractionalReplacesStaleIntegral(t *testing.T) {
	t.Parallel()
	older := legProviderObs("openai.chat.v2", 9, append(legOpenAITokenMeasures(),
		legVideoMeasure(metering.DirectionInput, metering.UnitSecond, "12", 0),
	)...)
	older.StreamID, older.SourceEventKey, older.ID = "stream-older", "src-older", "obs-older"
	newer := legProviderObs("openai.chat.v2", 10, append(legOpenAITokenMeasures(),
		legVideoMeasure(metering.DirectionInput, metering.UnitSecond, "125", 1),
	)...)
	newer.StreamID, newer.SourceEventKey, newer.ID = "stream-newer", "src-newer", "obs-newer"
	lu := DeriveLegUsage(LegUsageInput{
		MappingRef:   "openai.chat.v2",
		Observations: []metering.Observation{older, newer},
	})
	if lu.Source != LegUsageSourceProvider || lu.ConflictReason != "" {
		t.Fatalf("source/conflict = %q/%q, want provider/empty (%+v)", lu.Source, lu.ConflictReason, lu)
	}
	wantQ(t, CountedVideoInSeconds, lu.Counted[CountedVideoInSeconds], 0, false)
	wantQ(t, "InputUncached", lu.InputUncached, 700, true)
}

// The per-modality "leg-usage-video" tag is superseded by the unified
// "leg-usage-counted" section (#3403): every counted dimension, video
// included, fingerprints as sorted key/value entries in one section.
func TestLegUsageFingerprint_CountedSectionVideoGolden(t *testing.T) {
	t.Parallel()
	callID := BillingCallID("bc_0123456789abcdef0123456789abcdef")
	rec := testCallLegUsageRecord(callID, "b-golden")
	rec.LegUsage = &LegUsage{
		Source: "provider", Family: "openai.chat.v2",
		InputUncached: Quantity{Value: 600, Present: true},
		CacheRead:     Quantity{Value: 200, Present: true},
		OutputVisible: Quantity{Value: 300, Present: true},
		Counted: map[string]Quantity{
			CountedImageIn:         {Value: 3, Present: true},
			CountedImageOut:        {Value: 2, Present: true},
			CountedAudioIn:         {Value: 12, Present: true},
			CountedAudioOut:        {Value: 7, Present: true},
			CountedVideoInFrames:   {Value: 240, Present: true},
			CountedVideoInSeconds:  {Value: 9, Present: true},
			CountedVideoOutSeconds: {Value: 4, Present: true},
			CountedVideoOutFrames:  {Value: 120, Present: true},
		},
	}
	sealed, err := rec.Seal()
	if err != nil {
		t.Fatal(err)
	}
	const goldenCountedAll = "3c4ed740704f290cdac1ed5c2043642cc6e1de8eac5d35c366571e3585db074c"
	if sealed.Fingerprint != goldenCountedAll {
		t.Fatalf("counted-section video fingerprint changed:\n got %s\nwant %s", sealed.Fingerprint, goldenCountedAll)
	}
}
