package usageevidence

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

// The counted fingerprint section writes entries in sorted-key order:
// building the same counted set in different insertion orders (and
// sealing repeatedly, to catch map-iteration flapping) must yield one
// fingerprint.
func TestLegUsageFingerprint_CountedOrderingIndependent(t *testing.T) {
	t.Parallel()
	callID := BillingCallID("bc_0123456789abcdef0123456789abcdef")
	seal := func(counted map[string]Quantity) string {
		rec := testCallLegUsageRecord(callID, "b-counted-order")
		rec.LegUsage = &LegUsage{
			Source: LegUsageSourceProvider, Family: "openai.chat.v2",
			Counted: counted,
		}
		sealed, err := rec.Seal()
		if err != nil {
			t.Fatal(err)
		}
		return sealed.Fingerprint
	}

	forward := make(map[string]Quantity)
	forward[CountedImageIn] = legQ(3, true)
	forward[CountedAudioIn] = legQ(12, true)
	forward[CountedVideoOutFrames] = legQ(120, true)

	reverse := make(map[string]Quantity)
	reverse[CountedVideoOutFrames] = legQ(120, true)
	reverse[CountedAudioIn] = legQ(12, true)
	reverse[CountedImageIn] = legQ(3, true)

	want := seal(forward)
	for attempt := range 25 {
		if got := seal(reverse); got != want {
			t.Fatalf("attempt %d: fingerprint = %s, want %s (map order leaked into fingerprint)", attempt, got, want)
		}
	}
}

// Counted validation mirrors ToolCalls: bounded cardinality, trimmed
// non-empty keys, and every entry a present non-negative quantity, so
// the canonical form is unique. Present-zero entries are legal.
func TestLegUsageCountedValidation(t *testing.T) {
	t.Parallel()
	callID := BillingCallID("bc_0123456789abcdef0123456789abcdef")
	seals := func(counted map[string]Quantity) bool {
		rec := testCallLegUsageRecord(callID, "b-counted-validation")
		rec.LegUsage = &LegUsage{
			Source:  LegUsageSourceProvider,
			Counted: counted,
		}
		_, err := rec.Seal()
		return err == nil
	}

	if !seals(map[string]Quantity{CountedImageIn: legQ(0, true)}) {
		t.Fatal("present-zero counted entry must seal")
	}
	if !seals(map[string]Quantity{"dim\uFFFD": legQ(1, true)}) {
		t.Fatal("valid UTF-8 replacement-char counted key must seal")
	}
	bad := map[string]map[string]Quantity{
		"absent entry":               {CountedImageIn: Quantity{Value: 0, Present: false}},
		"negative entry":             {CountedImageIn: legQ(-1, true)},
		"empty key":                  {"": legQ(1, true)},
		"blank key":                  {"  ": legQ(1, true)},
		"untrimmed key":              {" image_in": legQ(1, true)},
		"overlong key":               {strings.Repeat("k", 513): legQ(1, true)},
		"reserved token key":         {"input_uncached": legQ(1, true)},
		"reserved split-unknown key": {"input_uncached_split_unknown": legQ(1, true)},
		"tool_calls prefix key":      {"tool_calls.web_search": legQ(1, true)},
		"provider reported key":      {"provider_reported": legQ(1, true)},
		"colon key":                  {"a:b": legQ(1, true)},
		"slash key":                  {"a/b": legQ(1, true)},
		"internal space key":         {"a b": legQ(1, true)},
		"internal NBSP key":          {"a\u00a0b": legQ(1, true)},
		"internal em-space key":      {"a\u2003b": legQ(1, true)},
		"invalid UTF-8 key":          {"dim\xff": legQ(1, true)},
		"NUL key":                    {"a\x00b": legQ(1, true)},
		"control key":                {"a\x1fb": legQ(1, true)},
		"DEL key":                    {"a\x7fb": legQ(1, true)},
	}
	for name, counted := range bad {
		if seals(counted) {
			t.Fatalf("%s: invalid counted map sealed without error", name)
		}
	}
	for _, key := range []string{
		"input_uncached", "cache_read", "cache_write", "cache_write_5m",
		"cache_write_1h", "output_visible", "reasoning", "tool_tokens",
	} {
		if seals(map[string]Quantity{key: legQ(1, true)}) {
			t.Fatalf("reserved token counted key %q sealed without error", key)
		}
	}
	tooMany := make(map[string]Quantity, 65)
	for i := range 65 {
		tooMany[fmt.Sprintf("dim_%02d", i)] = legQ(1, true)
	}
	if seals(tooMany) {
		t.Fatal("65 counted dimensions sealed without error, want bound at 64")
	}
	atBound := make(map[string]Quantity, 64)
	for i := range 64 {
		atBound[fmt.Sprintf("dim_%02d", i)] = legQ(1, true)
	}
	if !seals(atBound) {
		t.Fatal("64 counted dimensions must seal")
	}
}

// Tool-call kinds are JSON map keys in the sealed carrier and stamp
// suffixes downstream, so Seal must reject the same malformed kinds
// rating rejects (internal whitespace, ':'/'/' delimiters, invalid
// UTF-8, control characters) instead of sealing a leg rating can
// never price. A plain kind still seals.
func TestLegUsage_ToolCallMalformedKindsRejectedAtSeal(t *testing.T) {
	t.Parallel()
	callID := BillingCallID("bc_0123456789abcdef0123456789abcdef")
	seals := func(kind string) bool {
		rec := testCallLegUsageRecord(callID, "b-tool-kind")
		rec.LegUsage = &LegUsage{
			Source:    LegUsageSourceProvider,
			ToolCalls: map[string]int64{kind: 1},
		}
		_, err := rec.Seal()
		return err == nil
	}

	if !seals("web_search") {
		t.Fatal("plain tool-call kind must seal")
	}
	for _, kind := range []string{
		"", " kind", "kind ", "a b", "a\u00a0b", "a\u2003b",
		"a:b", "a/b", "dim\xff", "a\x00b", "a\x1fb",
	} {
		if seals(kind) {
			t.Fatalf("malformed tool-call kind %q sealed without error", kind)
		}
	}
}

// A counted key accepted by Seal must survive JSON persistence with
// its identity intact: the sealed fingerprint is exact content
// identity, so a key that JSON encoding rewrites (invalid UTF-8
// becomes U+FFFD, collapsing distinct keys) must never seal.
func TestLegUsageCountedKeyRoundTripPreservesFingerprint(t *testing.T) {
	t.Parallel()
	rec := testCallLegUsageRecord(BillingCallID("bc_0123456789abcdef0123456789abcdef"), "b-counted-roundtrip")
	rec.LegUsage = &LegUsage{
		Source: LegUsageSourceProvider,
		Counted: map[string]Quantity{
			"dim\uFFFD": legQ(1, true),
			"image_in":  legQ(3, true),
		},
	}
	sealed, err := rec.Seal()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(sealed)
	if err != nil {
		t.Fatal(err)
	}
	var decoded CallLegUsageRecord
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	fp, err := decoded.SemanticFingerprint()
	if err != nil {
		t.Fatal(err)
	}
	if fp != sealed.Fingerprint {
		t.Fatalf("counted key identity lost in JSON round-trip: sealed %s, decoded %s", sealed.Fingerprint, fp)
	}
}

func TestLegUsageCloneDeepCopiesCounted(t *testing.T) {
	t.Parallel()
	rec := testCallLegUsageRecord(BillingCallID("bc_0123456789abcdef0123456789abcdef"), "b-counted-clone")
	rec.LegUsage = &LegUsage{
		Source: LegUsageSourceProvider,
		Counted: map[string]Quantity{
			CountedImageIn: legQ(3, true),
		},
	}
	sealed, err := rec.Seal()
	if err != nil {
		t.Fatal(err)
	}
	cloned := sealed.Clone()
	cloned.LegUsage.Counted[CountedImageIn] = legQ(99, true)
	cloned.LegUsage.Counted[CountedAudioIn] = legQ(5, true)
	if got := sealed.LegUsage.Counted[CountedImageIn]; got != legQ(3, true) {
		t.Fatalf("Clone shares Counted with the original: %v", got)
	}
	if _, ok := sealed.LegUsage.Counted[CountedAudioIn]; ok {
		t.Fatal("Clone shares Counted map with the original")
	}
}

// A present-but-negative counted measure on an otherwise counted-only
// report (no token counters anywhere) is a malformed counted report:
// derivation surfaces LegUsageConflictMalformedMeasure on the fallback
// carrier instead of silently falling back to estimated/unavailable
// with an empty conflict reason.
func TestDeriveLegUsage_NegativeCountedOnlySurfacesMalformedMeasure(t *testing.T) {
	t.Parallel()
	cases := map[string]metering.Measure{
		"image":       legImageMeasure(metering.DirectionInput, -3),
		"audio":       legAudioMeasure(metering.DirectionInput, "-5", 0),
		"audio frac":  legAudioMeasure(metering.DirectionInput, "-55", 1),
		"video sec":   legVideoMeasure(metering.DirectionOutput, metering.UnitSecond, "-4", 0),
		"video frame": legVideoMeasure(metering.DirectionInput, metering.UnitFrame, "-9", 0),
	}
	for name, measure := range cases {
		obs := legProviderObs("openai.chat.v2", 9, measure)

		withoutLocal := DeriveLegUsage(LegUsageInput{
			MappingRef:   "openai.chat.v2",
			Observations: []metering.Observation{obs},
		})
		if withoutLocal.Source != LegUsageSourceUnavailable || withoutLocal.ConflictReason != LegUsageConflictMalformedMeasure {
			t.Fatalf("%s: got %+v, want unavailable with %q", name, withoutLocal, LegUsageConflictMalformedMeasure)
		}
		if len(withoutLocal.Counted) != 0 {
			t.Fatalf("%s: fallback carrier carries counted %v", name, withoutLocal.Counted)
		}

		withLocal := DeriveLegUsage(LegUsageInput{
			MappingRef:   "openai.chat.v2",
			Observations: append([]metering.Observation{obs}, legLocalPair(321, 45)...),
		})
		if withLocal.Source != LegUsageSourceEstimated || withLocal.ConflictReason != LegUsageConflictMalformedMeasure {
			t.Fatalf("%s with local: got %+v, want estimated with %q", name, withLocal, LegUsageConflictMalformedMeasure)
		}
	}
}

// The unified carrier marshals counted dimensions under the single
// "counted" JSON object keyed by the former tag names, and omits the
// object entirely when no dimension was reported.
func TestLegUsageCountedJSONShape(t *testing.T) {
	t.Parallel()
	lu := LegUsage{
		Source: LegUsageSourceProvider,
		Counted: map[string]Quantity{
			CountedImageIn:  legQ(3, true),
			CountedAudioOut: legQ(7, true),
		},
	}
	raw, err := json.Marshal(lu)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"counted":{`, `"image_in":`, `"audio_out":`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("marshaled LegUsage %s missing %s", raw, want)
		}
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatal(err)
	}
	countedRaw, ok := top["counted"]
	if !ok {
		t.Fatalf("marshaled LegUsage %s missing top-level counted object", raw)
	}
	for _, legacy := range []string{
		"image_in", "image_out", "audio_in", "audio_out",
		"video_in_seconds", "video_out_seconds", "video_in_frames", "video_out_frames",
	} {
		if _, leaked := top[legacy]; leaked {
			t.Fatalf("counted dimension %q leaked as top-level field: %s", legacy, raw)
		}
	}
	var counted map[string]json.RawMessage
	if err := json.Unmarshal(countedRaw, &counted); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{CountedImageIn, CountedAudioOut} {
		if _, ok := counted[want]; !ok {
			t.Fatalf("counted object %s missing %q", countedRaw, want)
		}
	}

	bare, err := json.Marshal(LegUsage{Source: LegUsageSourceProvider})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(bare), "counted") {
		t.Fatalf("empty counted must be omitted: %s", bare)
	}
}

// A dimension-less measure whose component/unit pair has no counted
// descriptor row is ignored by the scanner dispatch default: it
// contributes no counted entry and no conflict, and token
// normalization is unaffected.
// Negative classification is by dimension origin, not by whether
// token counters accompany the report: a negative counted measure is
// a malformed counted measure with or without provider tokens, while
// a negative grounded-token measure (a token-counter extra) stays a
// negative counter.
func TestDeriveLegUsage_NegativeClassification(t *testing.T) {
	t.Parallel()
	withTokens := legProviderObs("openai.chat.v2", 9, append(legOpenAITokenMeasures(),
		legImageMeasure(metering.DirectionInput, -3),
	)...)
	lu := DeriveLegUsage(LegUsageInput{MappingRef: "openai.chat.v2", Observations: []metering.Observation{withTokens}})
	if lu.ConflictReason != LegUsageConflictMalformedMeasure {
		t.Fatalf("counted negative with tokens conflict = %q, want %q", lu.ConflictReason, LegUsageConflictMalformedMeasure)
	}

	groundedOnly := legProviderObs("openai.chat.v2", 9,
		legMeasure("grounded_tool_token", metering.DirectionInput, -3),
	)
	lu = DeriveLegUsage(LegUsageInput{MappingRef: "openai.chat.v2", Observations: []metering.Observation{groundedOnly}})
	if lu.ConflictReason != LegUsageConflictNegativeCounter {
		t.Fatalf("grounded-only negative conflict = %q, want %q", lu.ConflictReason, LegUsageConflictNegativeCounter)
	}
}

// A newer fractional seconds report clears the older integral count
// wholesale; when it was the only counted dimension, the carrier's
// canonical empty form is a nil map, not an empty non-nil one.
func TestDeriveLegUsage_FractionalNewerSourceClearsCountedToNil(t *testing.T) {
	t.Parallel()
	older := legProviderObs("openai.chat.v2", 9, append(legOpenAITokenMeasures(),
		legAudioMeasure(metering.DirectionInput, "12", 0),
	)...)
	older.StreamID, older.SourceEventKey, older.ID = "stream-older", "src-older", "obs-older"
	newer := legProviderObs("openai.chat.v2", 10, append(legOpenAITokenMeasures(),
		legAudioMeasure(metering.DirectionInput, "125", 1),
	)...)
	newer.StreamID, newer.SourceEventKey, newer.ID = "stream-newer", "src-newer", "obs-newer"
	lu := DeriveLegUsage(LegUsageInput{MappingRef: "openai.chat.v2", Observations: []metering.Observation{older, newer}})
	if lu.Counted != nil {
		t.Fatalf("counted after fractional replacement = %#v, want nil", lu.Counted)
	}
	wantQ(t, "InputUncached", lu.InputUncached, 700, true)
}

func TestDeriveLegUsage_UnlistedCountedComponentUnitIgnored(t *testing.T) {
	t.Parallel()
	page := metering.Decimal{Coefficient: "4"}
	seconds := metering.Decimal{Coefficient: "9"}
	measures := append(legOpenAITokenMeasures(),
		metering.Measure{
			Key:     metering.ComponentKey{Direction: metering.DirectionInput, Component: metering.ComponentDocument, Unit: metering.UnitPage, SchemaID: "test.schema.v1"},
			Value:   &page,
			Quality: metering.QualityObserved,
		},
		metering.Measure{
			Key:     metering.ComponentKey{Direction: metering.DirectionInput, Component: metering.ComponentImage, Unit: metering.UnitSecond, SchemaID: "test.schema.v1"},
			Value:   &seconds,
			Quality: metering.QualityObserved,
		},
	)
	obs := legProviderObs("openai.chat.v2", 9, measures...)
	lu := DeriveLegUsage(LegUsageInput{MappingRef: "openai.chat.v2", Observations: []metering.Observation{obs}})
	if lu.Source != LegUsageSourceProvider || lu.ConflictReason != "" || len(lu.Counted) != 0 {
		t.Fatalf("unlisted component/unit measures must be ignored: %+v", lu)
	}
	wantQ(t, "TotalTokens", lu.TotalTokens, 1500, true)
}
