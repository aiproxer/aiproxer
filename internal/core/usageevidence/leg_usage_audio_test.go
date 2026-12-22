package usageevidence

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

func legAudioMeasure(direction metering.FlowDirection, coefficient string, scale uint8) metering.Measure {
	decimal := metering.Decimal{Coefficient: coefficient, Scale: scale}
	return metering.Measure{
		Key:     metering.ComponentKey{Direction: direction, Component: metering.ComponentAudio, Unit: metering.UnitSecond, SchemaID: "test.schema.v1"},
		Value:   &decimal,
		Quality: metering.QualityObserved,
	}
}

// Integral audio seconds are a counted unit disjoint from tokens: they ride
// the provider observation and price per second without entering token
// totals. An integral-valued fractional lexeme (12.0) is the same count.
func TestDeriveLegUsage_AudioSecondsIntegralCarried(t *testing.T) {
	t.Parallel()
	measures := append(legOpenAITokenMeasures(),
		legAudioMeasure(metering.DirectionInput, "12", 0),
		legAudioMeasure(metering.DirectionOutput, "70", 1), // 7.0 seconds
	)
	obs := legProviderObs("openai.chat.v2", 9, measures...)
	lu := DeriveLegUsage(LegUsageInput{MappingRef: "openai.chat.v2", Observations: []metering.Observation{obs}})
	if lu.Source != LegUsageSourceProvider {
		t.Fatalf("source = %q, want provider (%+v)", lu.Source, lu)
	}
	wantQ(t, "InputUncached", lu.InputUncached, 700, true)
	wantQ(t, "TotalTokens", lu.TotalTokens, 1500, true)
	wantQ(t, CountedAudioIn, lu.Counted[CountedAudioIn], 12, true)
	wantQ(t, CountedAudioOut, lu.Counted[CountedAudioOut], 7, true)
	if lu.ConflictReason != "" {
		t.Fatalf("ConflictReason = %q, want empty", lu.ConflictReason)
	}
}

// A truly fractional second report (12.5) has no integer carrier quantity:
// the measure stays evidence-only and is skipped, while the token counters
// keep their exact provider billing. Falling the whole leg back to
// estimated tokens over a fractional duration would misprice known tokens.
func TestDeriveLegUsage_AudioSecondsFractionalSkippedTokensUnaffected(t *testing.T) {
	t.Parallel()
	measures := append(legOpenAITokenMeasures(),
		legAudioMeasure(metering.DirectionInput, "125", 1), // 12.5 seconds
		legAudioMeasure(metering.DirectionOutput, "7", 0),
	)
	obs := legProviderObs("openai.chat.v2", 9, measures...)
	lu := DeriveLegUsage(LegUsageInput{MappingRef: "openai.chat.v2", Observations: []metering.Observation{obs}})
	if lu.Source != LegUsageSourceProvider {
		t.Fatalf("source = %q, want provider (%+v)", lu.Source, lu)
	}
	wantQ(t, "InputUncached", lu.InputUncached, 700, true)
	wantQ(t, CountedAudioIn, lu.Counted[CountedAudioIn], 0, false)
	wantQ(t, CountedAudioOut, lu.Counted[CountedAudioOut], 7, true)
	if lu.ConflictReason != "" {
		t.Fatalf("ConflictReason = %q, want empty", lu.ConflictReason)
	}
}

func TestDeriveLegUsage_AudioSecondsGeminiAndConflicts(t *testing.T) {
	t.Parallel()
	// Gemini normalization carries the counted seconds too.
	obs := legProviderObs("gemini.generate.v2", 5,
		legMeasure("grounded_tool_token", metering.DirectionInput, 7),
		legAudioMeasure(metering.DirectionInput, "9", 0),
	)
	lu := DeriveLegUsage(LegUsageInput{
		Evidence:     legEvidence(legQ(120, true), legQ(55, true), legQ(30, true), legQ(0, false), legQ(10, true), legQ(182, true)),
		MappingRef:   "gemini.generate.v2",
		Observations: []metering.Observation{obs},
	})
	if lu.Source != LegUsageSourceProvider {
		t.Fatalf("source = %q, want provider (%+v)", lu.Source, lu)
	}
	wantQ(t, CountedAudioIn, lu.Counted[CountedAudioIn], 9, true)

	// Duplicate differing integral seconds in one report fail closed.
	dup := legProviderObs("openai.chat.v2", 9, append(legOpenAITokenMeasures(),
		legAudioMeasure(metering.DirectionInput, "12", 0),
		legAudioMeasure(metering.DirectionInput, "13", 0),
	)...)
	failed := DeriveLegUsage(LegUsageInput{
		MappingRef:   "openai.chat.v2",
		Observations: append([]metering.Observation{dup}, legLocalPair(321, 45)...),
	})
	if failed.Source != LegUsageSourceEstimated || failed.ConflictReason != LegUsageConflictMalformedMeasure {
		t.Fatalf("duplicate seconds = %+v, want estimated with malformed conflict", failed)
	}
	wantQ(t, CountedAudioIn, failed.Counted[CountedAudioIn], 0, false)

	// A negative integral count is a malformed provider report, not a skip.
	neg := legProviderObs("openai.chat.v2", 9, append(legOpenAITokenMeasures(),
		legAudioMeasure(metering.DirectionInput, "-5", 0),
	)...)
	negLU := DeriveLegUsage(LegUsageInput{MappingRef: "openai.chat.v2", Observations: []metering.Observation{neg}})
	if negLU.Source == LegUsageSourceProvider {
		t.Fatalf("negative seconds yielded provider usage: %+v", negLU)
	}
	wantQ(t, CountedAudioIn, negLU.Counted[CountedAudioIn], 0, false)
}

// The per-modality "leg-usage-audio" tag is superseded by the unified
// "leg-usage-counted" section (#3403): counted dimensions fingerprint as
// sorted key/value entries, and records without counted dimensions keep
// their pre-counted fingerprints (see the image golden).
func TestLegUsageFingerprint_CountedSectionGolden(t *testing.T) {
	t.Parallel()
	callID := BillingCallID("bc_0123456789abcdef0123456789abcdef")
	counted := func(entries map[string]Quantity) CallLegUsageRecord {
		rec := testCallLegUsageRecord(callID, "b-golden")
		rec.LegUsage = &LegUsage{
			Source: "provider", Family: "openai.chat.v2",
			InputUncached: Quantity{Value: 600, Present: true},
			CacheRead:     Quantity{Value: 200, Present: true},
			OutputVisible: Quantity{Value: 300, Present: true},
			Counted:       entries,
		}
		return rec
	}

	// Single-modality counted record.
	single, err := counted(map[string]Quantity{
		CountedImageIn:  {Value: 3, Present: true},
		CountedImageOut: {Value: 2, Present: true},
	}).Seal()
	if err != nil {
		t.Fatal(err)
	}
	const goldenCountedImages = "e6e132f5cb216f9fcc8daa7f4cf340e597f29853038c26ae1a196d94b99ff755"
	if single.Fingerprint != goldenCountedImages {
		t.Fatalf("counted-section fingerprint changed:\n got %s\nwant %s", single.Fingerprint, goldenCountedImages)
	}

	// Multi-modality counted record.
	multi, err := counted(map[string]Quantity{
		CountedImageIn:  {Value: 3, Present: true},
		CountedImageOut: {Value: 2, Present: true},
		CountedAudioIn:  {Value: 12, Present: true},
	}).Seal()
	if err != nil {
		t.Fatal(err)
	}
	const goldenCountedMulti = "9941155a5e8e525fd109ad965ccccdf3a8e54a1c9c3cac015a97a833b2ba1677"
	if multi.Fingerprint != goldenCountedMulti {
		t.Fatalf("multi-modality counted fingerprint changed:\n got %s\nwant %s", multi.Fingerprint, goldenCountedMulti)
	}
	if multi.Fingerprint == single.Fingerprint {
		t.Fatal("audio seconds must participate in the counted fingerprint")
	}
}

// Negative fractional, unparseable, and overflowing counted audio reports
// are corrupt provider reports: derivation fails closed to the estimated
// leg with a conflict reason, exactly as the token and image counters do,
// instead of silently skipping the measure and billing provider tokens.
func TestDeriveLegUsage_AudioSecondsMalformedNegativeOverflowFailClosed(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		coefficient string
		scale       uint8
		wantReason  string
	}{
		{"negative fractional", "-55", 1, LegUsageConflictMalformedMeasure},
		{"negative sub-second", "-5", 1, LegUsageConflictMalformedMeasure},
		{"negative integral-valued", "-50", 1, LegUsageConflictMalformedMeasure},
		{"unparseable coefficient", "abc", 0, LegUsageConflictMalformedMeasure},
		{"empty coefficient", "", 0, LegUsageConflictMalformedMeasure},
		{"scaled overflow", "999999999999999999990", 1, LegUsageConflictCheckedSumOverflow},
		{"integral overflow", "99999999999999999999", 0, LegUsageConflictCheckedSumOverflow},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			measures := append(legOpenAITokenMeasures(),
				legAudioMeasure(metering.DirectionInput, tc.coefficient, tc.scale),
			)
			obs := legProviderObs("openai.chat.v2", 9, measures...)
			lu := DeriveLegUsage(LegUsageInput{
				MappingRef:   "openai.chat.v2",
				Observations: append([]metering.Observation{obs}, legLocalPair(321, 45)...),
			})
			if lu.Source != LegUsageSourceEstimated || lu.ConflictReason != tc.wantReason {
				t.Fatalf("source/conflict = %q/%q, want estimated/%q (%+v)", lu.Source, lu.ConflictReason, tc.wantReason, lu)
			}
			wantQ(t, CountedAudioIn, lu.Counted[CountedAudioIn], 0, false)
		})
	}
}

// Exact integer values are counted at any scale: the classifier works on
// the decimal string, so a coefficient that overflows int64 before the
// scale is divided out (12 followed by 18 zeros at scale 18) still
// yields its exact small integer, and signed or zero-padded spellings
// keep the readings ParseInt gave them for token counters.
func TestDeriveLegUsage_AudioSecondsHighScaleIntegral(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		coefficient string
		scale       uint8
		want        int64
	}{
		{"scale 18 exact", "12000000000000000000", 18, 12},
		{"zero at scale 19", "0", 19, 0},
		{"signed", "+12", 0, 12},
		{"zero padded", "00012", 0, 12},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			measures := append(legOpenAITokenMeasures(),
				legAudioMeasure(metering.DirectionInput, tc.coefficient, tc.scale),
			)
			obs := legProviderObs("openai.chat.v2", 9, measures...)
			lu := DeriveLegUsage(LegUsageInput{MappingRef: "openai.chat.v2", Observations: []metering.Observation{obs}})
			if lu.Source != LegUsageSourceProvider || lu.ConflictReason != "" {
				t.Fatalf("source/conflict = %q/%q, want provider/empty (%+v)", lu.Source, lu.ConflictReason, lu)
			}
			wantQ(t, CountedAudioIn, lu.Counted[CountedAudioIn], tc.want, true)
		})
	}
}

// Duplicate audio measures in one observation conflict on their canonical
// decimal value, integral or fractional: 12 and 12.5 disagree even though
// the fractional report has no carrier quantity, while 12.5 and 12.50
// are the same report and stay evidence-only.
func TestDeriveLegUsage_AudioSecondsDuplicateFractionalConflicts(t *testing.T) {
	t.Parallel()
	conflict := legProviderObs("openai.chat.v2", 9, append(legOpenAITokenMeasures(),
		legAudioMeasure(metering.DirectionInput, "12", 0),
		legAudioMeasure(metering.DirectionInput, "125", 1),
	)...)
	failed := DeriveLegUsage(LegUsageInput{
		MappingRef:   "openai.chat.v2",
		Observations: append([]metering.Observation{conflict}, legLocalPair(321, 45)...),
	})
	if failed.Source != LegUsageSourceEstimated || failed.ConflictReason != LegUsageConflictMalformedMeasure {
		t.Fatalf("integral+fractional duplicate = %+v, want estimated with malformed conflict", failed)
	}
	wantQ(t, CountedAudioIn, failed.Counted[CountedAudioIn], 0, false)

	sameFraction := legProviderObs("openai.chat.v2", 9, append(legOpenAITokenMeasures(),
		legAudioMeasure(metering.DirectionInput, "125", 1),
		legAudioMeasure(metering.DirectionInput, "1250", 2),
	)...)
	lu := DeriveLegUsage(LegUsageInput{MappingRef: "openai.chat.v2", Observations: []metering.Observation{sameFraction}})
	if lu.Source != LegUsageSourceProvider || lu.ConflictReason != "" {
		t.Fatalf("equal fractional duplicate = %+v, want provider without conflict", lu)
	}
	wantQ(t, CountedAudioIn, lu.Counted[CountedAudioIn], 0, false)
}

// A newer provider source replaces the older report wholesale per
// direction: when the newer source reports a fractional duration, the
// stale integral count from the older source must not survive to be
// billed.
func TestDeriveLegUsage_AudioSecondsNewerFractionalReplacesStaleIntegral(t *testing.T) {
	t.Parallel()
	older := legProviderObs("openai.chat.v2", 9, append(legOpenAITokenMeasures(),
		legAudioMeasure(metering.DirectionInput, "12", 0),
	)...)
	older.StreamID, older.SourceEventKey, older.ID = "stream-older", "src-older", "obs-older"
	newer := legProviderObs("openai.chat.v2", 10, append(legOpenAITokenMeasures(),
		legAudioMeasure(metering.DirectionInput, "125", 1),
	)...)
	newer.StreamID, newer.SourceEventKey, newer.ID = "stream-newer", "src-newer", "obs-newer"
	lu := DeriveLegUsage(LegUsageInput{
		MappingRef:   "openai.chat.v2",
		Observations: []metering.Observation{older, newer},
	})
	if lu.Source != LegUsageSourceProvider || lu.ConflictReason != "" {
		t.Fatalf("source/conflict = %q/%q, want provider/empty (%+v)", lu.Source, lu.ConflictReason, lu)
	}
	wantQ(t, CountedAudioIn, lu.Counted[CountedAudioIn], 0, false)
	wantQ(t, "InputUncached", lu.InputUncached, 700, true)
}

// A provider observation carrying only counted audio seconds (no token
// counters) still derives a provider leg: the counted seconds are
// billable quantities even when no token counter was reported.
func TestDeriveLegUsage_AudioOnlyProviderObservation(t *testing.T) {
	t.Parallel()
	obs := legProviderObs("openai.chat.v2", 9,
		legAudioMeasure(metering.DirectionInput, "12", 0),
		legAudioMeasure(metering.DirectionOutput, "7", 0),
	)
	lu := DeriveLegUsage(LegUsageInput{MappingRef: "openai.chat.v2", Observations: []metering.Observation{obs}})
	if lu.Source != LegUsageSourceProvider || lu.ConflictReason != "" {
		t.Fatalf("source/conflict = %q/%q, want provider/empty (%+v)", lu.Source, lu.ConflictReason, lu)
	}
	wantQ(t, CountedAudioIn, lu.Counted[CountedAudioIn], 12, true)
	wantQ(t, CountedAudioOut, lu.Counted[CountedAudioOut], 7, true)
	wantQ(t, "InputUncached", lu.InputUncached, 0, false)
	wantQ(t, "TotalTokens", lu.TotalTokens, 0, false)

	// The Gemini normalizer accepts the same empty-counter shape: no
	// token identity is fabricated beyond its documented zero cache
	// read, and the counted seconds survive.
	geminiObs := legProviderObs("gemini.generate.v2", 5,
		legAudioMeasure(metering.DirectionInput, "9", 0),
	)
	geminiLU := DeriveLegUsage(LegUsageInput{MappingRef: "gemini.generate.v2", Observations: []metering.Observation{geminiObs}})
	if geminiLU.Source != LegUsageSourceProvider || geminiLU.ConflictReason != "" {
		t.Fatalf("gemini audio-only source/conflict = %q/%q, want provider/empty (%+v)", geminiLU.Source, geminiLU.ConflictReason, geminiLU)
	}
	wantQ(t, CountedAudioIn, geminiLU.Counted[CountedAudioIn], 9, true)
	wantQ(t, "InputUncached", geminiLU.InputUncached, 0, false)
	wantQ(t, "TotalTokens", geminiLU.TotalTokens, 0, false)

	// An explicit-zero-only audio report carries no billable quantity:
	// it must not suppress the estimated fallback, because compatible
	// producers may always emit a zero count on text responses whose
	// token usage is missing.
	zeroObs := legProviderObs("openai.chat.v2", 9,
		legAudioMeasure(metering.DirectionInput, "0", 0),
	)
	zeroLU := DeriveLegUsage(LegUsageInput{
		MappingRef:   "openai.chat.v2",
		Observations: append([]metering.Observation{zeroObs}, legLocalPair(321, 45)...),
	})
	if zeroLU.Source != LegUsageSourceEstimated || zeroLU.ConflictReason != "" {
		t.Fatalf("zero-only audio source/conflict = %q/%q, want estimated/empty (%+v)", zeroLU.Source, zeroLU.ConflictReason, zeroLU)
	}
	wantQ(t, CountedAudioIn, zeroLU.Counted[CountedAudioIn], 0, false)
	wantQ(t, "InputUncached", zeroLU.InputUncached, 321, true)
}
