package usageevidence

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

// LegUsageSource values for the disjoint per-B-leg usage carrier.
const (
	LegUsageSourceProvider    = "provider"
	LegUsageSourceEstimated   = "estimated"
	LegUsageSourceUnavailable = "unavailable"
)

// LegUsageFamilyGeneric names quantities derived from the canonical counters
// and their declared input-exclusion flags rather than a named family mapping.
const LegUsageFamilyGeneric = "canonical"

// LegUsageFamilyLocal names quantities promoted from local boundary
// observations when no provider usage survived.
const LegUsageFamilyLocal = "local_boundary"

// Counted keys name the non-token counted dimensions carried in
// LegUsage.Counted. The strings are the former per-dimension JSON tag
// names, unchanged, and mirror the enterprise rating counted keys.
const (
	CountedImageIn         = "image_in"
	CountedImageOut        = "image_out"
	CountedAudioIn         = "audio_in"
	CountedAudioOut        = "audio_out"
	CountedVideoInSeconds  = "video_in_seconds"
	CountedVideoOutSeconds = "video_out_seconds"
	CountedVideoInFrames   = "video_in_frames"
	CountedVideoOutFrames  = "video_out_frames"
)

// reservedCountedKeys is the flat stamp namespace downstream
// billing writes token quantities into: the token quantity names
// plus the split-unknown and provider-reported stamps. A Counted
// key in this set, or under the tool_calls. prefix those stamps also
// use, would collide in that flat map and in generic counted
// pricing, so validation rejects it. metering has no constants for
// this stamp namespace (its Component* names, such as input_token and
// cache_read_input_token, differ), so the carrier uses literals
// mirroring the stamps. This set is the single source for the
// reservation: consumers classify counted keys through
// ClassifyCountedKey instead of mirroring it.
var reservedCountedKeys = map[string]struct{}{
	"input_uncached":               {},
	"cache_read":                   {},
	"cache_write":                  {},
	"cache_write_5m":               {},
	"cache_write_1h":               {},
	"output_visible":               {},
	"reasoning":                    {},
	"tool_tokens":                  {},
	"provider_reported":            {},
	"input_uncached_split_unknown": {},
}

func isReservedCountedKey(key string) bool {
	if strings.HasPrefix(key, "tool_calls.") {
		return true
	}
	_, ok := reservedCountedKeys[key]
	return ok
}

// CountedKeyProblem classifies a counted-dimension key for validation.
type CountedKeyProblem int

const (
	CountedKeyOK CountedKeyProblem = iota
	CountedKeyMalformed
	CountedKeyReserved
)

// ClassifyCountedKey reports whether key is usable as a counted
// dimension: malformed when it is empty, not valid UTF-8, or contains
// whitespace, a control character, or a ':' or '/' delimiter;
// reserved when it collides with the flat token/tool-call stamp
// namespace. Valid UTF-8 matters because counted keys are JSON map
// keys in the sealed carrier: encoding/json rewrites invalid bytes
// to U+FFFD, collapsing distinct keys and orphaning the fingerprint.
// Callers map each problem to their own error contract.
func ClassifyCountedKey(key string) CountedKeyProblem {
	if !countedKeySyntaxValid(key) {
		return CountedKeyMalformed
	}
	if isReservedCountedKey(key) {
		return CountedKeyReserved
	}
	return CountedKeyOK
}

func countedKeySyntaxValid(key string) bool {
	if key == "" || !utf8.ValidString(key) {
		return false
	}
	for _, r := range key {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r == ':' || r == '/' {
			return false
		}
	}
	return true
}

// ConflictReason values mark a provider report that failed closed during
// normalization instead of silently downgrading to an estimate. The reason
// rides the estimated/unavailable fallback LegUsage so Phase 3+ can refuse
// or reprice it explicitly rather than treating it as ordinary missing
// usage. An empty reason means no provider report was rejected (including
// legitimate estimated fallbacks for absent provider evidence).
const (
	LegUsageConflictCacheOverSubset    = "provider_cache_over_subset"
	LegUsageConflictReasoningOverrun   = "provider_reasoning_overrun"
	LegUsageConflictTotalMismatch      = "provider_total_mismatch"
	LegUsageConflictNegativeCounter    = "provider_negative_counter"
	LegUsageConflictTTLBreakdown       = "provider_ttl_breakdown_mismatch"
	LegUsageConflictTTLPartial         = "provider_ttl_breakdown_partial"
	LegUsageConflictToolResidual       = "provider_tool_residual_ambiguous"
	LegUsageConflictCheckedSumOverflow = "provider_checked_sum_overflow"
	LegUsageConflictMalformedMeasure   = "provider_malformed_measure"
)

// LegUsage is the money-free, pairwise-disjoint usage quantity set for one
// final B-leg outcome (Phase 2, #3212). Each quantity is presence-aware: an
// absent quantity is unavailable, never an observed zero. CacheWrite and
// the CacheWrite5m/CacheWrite1h TTL breakdowns are ownership-exclusive:
// when a provider reports a TTL split, CacheWrite is absent and the TTL
// sum is the generic cache-write quantity, so no token can be priced twice.
// ToolTokens carries Gemini grounded-tool tokens (tokens, not calls);
// ToolCalls carries provider-hosted tool-call counts by kind (for example
// Anthropic server tools). TotalTokens is the provider total when it was
// validated against the disjoint parts, or the disjoint sum itself for
// families whose legacy total counter does not cover cache quantities
// (Anthropic, Bedrock). InputSplitUnknown marks inclusive reports whose
// prompt total is known but whose cache split is not, leaving
// InputUncached unavailable while TotalTokens still carries prompt+output.
// ConflictReason surfaces a provider report rejected during normalization;
// it is empty for provider usage and for legitimate missing-evidence
// estimates, with one exception: a partial TTL split retained on a
// provider carrier (generic cache-write absent, exactly one TTL bucket
// present) carries LegUsageConflictTTLPartial so downstream pricing never
// treats the present bucket as a complete cache-write split.
type LegUsage struct {
	Source        string           `json:"usage_source"`
	Family        string           `json:"family,omitempty"`
	InputUncached Quantity         `json:"input_uncached"`
	CacheRead     Quantity         `json:"cache_read"`
	CacheWrite    Quantity         `json:"cache_write"`
	CacheWrite5m  Quantity         `json:"cache_write_5m"`
	CacheWrite1h  Quantity         `json:"cache_write_1h"`
	OutputVisible Quantity         `json:"output_visible"`
	Reasoning     Quantity         `json:"reasoning"`
	ToolTokens    Quantity         `json:"tool_tokens"`
	ToolCalls     map[string]int64 `json:"tool_calls,omitempty"`
	// Counted carries the non-token counted dimensions (images, audio
	// seconds, video seconds/frames, and future counted units) keyed by
	// the Counted* constants. Every entry is a present quantity; an
	// absent key means the dimension was not reported.
	Counted           map[string]Quantity `json:"counted,omitempty"`
	TotalTokens       Quantity            `json:"total_tokens"`
	InputSplitUnknown bool                `json:"input_split_unknown,omitempty"`
	ConflictReason    string              `json:"conflict_reason,omitempty"`
}

func validateLegUsage(lu *LegUsage) error {
	if lu == nil {
		return nil
	}
	switch lu.Source {
	case LegUsageSourceProvider, LegUsageSourceEstimated, LegUsageSourceUnavailable:
	default:
		return fmt.Errorf("%w: invalid leg usage source %q", ErrInvalidRecord, lu.Source)
	}
	if lu.Family != strings.TrimSpace(lu.Family) || len(lu.Family) > 512 {
		return fmt.Errorf("%w: invalid leg usage family", ErrInvalidRecord)
	}
	if lu.ConflictReason != strings.TrimSpace(lu.ConflictReason) || len(lu.ConflictReason) > 512 {
		return fmt.Errorf("%w: invalid leg usage conflict reason", ErrInvalidRecord)
	}
	if lu.InputSplitUnknown && lu.InputUncached.Present {
		return fmt.Errorf("%w: leg usage input split unknown with present input_uncached", ErrInvalidRecord)
	}
	if lu.CacheWrite.Present && (lu.CacheWrite5m.Present || lu.CacheWrite1h.Present) {
		return fmt.Errorf("%w: leg usage carries generic cache_write with TTL breakdowns", ErrInvalidRecord)
	}
	for name, q := range map[string]Quantity{
		"input_uncached": lu.InputUncached, "cache_read": lu.CacheRead,
		"cache_write": lu.CacheWrite, "cache_write_5m": lu.CacheWrite5m,
		"cache_write_1h": lu.CacheWrite1h, "output_visible": lu.OutputVisible,
		"reasoning": lu.Reasoning, "tool_tokens": lu.ToolTokens, "total": lu.TotalTokens,
	} {
		if q.Value < 0 || (!q.Present && q.Value != 0) {
			return fmt.Errorf("%w: invalid leg usage %s quantity", ErrInvalidRecord, name)
		}
	}
	if len(lu.ToolCalls) > 64 {
		return fmt.Errorf("%w: leg usage tool call kinds exceed bound", ErrInvalidRecord)
	}
	for kind, count := range lu.ToolCalls {
		if !countedKeySyntaxValid(kind) || count < 0 {
			return fmt.Errorf("%w: invalid leg usage tool call %q", ErrInvalidRecord, kind)
		}
	}
	if len(lu.Counted) > 64 {
		return fmt.Errorf("%w: leg usage counted dimensions exceed bound", ErrInvalidRecord)
	}
	for key, q := range lu.Counted {
		problem := ClassifyCountedKey(key)
		if len(key) > 512 || problem == CountedKeyMalformed || !q.Present || q.Value < 0 {
			return fmt.Errorf("%w: invalid leg usage counted dimension %q", ErrInvalidRecord, key)
		}
		if problem == CountedKeyReserved {
			return fmt.Errorf("%w: leg usage counted dimension %q is reserved", ErrInvalidRecord, key)
		}
	}
	return nil
}

func writeLegUsage(c *canonicalWriter, lu *LegUsage) {
	if lu == nil {
		return
	}
	c.string("leg-usage")
	c.string(lu.Source)
	c.string(lu.Family)
	writeQuantity(c, lu.InputUncached)
	writeQuantity(c, lu.CacheRead)
	writeQuantity(c, lu.CacheWrite)
	writeQuantity(c, lu.CacheWrite5m)
	writeQuantity(c, lu.CacheWrite1h)
	writeQuantity(c, lu.OutputVisible)
	writeQuantity(c, lu.Reasoning)
	writeQuantity(c, lu.ToolTokens)
	writeQuantity(c, lu.TotalTokens)
	c.boolean(lu.InputSplitUnknown)
	c.string(lu.ConflictReason)
	c.u64(uint64(len(lu.ToolCalls)))
	for _, kind := range sortedMapKeys(lu.ToolCalls) {
		c.string(kind)
		c.i64(lu.ToolCalls[kind])
	}
	if len(lu.Counted) != 0 {
		// Unified counted extension (#3403): written only when a counted
		// dimension is present, so records sealed before counted usage
		// existed keep their stored fingerprints byte-for-byte. Entries
		// are written in sorted-key order; map iteration order must never
		// reach the fingerprint.
		c.string("leg-usage-counted")
		c.u64(uint64(len(lu.Counted)))
		for _, key := range sortedMapKeys(lu.Counted) {
			c.string(key)
			writeQuantity(c, lu.Counted[key])
		}
	}
}

func sortedMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func (lu *LegUsage) clone() *LegUsage {
	if lu == nil {
		return nil
	}
	out := *lu
	if lu.ToolCalls != nil {
		out.ToolCalls = make(map[string]int64, len(lu.ToolCalls))
		maps.Copy(out.ToolCalls, lu.ToolCalls)
	}
	if lu.Counted != nil {
		out.Counted = make(map[string]Quantity, len(lu.Counted))
		maps.Copy(out.Counted, lu.Counted)
	}
	return &out
}

// LegUsageInput carries the terminal facts a disjoint derivation may use:
// the canonical six counters with presence, the producer's declared input
// exclusion flags, the provider family mapping when known, and the assembled
// terminal observations (provider and local boundary).
type LegUsageInput struct {
	Evidence          FinalBillingEvidence
	ExcludeCacheRead  bool
	ExcludeCacheWrite bool
	MappingRef        string
	Observations      []metering.Observation
}

type legCounters struct {
	input, output, cacheRead, cacheWrite, reasoning, total Quantity
}

func (c legCounters) anyPresent() bool {
	return c.input.Present || c.output.Present || c.cacheRead.Present ||
		c.cacheWrite.Present || c.reasoning.Present || c.total.Present
}

func (c legCounters) anyNegative() bool {
	for _, q := range []Quantity{c.input, c.output, c.cacheRead, c.cacheWrite, c.reasoning, c.total} {
		if q.Value < 0 {
			return true
		}
	}
	return false
}

type legFamilyKind int

const (
	legFamilyGeneric legFamilyKind = iota
	legFamilyOpenAI
	legFamilyAnthropic
	legFamilyBedrock
	legFamilyGemini
)

func legFamilyKindFor(mapping string) legFamilyKind {
	switch strings.TrimSpace(mapping) {
	case "anthropic.messages.v2":
		return legFamilyAnthropic
	case "bedrock.converse.v2", "bedrock.batch.v2":
		return legFamilyBedrock
	case "gemini.generate.v2":
		return legFamilyGemini
	case "openai.chat.v2", "openai.responses.v2", "openresponses.compat.v2":
		return legFamilyOpenAI
	default:
		return legFamilyGeneric
	}
}

func isKnownLegFamilyMapping(mapping string) bool {
	return legFamilyKindFor(mapping) != legFamilyGeneric
}

// DeriveLegUsage normalizes terminal provider usage into pairwise-disjoint
// quantities, or falls back to local boundary estimates when the provider
// report is missing or cannot be normalized without invention. It never
// emits a negative quantity and never clamps a residual: a provider report
// whose disjoint parts would go negative, or whose parts do not reconstruct
// a validated provider total, is failed closed to the estimated path with
// ConflictReason set, so a corrupt report is never indistinguishable from
// merely missing usage. When reasoning is absent, OutputVisible carries
// the whole output quantity (tokens stay billable at the output rate) and
// Reasoning stays unavailable.
func DeriveLegUsage(in LegUsageInput) LegUsage {
	family := strings.TrimSpace(in.MappingRef)
	if family == "" {
		family = legLatestFamilyMapping(in.Observations)
	}
	kind := legFamilyKindFor(family)
	sources := legProviderSources(in.Observations)
	counters, providerSourced, conflict := legCountersFromInput(in, sources)
	if providerSourced && conflict == "" && counters.anyNegative() {
		conflict = LegUsageConflictNegativeCounter
	}
	var extras legExtras
	if conflict == "" && len(sources) != 0 {
		var reason string
		extras, reason = legScanProviderExtras(sources)
		conflict = reason
	}
	if conflict == "" && (providerSourced || extras.hasPositiveCounted()) {
		if !providerSourced {
			// A provider observation that reports only counted units has no
			// token counters; normalize from an empty counter set instead of
			// carrying any non-provider V1 token projection.
			counters = legCounters{}
		}
		lu, reason := legNormalizeProvider(kind, counters, in, extras)
		if reason == "" {
			lu.Source = LegUsageSourceProvider
			lu.Family = legFamilyName(family)
			return lu
		}
		conflict = reason
	}
	if lu, ok := legEstimatedFromLocal(in.Observations); ok {
		lu.ConflictReason = conflict
		return lu
	}
	return LegUsage{Source: LegUsageSourceUnavailable, Family: legFamilyName(family), ConflictReason: conflict}
}

func legFamilyName(mapping string) string {
	if strings.TrimSpace(mapping) == "" {
		return LegUsageFamilyGeneric
	}
	return strings.TrimSpace(mapping)
}

func (c *legCounters) fillMissing(observed legCounters) {
	if !c.input.Present {
		c.input = observed.input
	}
	if !c.output.Present {
		c.output = observed.output
	}
	if !c.cacheRead.Present {
		c.cacheRead = observed.cacheRead
	}
	if !c.cacheWrite.Present {
		c.cacheWrite = observed.cacheWrite
	}
	if !c.reasoning.Present {
		c.reasoning = observed.reasoning
	}
	if !c.total.Present {
		c.total = observed.total
	}
}

func legCountersFromInput(in LegUsageInput, sources []*metering.Observation) (legCounters, bool, string) {
	ev := in.Evidence
	v1 := legCounters{
		input: ev.InputTokens, output: ev.OutputTokens, cacheRead: ev.CacheReadTokens,
		cacheWrite: ev.CacheWriteTokens, reasoning: ev.ReasoningTokens, total: ev.TotalTokens,
	}
	v1Provider := ev.Source == EvidenceSourceProviderReported || ev.Source == EvidenceSourceProviderCountAPI
	observed, fromResponse, reason := legCountersFromSources(sources)
	if v1Provider {
		if reason != "" {
			return legCounters{}, true, reason
		}
		// A preflight CountAPI V1 scalar must not override authoritative
		// response-acquired V2 counters; it is only a fallback when the
		// counters themselves came from a response-acquired observation.
		if ev.Source == EvidenceSourceProviderCountAPI && fromResponse && observed.anyPresent() {
			return observed, true, ""
		}
		counters := v1
		counters.fillMissing(observed)
		if !counters.anyPresent() {
			return legCounters{}, false, ""
		}
		return counters, true, ""
	}
	if reason != "" {
		return legCounters{}, true, reason
	}
	if observed.anyPresent() {
		return observed, true, ""
	}
	return v1, false, ""
}

// legCountersFromSources merges base counters across provider response
// sources in receipt order: a later present counter wins while a later source
// that omits a counter cannot erase one an earlier source reported.
// ProviderCountAPI sources are fallback evidence only; they supply counters
// only when response-acquired sources report none. The returned bool reports
// which plane supplied the counters.
func legCountersFromSources(sources []*metering.Observation) (legCounters, bool, string) {
	var response, countAPI legCounters
	for _, obs := range sources {
		one, reason := legCountersFromObservation(obs)
		if reason != "" {
			return legCounters{}, false, reason
		}
		target := &response
		if obs.Acquisition == metering.AcquisitionProviderCountAPI {
			target = &countAPI
		}
		one.fillMissing(*target)
		*target = one
	}
	if response.anyPresent() {
		return response, true, ""
	}
	return countAPI, false, ""
}

func legCountersFromObservation(obs *metering.Observation) (legCounters, string) {
	var reason string
	read := func(component string, direction metering.FlowDirection) Quantity {
		if reason != "" {
			return Quantity{}
		}
		var found Quantity
		for _, measure := range obs.Measures {
			if measure.Key.Component != component || measure.Key.Direction != direction ||
				measure.Key.Unit != metering.UnitToken || len(measure.Key.Dimensions) != 0 {
				continue
			}
			q, r := legMeasureQuantity(measure)
			if r != "" {
				reason = r
				return Quantity{}
			}
			if !q.Present {
				continue
			}
			if found.Present && found.Value != q.Value {
				reason = LegUsageConflictMalformedMeasure
				return Quantity{}
			}
			found = q
		}
		return found
	}
	counters := legCounters{
		input:      read(metering.ComponentInputToken, metering.DirectionInput),
		output:     read(metering.ComponentOutputToken, metering.DirectionOutput),
		cacheRead:  read(metering.ComponentCacheReadInputToken, metering.DirectionInput),
		cacheWrite: read(metering.ComponentCacheWriteInputToken, metering.DirectionInput),
		reasoning:  read(metering.ComponentReasoningOutputToken, metering.DirectionOutput),
		total:      read(metering.ComponentTotalToken, metering.DirectionNone),
	}
	return counters, reason
}

func legMeasureQuantity(measure metering.Measure) (Quantity, string) {
	if measure.Value == nil {
		return Quantity{}, ""
	}
	if measure.Value.Scale != 0 {
		return Quantity{}, LegUsageConflictMalformedMeasure
	}
	value, err := strconv.ParseInt(measure.Value.Coefficient, 10, 64)
	if err != nil {
		if errors.Is(err, strconv.ErrRange) {
			return Quantity{}, LegUsageConflictCheckedSumOverflow
		}
		return Quantity{}, LegUsageConflictMalformedMeasure
	}
	if value < 0 {
		return Quantity{Value: value, Present: true}, LegUsageConflictNegativeCounter
	}
	return Quantity{Value: value, Present: true}, ""
}

// legMeasureCountedSeconds classifies a counted-seconds measure (audio
// or video) in one pass over its decimal string, because the exact
// integer reading cannot be recovered from the parsed coefficient
// alone: 12.0 counts as 12, a coefficient overflowing int64 at scale
// 18 can still be the exact integer 12, and a truly fractional report
// has no carrier quantity. It returns the counted quantity when
// integral, the canonical coefficient/scale identity of every present
// value (so duplicate and replacement handling can tell equal
// fractional reports from conflicting ones), and a fail-closed
// conflict for malformed, negative, or overflowing reports — the same
// dispositions the token and image counters give bad measures. An
// absent value returns an empty identity and no conflict.
func legMeasureCountedSeconds(measure metering.Measure) (Quantity, string, string) {
	if measure.Value == nil {
		return Quantity{}, "", ""
	}
	negative := false
	digits := measure.Value.Coefficient
	switch {
	case strings.HasPrefix(digits, "-"):
		negative = true
		digits = digits[1:]
	case strings.HasPrefix(digits, "+"):
		digits = digits[1:]
	}
	if digits == "" {
		return Quantity{}, "", LegUsageConflictMalformedMeasure
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return Quantity{}, "", LegUsageConflictMalformedMeasure
		}
	}
	digits = strings.TrimLeft(digits, "0")
	if digits == "" {
		// Signed or scaled zero is the counted value 0.
		return Quantity{Value: 0, Present: true}, "0", ""
	}
	if negative {
		return Quantity{}, "", LegUsageConflictNegativeCounter
	}
	scale := int(measure.Value.Scale)
	for scale > 0 && strings.HasSuffix(digits, "0") {
		digits = digits[:len(digits)-1]
		scale--
	}
	if scale == 0 {
		value, err := strconv.ParseInt(digits, 10, 64)
		if err != nil {
			if errors.Is(err, strconv.ErrRange) {
				return Quantity{}, "", LegUsageConflictCheckedSumOverflow
			}
			return Quantity{}, "", LegUsageConflictMalformedMeasure
		}
		return Quantity{Value: value, Present: true}, digits, ""
	}
	return Quantity{}, digits + "/" + strconv.Itoa(scale), ""
}

func legMeasureInt64(measure metering.Measure) (int64, bool) {
	q, reason := legMeasureQuantity(measure)
	if reason != "" || !q.Present {
		return 0, false
	}
	return q.Value, true
}

func legLatestFamilyMapping(observations []metering.Observation) string {
	var best *metering.Observation
	for i := range observations {
		obs := &observations[i]
		if obs.Origin != metering.OriginProvider || !isKnownLegFamilyMapping(obs.MappingRef) {
			continue
		}
		if best == nil || obs.Sequence > best.Sequence || (obs.Sequence == best.Sequence && obs.Revision >= best.Revision) {
			best = obs
		}
	}
	if best == nil {
		return ""
	}
	return strings.TrimSpace(best.MappingRef)
}

// legProviderSources returns the newest revision per provider source stream,
// in receipt order.
func legProviderSources(observations []metering.Observation) []*metering.Observation {
	best := make(map[string]*metering.Observation)
	for i := range observations {
		obs := &observations[i]
		if obs.Origin != metering.OriginProvider {
			continue
		}
		key := obs.StreamID + "\x00" + obs.SourceEventKey
		if prior, ok := best[key]; !ok || obs.Sequence > prior.Sequence || (obs.Sequence == prior.Sequence && obs.Revision >= prior.Revision) {
			best[key] = obs
		}
	}
	out := make([]*metering.Observation, 0, len(best))
	for _, obs := range best {
		out = append(out, obs)
	}
	// Deterministic receipt order: sequence first, then source identity, so
	// equal-sequence sources never depend on map iteration order when the
	// extras scan lets later sources overwrite earlier ones.
	slices.SortFunc(out, func(a, b *metering.Observation) int {
		if a.Sequence != b.Sequence {
			if a.Sequence < b.Sequence {
				return -1
			}
			return 1
		}
		if c := strings.Compare(a.StreamID, b.StreamID); c != 0 {
			return c
		}
		if c := strings.Compare(a.SourceEventKey, b.SourceEventKey); c != 0 {
			return c
		}
		if a.Revision != b.Revision {
			if a.Revision < b.Revision {
				return -1
			}
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

type legExtras struct {
	cacheWrite5m Quantity
	cacheWrite1h Quantity
	grounded     Quantity
	counted      map[string]Quantity
	toolCalls    map[string]int64
}

// hasPositiveCounted reports whether any provider source carried a
// positive unit-disjoint counted quantity (images, audio seconds, or
// video seconds/frames). Such an observation is provider usage on its
// own even when it reports no token counters. An explicit-zero-only
// report carries no billable quantity and must not suppress the
// estimated fallback (compatible producers may always emit a zero
// count on text responses whose token usage is missing).
func (e legExtras) hasPositiveCounted() bool {
	for _, q := range e.counted {
		if q.Present && q.Value > 0 {
			return true
		}
	}
	return false
}

func legDimension(measure metering.Measure, name string) string {
	for _, dim := range measure.Key.Dimensions {
		if dim.Name == name {
			return dim.Value
		}
	}
	return ""
}

// legCountedParseMode selects how a counted dimension's decimal measure
// is read: plain integers, or seconds whose exact integer reading needs
// the canonical-identity classification in legMeasureCountedSeconds.
type legCountedParseMode int

const (
	legCountedParseInteger legCountedParseMode = iota
	legCountedParseSeconds
)

// legCountedDescriptor is one counted dimension family: the metering
// component/unit a dimension-less measure must carry, the carrier keys
// for its input and output directions, and its parse mode. Adding a
// counted dimension is one table entry here plus its Counted* key; the
// scanner, merge, and fingerprint need no per-dimension code.
type legCountedDescriptor struct {
	component string
	unit      string
	inputKey  string
	outputKey string
	parse     legCountedParseMode
}

var legCountedDescriptors = []legCountedDescriptor{
	{metering.ComponentImage, metering.UnitImage, CountedImageIn, CountedImageOut, legCountedParseInteger},
	{metering.ComponentAudio, metering.UnitSecond, CountedAudioIn, CountedAudioOut, legCountedParseSeconds},
	{metering.ComponentVideo, metering.UnitSecond, CountedVideoInSeconds, CountedVideoOutSeconds, legCountedParseSeconds},
	{metering.ComponentVideo, metering.UnitFrame, CountedVideoInFrames, CountedVideoOutFrames, legCountedParseInteger},
}

// CountedDimension names one counted carrier dimension: its key in
// LegUsage.Counted and the unit its quantity is measured in. The
// unit strings are the metering units the dimension is scanned from.
type CountedDimension struct {
	Key  string
	Unit string
}

// CountedDimensions lists every counted carrier dimension in
// descriptor order (input before output within a family). It is the
// single enumeration of carrier keys: consumers that price counted
// dimensions build their tables from it instead of mirroring keys.
func CountedDimensions() []CountedDimension {
	dims := make([]CountedDimension, 0, 2*len(legCountedDescriptors))
	for _, d := range legCountedDescriptors {
		dims = append(dims, CountedDimension{Key: d.inputKey, Unit: d.unit})
		dims = append(dims, CountedDimension{Key: d.outputKey, Unit: d.unit})
	}
	return dims
}

func legCountedDescriptorFor(component, unit string) (legCountedDescriptor, bool) {
	for _, d := range legCountedDescriptors {
		if d.component == component && d.unit == unit {
			return d, true
		}
	}
	return legCountedDescriptor{}, false
}

func (d legCountedDescriptor) key(direction metering.FlowDirection) string {
	switch direction {
	case metering.DirectionInput:
		return d.inputKey
	case metering.DirectionOutput:
		return d.outputKey
	}
	return ""
}

// legCountedReading is one observation's counted reading for a carrier
// key: the integral quantity when the report is integral, plus the
// canonical identity for seconds readings. A fractional seconds reading
// carries its canonical identity but no quantity, which is how
// mergeInto knows to clear a stale integral count. The struct is
// comparable, so duplicate detection is a single inequality: integer
// readings differ by value, seconds readings by canonical identity
// (integral or fractional).
type legCountedReading struct {
	quantity  Quantity
	canonical string
}

// parseMeasure classifies one counted measure per the descriptor's parse
// mode and reports whether the reading is present (an integral quantity,
// or a seconds canonical identity). A negative counted reading surfaces
// as LegUsageConflictMalformedMeasure: counted units are not token
// counters, so LegUsageConflictNegativeCounter would misname the
// failure (#3403). Other extras (TTL, tool-query, grounded) keep the
// negative-counter naming.
func (d legCountedDescriptor) parseMeasure(measure metering.Measure) (legCountedReading, bool, string) {
	switch d.parse {
	case legCountedParseSeconds:
		value, canonical, reason := legMeasureCountedSeconds(measure)
		if reason == LegUsageConflictNegativeCounter {
			reason = LegUsageConflictMalformedMeasure
		}
		return legCountedReading{quantity: value, canonical: canonical}, canonical != "", reason
	default:
		value, reason := legMeasureQuantity(measure)
		if reason == LegUsageConflictNegativeCounter {
			reason = LegUsageConflictMalformedMeasure
		}
		return legCountedReading{quantity: value}, value.Present, reason
	}
}

func legScanProviderExtras(sources []*metering.Observation) (legExtras, string) {
	var extras legExtras
	for _, obs := range sources {
		state := legObsExtras{tools: make(map[string]int64)}
		for _, measure := range obs.Measures {
			if reason := state.scanMeasure(measure, &extras); reason != "" {
				return legExtras{}, reason
			}
		}
		state.mergeInto(&extras)
	}
	return extras, ""
}

// legObsExtras accumulates one provider observation's extra dimensions
// (TTL cache-write buckets, grounded tokens, counted media units, tool
// kinds) before mergeInto folds them into the running legExtras.
type legObsExtras struct {
	five         Quantity
	one          Quantity
	grounded     Quantity
	tools        map[string]int64
	newToolKinds int
	hasTTL       bool
	// counted holds this observation's counted readings by carrier
	// key. A fractional seconds reading carries a canonical identity
	// but no quantity, which is how mergeInto knows to clear a stale
	// integral count.
	counted map[string]legCountedReading
}

func (s *legObsExtras) mergeInto(extras *legExtras) {
	if len(s.tools) != 0 && extras.toolCalls == nil {
		extras.toolCalls = make(map[string]int64)
	}
	for kind, count := range s.tools {
		extras.toolCalls[kind] = count
	}
	if s.grounded.Present {
		extras.grounded = s.grounded
	}
	// A newer source's counted dimensions replace the older report
	// wholesale per key, the same replacement rule as grounded tokens.
	// A fractional seconds reading (canonical identity, no quantity)
	// clears the older integral count instead of leaving it to be
	// billed. Keys are disjoint, so map iteration order cannot affect
	// the merged result. Clearing the last key restores the nil map so
	// the carrier's canonical empty form is nil.
	for key, reading := range s.counted {
		if reading.quantity.Present {
			if extras.counted == nil {
				extras.counted = make(map[string]Quantity, len(s.counted))
			}
			extras.counted[key] = reading.quantity
		} else {
			delete(extras.counted, key)
			if len(extras.counted) == 0 {
				extras.counted = nil
			}
		}
	}
	// A newer source that carries a TTL breakdown replaces the whole
	// pair: mixing one bucket from an older source with a partial newer
	// report would fabricate a split the provider never reported.
	if s.hasTTL {
		extras.cacheWrite5m = s.five
		extras.cacheWrite1h = s.one
	}
}

func (s *legObsExtras) scanMeasure(measure metering.Measure, extras *legExtras) string {
	switch measure.Key.Component {
	case metering.ComponentCacheWriteInputToken:
		return s.scanCacheWriteTTL(measure)
	case metering.ComponentToolQuery:
		return s.scanToolQuery(measure, extras)
	case "grounded_tool_token":
		return s.scanGrounded(measure)
	}
	return s.scanCounted(measure)
}

func (s *legObsExtras) scanCacheWriteTTL(measure metering.Measure) string {
	lifetime := legDimension(measure, "cache_lifetime")
	if lifetime == "" {
		return ""
	}
	if measure.Key.Direction != metering.DirectionInput || measure.Key.Unit != metering.UnitToken {
		return LegUsageConflictMalformedMeasure
	}
	value, reason := legMeasureQuantity(measure)
	if reason != "" {
		return reason
	}
	if !value.Present {
		return ""
	}
	switch lifetime {
	case "5m", "FIVE_MINUTES", "ephemeral_5m":
		if s.five.Present && s.five.Value != value.Value {
			return LegUsageConflictTTLBreakdown
		}
		s.five = value
	case "1h", "ONE_HOUR", "ephemeral_1h":
		if s.one.Present && s.one.Value != value.Value {
			return LegUsageConflictTTLBreakdown
		}
		s.one = value
	default:
		return LegUsageConflictTTLBreakdown
	}
	s.hasTTL = true
	return ""
}

func (s *legObsExtras) scanToolQuery(measure metering.Measure, extras *legExtras) string {
	kind := legDimension(measure, "tool")
	if kind == "" {
		return ""
	}
	if strings.TrimSpace(kind) != kind {
		return LegUsageConflictMalformedMeasure
	}
	value, reason := legMeasureQuantity(measure)
	if reason != "" {
		return reason
	}
	if !value.Present {
		return ""
	}
	if prior, exists := s.tools[kind]; exists {
		if prior != value.Value {
			return LegUsageConflictMalformedMeasure
		}
		return ""
	}
	if _, global := extras.toolCalls[kind]; !global {
		if len(extras.toolCalls)+s.newToolKinds >= 64 {
			return LegUsageConflictMalformedMeasure
		}
		s.newToolKinds++
	}
	s.tools[kind] = value.Value
	return ""
}

func (s *legObsExtras) scanGrounded(measure metering.Measure) string {
	if measure.Key.Direction != metering.DirectionInput || measure.Key.Unit != metering.UnitToken || len(measure.Key.Dimensions) != 0 {
		return ""
	}
	value, reason := legMeasureQuantity(measure)
	if reason != "" {
		return reason
	}
	if !value.Present {
		return ""
	}
	if s.grounded.Present && s.grounded.Value != value.Value {
		return LegUsageConflictMalformedMeasure
	}
	s.grounded = value
	return ""
}

// scanCounted folds one counted-media measure into its per-observation
// slot, selected by the descriptor table. Only dimension-less measures
// form the counted totals the carrier prices, mirroring the grounded-
// token rule; dimensioned or wrong-unit measures are ignored. The
// reading is classified before the direction selects a slot, so a
// malformed, negative, or overflowing report fails closed even when
// its direction carries no counted key, exactly as the per-modality
// scanners did. Duplicate readings conflict on the reading as a whole
// (integer value, or seconds canonical identity — fractional included);
// a fractional seconds reading carries no quantity and clears any
// earlier integral reading in the slot.
func (s *legObsExtras) scanCounted(measure metering.Measure) string {
	if len(measure.Key.Dimensions) != 0 {
		return ""
	}
	desc, ok := legCountedDescriptorFor(measure.Key.Component, measure.Key.Unit)
	if !ok {
		return ""
	}
	reading, present, reason := desc.parseMeasure(measure)
	if reason != "" {
		return reason
	}
	key := desc.key(measure.Key.Direction)
	if !present || key == "" {
		return ""
	}
	if prior, exists := s.counted[key]; exists && prior != reading {
		return LegUsageConflictMalformedMeasure
	}
	if s.counted == nil {
		s.counted = make(map[string]legCountedReading)
	}
	s.counted[key] = reading
	return ""
}

type legCacheWriteResolved struct {
	generic   Quantity
	five      Quantity
	one       Quantity
	effective Quantity
	partial   bool
}

// legResolveCacheWrite applies TTL ownership once for every family: a split
// replaces the generic counter, a present generic counter must equal the sum
// of the present buckets, and a lone bucket without a generic counter stays
// unavailable for total reconstruction and is stamped partial by callers.
func legResolveCacheWrite(generic Quantity, extras legExtras) (legCacheWriteResolved, string) {
	resolved := legCacheWriteResolved{generic: generic, five: extras.cacheWrite5m, one: extras.cacheWrite1h}
	hasSplit := resolved.five.Present || resolved.one.Present
	if !hasSplit {
		resolved.effective = generic
		return resolved, ""
	}
	if generic.Present {
		if reason := legTTLBreakdownConflict(generic, extras); reason != "" {
			return legCacheWriteResolved{}, reason
		}
	}
	resolved.generic = Quantity{}
	switch {
	case resolved.five.Present && resolved.one.Present:
		sum, ok := legCheckedSum(resolved.five.Value, resolved.one.Value)
		if !ok {
			return legCacheWriteResolved{}, LegUsageConflictCheckedSumOverflow
		}
		resolved.effective = Quantity{Value: sum, Present: true}
	case generic.Present:
		resolved.effective = generic
	default:
		resolved.partial = true
	}
	return resolved, ""
}

// legOutputVisibleQuantity derives the visible output slice. When the
// provider reports no reasoning counter, the whole output stays visible
// (billable at the output rate) and reasoning remains unavailable; when
// reasoning is present it must fit inside output or the report fails
// closed.
func legOutputVisibleQuantity(output, reasoning Quantity) (Quantity, bool) {
	if !output.Present {
		return Quantity{}, true
	}
	if !reasoning.Present {
		return output, true
	}
	return legSubtract(output, reasoning)
}

// legTTLBreakdownConflict reports a TTL split that does not reconstruct
// the generic cache-write counter. The sum of the PRESENT buckets must
// equal the generic quantity: a single present bucket reconstructs it
// only when it alone carries the whole generic quantity, so a partial
// split (generic=100, only 5m=60 reported) fails closed instead of
// silently billing the reported remainder's complement as free.
func legTTLBreakdownConflict(generic Quantity, extras legExtras) string {
	if !generic.Present || (!extras.cacheWrite5m.Present && !extras.cacheWrite1h.Present) {
		return ""
	}
	present := make([]int64, 0, 2)
	if extras.cacheWrite5m.Present {
		present = append(present, extras.cacheWrite5m.Value)
	}
	if extras.cacheWrite1h.Present {
		present = append(present, extras.cacheWrite1h.Value)
	}
	sum, ok := legCheckedSum(present...)
	if !ok {
		return LegUsageConflictCheckedSumOverflow
	}
	if sum != generic.Value {
		return LegUsageConflictTTLBreakdown
	}
	return ""
}

// legSumParts checked-sums a present part set for total validation.
func legSumParts(parts []Quantity) (int64, bool) {
	values := make([]int64, 0, len(parts))
	for _, part := range parts {
		if !part.Present {
			continue
		}
		values = append(values, part.Value)
	}
	return legCheckedSum(values...)
}

func legCheckedSum(values ...int64) (int64, bool) {
	var sum int64
	for _, v := range values {
		if v < 0 || sum > math.MaxInt64-v {
			return 0, false
		}
		sum += v
	}
	return sum, true
}

func legSubtract(a, b Quantity) (Quantity, bool) {
	if !a.Present || !b.Present || a.Value < b.Value {
		return Quantity{}, false
	}
	return Quantity{Value: a.Value - b.Value, Present: true}, true
}

// legNormalizeProvider returns the normalized carrier, or a bounded
// conflict reason when the provider report cannot be normalized without
// invention (empty reason means success).
func legNormalizeProvider(kind legFamilyKind, c legCounters, in LegUsageInput, extras legExtras) (LegUsage, string) {
	excludeRead, excludeWrite := in.ExcludeCacheRead, in.ExcludeCacheWrite
	includeReasoning := true
	switch kind {
	case legFamilyAnthropic:
		excludeRead, excludeWrite = true, true
	case legFamilyBedrock:
		excludeRead, excludeWrite = true, true
		includeReasoning = false
	case legFamilyGemini:
		return legNormalizeGemini(c, extras)
	}
	in.ExcludeCacheRead, in.ExcludeCacheWrite = excludeRead, excludeWrite
	return legNormalizeCounters(c, in, extras, includeReasoning)
}

// legMinimumProviderTotal returns the smallest provider total consistent with
// the present counters: prompt is the input counter when known, else the sum
// of its known prompt subsets; output is the output counter, or the separately
// reported reasoning when output is absent. extra accounts for an additional
// token family present in the provider total (Gemini grounded tools).
func legMinimumProviderTotal(c legCounters, resolved legCacheWriteResolved, includeReasoning bool, extra Quantity) (int64, bool) {
	var minTotal int64
	if c.input.Present {
		minTotal = c.input.Value
	} else {
		parts := make([]int64, 0, 3)
		if c.cacheRead.Present {
			parts = append(parts, c.cacheRead.Value)
		}
		switch {
		case resolved.effective.Present:
			parts = append(parts, resolved.effective.Value)
		case resolved.five.Present:
			parts = append(parts, resolved.five.Value)
		case resolved.one.Present:
			parts = append(parts, resolved.one.Value)
		}
		sum, ok := legCheckedSum(parts...)
		if !ok {
			return 0, false
		}
		minTotal = sum
	}
	var ok bool
	if c.output.Present {
		minTotal, ok = legCheckedSum(minTotal, c.output.Value)
	} else if includeReasoning && c.reasoning.Present {
		minTotal, ok = legCheckedSum(minTotal, c.reasoning.Value)
	} else {
		ok = true
	}
	if !ok {
		return 0, false
	}
	if extra.Present {
		return legCheckedSum(minTotal, extra.Value)
	}
	return minTotal, true
}

// legNormalizeCounters covers every counter-based provider family: inclusive
// counters, exclusive-input families (Anthropic, Bedrock, and producers that
// declare both cache relations exclusive), and generic producers driven by
// independent exclusion declarations.
func legNormalizeCounters(c legCounters, in LegUsageInput, extras legExtras, includeReasoning bool) (LegUsage, string) {
	var lu LegUsage
	lu.CacheRead = c.cacheRead
	resolved, reason := legResolveCacheWrite(c.cacheWrite, extras)
	if reason != "" {
		return LegUsage{}, reason
	}
	lu.CacheWrite, lu.CacheWrite5m, lu.CacheWrite1h = resolved.generic, resolved.five, resolved.one
	if resolved.partial {
		lu.ConflictReason = LegUsageConflictTTLPartial
	}
	lu.ToolCalls = extras.toolCalls
	lu.Counted = extras.counted
	cacheWrite := resolved.effective
	excludeRead := in.ExcludeCacheRead
	excludeWrite := in.ExcludeCacheWrite
	if c.total.Present && !excludeRead && !excludeWrite {
		minTotal, ok := legMinimumProviderTotal(c, resolved, includeReasoning, Quantity{})
		if !ok {
			return LegUsage{}, LegUsageConflictCheckedSumOverflow
		}
		if c.total.Value < minTotal {
			return LegUsage{}, LegUsageConflictTotalMismatch
		}
	}
	if c.input.Present {
		uncached := c.input
		ok := true
		// A present subset larger than the remaining prompt is a provider
		// report that cannot be normalized without invention: fail closed
		// rather than clamping or dropping the quantity. An absent subset
		// instead leaves the remainder unavailable and marks the split
		// unknown: the prompt total itself is still known.
		if !excludeRead {
			if !c.cacheRead.Present {
				ok = false
				lu.InputSplitUnknown = true
			} else if v, subOK := legSubtract(uncached, c.cacheRead); subOK {
				uncached = v
			} else {
				return LegUsage{}, LegUsageConflictCacheOverSubset
			}
		}
		if !excludeWrite {
			if !cacheWrite.Present {
				if resolved.partial {
					partial := resolved.five
					if !partial.Present {
						partial = resolved.one
					}
					if partial.Present && (partial.Value > c.input.Value || (ok && partial.Value > uncached.Value)) {
						return LegUsage{}, LegUsageConflictCacheOverSubset
					}
				}
				ok = false
				lu.InputSplitUnknown = true
			} else {
				if cacheWrite.Value > c.input.Value {
					return LegUsage{}, LegUsageConflictCacheOverSubset
				}
				if ok {
					if v, subOK := legSubtract(uncached, cacheWrite); subOK {
						uncached = v
					} else {
						return LegUsage{}, LegUsageConflictCacheOverSubset
					}
				}
			}
		}
		if ok {
			lu.InputUncached = uncached
		}
	}
	if includeReasoning {
		if v, ok := legOutputVisibleQuantity(c.output, c.reasoning); ok {
			lu.OutputVisible = v
		} else {
			return LegUsage{}, LegUsageConflictReasoningOverrun
		}
		lu.Reasoning = c.reasoning
	} else {
		lu.OutputVisible = c.output
	}
	parts := []Quantity{lu.InputUncached, lu.CacheRead, cacheWrite, lu.OutputVisible}
	if includeReasoning && c.reasoning.Present {
		parts = append(parts, c.reasoning)
	}
	if lu.InputUncached.Present && lu.OutputVisible.Present && !resolved.partial {
		sum, ok := legSumParts(parts)
		if !ok {
			return LegUsage{}, LegUsageConflictCheckedSumOverflow
		}
		if c.total.Present && !excludeRead && !excludeWrite {
			if c.total.Value != sum {
				return LegUsage{}, LegUsageConflictTotalMismatch
			}
			lu.TotalTokens = c.total
		} else {
			lu.TotalTokens = Quantity{Value: sum, Present: true}
		}
	} else if lu.InputSplitUnknown && (!excludeWrite || !resolved.partial) {
		// The cache split is unknown, but the prompt total is known: carry
		// prompt+output as the total instead of discarding it with the
		// uncached remainder. The prompt reconstructs from the input
		// counter plus whichever excluded subsets are present; an omitted
		// excluded subset contributes nothing. An excluded partial TTL split
		// still has withheld cache-write tokens beyond the present bucket, so
		// the total stays unavailable instead of understating them.
		promptParts := []int64{c.input.Value}
		if excludeRead && c.cacheRead.Present {
			promptParts = append(promptParts, c.cacheRead.Value)
		}
		if excludeWrite && cacheWrite.Present {
			promptParts = append(promptParts, cacheWrite.Value)
		}
		if c.output.Present {
			promptPlusOutput, ok := legCheckedSum(append(promptParts, c.output.Value)...)
			if !ok {
				return LegUsage{}, LegUsageConflictCheckedSumOverflow
			}
			if c.total.Present && !excludeRead && !excludeWrite && c.total.Value != promptPlusOutput {
				return LegUsage{}, LegUsageConflictTotalMismatch
			}
			lu.TotalTokens = Quantity{Value: promptPlusOutput, Present: true}
		} else if c.total.Present && !excludeRead && !excludeWrite {
			lu.TotalTokens = c.total
		}
	}
	return lu, ""
}

// legNormalizeGemini applies the documented Gemini placement: promptTokenCount
// includes cachedContentTokenCount, and totalTokenCount is the sum of
// prompt, candidates, thoughts, and toolUsePromptTokenCount. The grounded
// tool quantity is a V2 measure when present; otherwise it is the residual
// of the documented total identity, cross-checked when both exist. A
// positive residual derived while reasoning is absent is not attributed
// to tool tokens: without a grounded measure pinning it, unreported
// thoughts inside the total are indistinguishable from tool tokens, so
// the report fails closed instead of mispricing thoughts as tool use.
func legNormalizeGemini(c legCounters, extras legExtras) (LegUsage, string) {
	var lu LegUsage
	cacheRead := c.cacheRead
	if !cacheRead.Present && c.anyPresent() {
		// The genai scalar adapter cannot distinguish an omitted cached
		// counter from an explicit zero; both arrive as zero. The prompt
		// scalar is likewise always transmitted, so a zero cache read is
		// the only coherent reading for this family. With no counters at
		// all (a counted-only observation) no scalar usage was reported,
		// so the cache-read quantity stays absent instead of fabricated.
		cacheRead = Quantity{Value: 0, Present: true}
	}
	lu.CacheRead = cacheRead
	// Gemini's documented total identity (prompt + candidates + thoughts +
	// toolUse) has no cache-write slot. Any present cache-write counter or
	// TTL bucket contradicts that identity: keep the TTL mismatch diagnosis
	// when the split conflicts, otherwise fail closed as malformed.
	if c.cacheWrite.Present || extras.cacheWrite5m.Present || extras.cacheWrite1h.Present {
		if reason := legTTLBreakdownConflict(c.cacheWrite, extras); reason != "" {
			return LegUsage{}, reason
		}
		return LegUsage{}, LegUsageConflictMalformedMeasure
	}
	lu.ToolCalls = extras.toolCalls
	lu.Counted = extras.counted
	if c.input.Present {
		v, ok := legSubtract(c.input, cacheRead)
		if !ok {
			return LegUsage{}, LegUsageConflictCacheOverSubset
		}
		lu.InputUncached = v
	}
	if v, ok := legOutputVisibleQuantity(c.output, c.reasoning); ok {
		lu.OutputVisible = v
	} else {
		return LegUsage{}, LegUsageConflictReasoningOverrun
	}
	lu.Reasoning = c.reasoning
	if c.total.Present {
		minCounters := c
		minCounters.cacheRead = cacheRead
		minTotal, ok := legMinimumProviderTotal(minCounters, legCacheWriteResolved{}, true, extras.grounded)
		if !ok {
			return LegUsage{}, LegUsageConflictCheckedSumOverflow
		}
		if c.total.Value < minTotal {
			return LegUsage{}, LegUsageConflictTotalMismatch
		}
	}
	residualKnown := false
	var residual int64
	if c.total.Present && c.input.Present && lu.OutputVisible.Present {
		// Visible plus separately reported reasoning reconstructs the
		// canonical output counter in both placements, so the residual
		// identity holds whether thoughts were reported or folded into
		// the visible slice.
		restParts := []int64{c.input.Value, lu.OutputVisible.Value}
		if c.reasoning.Present {
			restParts = append(restParts, c.reasoning.Value)
		}
		rest, ok := legCheckedSum(restParts...)
		if !ok {
			return LegUsage{}, LegUsageConflictCheckedSumOverflow
		}
		residual = c.total.Value - rest
		residualKnown = true
	}
	switch {
	case extras.grounded.Present && residualKnown:
		if extras.grounded.Value != residual {
			return LegUsage{}, LegUsageConflictTotalMismatch
		}
		lu.ToolTokens = extras.grounded
	case extras.grounded.Present:
		lu.ToolTokens = extras.grounded
	case residualKnown:
		// A grounded measure (handled above) pins the residual to tool
		// tokens; reasoning present pins thoughts separately. Only a
		// positive residual is ambiguous: a zero residual forces both
		// unreported thoughts and tool tokens to zero.
		if !c.reasoning.Present && residual > 0 {
			return LegUsage{}, LegUsageConflictToolResidual
		}
		lu.ToolTokens = Quantity{Value: residual, Present: true}
	}
	parts := []Quantity{lu.InputUncached, lu.CacheRead, lu.OutputVisible, lu.ToolTokens}
	if c.reasoning.Present {
		parts = append(parts, c.reasoning)
	}
	if lu.InputUncached.Present && lu.OutputVisible.Present && lu.ToolTokens.Present {
		sum, ok := legSumParts(parts)
		if !ok {
			return LegUsage{}, LegUsageConflictCheckedSumOverflow
		}
		if c.total.Present {
			if c.total.Value != sum {
				return LegUsage{}, LegUsageConflictTotalMismatch
			}
			lu.TotalTokens = c.total
		} else {
			lu.TotalTokens = Quantity{Value: sum, Present: true}
		}
	}
	return lu, ""
}

func legEstimatedFromLocal(observations []metering.Observation) (LegUsage, bool) {
	var input, output Quantity
	var inputSeq, inputRev, outputSeq, outputRev uint64
	found := false
	for _, obs := range observations {
		if obs.Origin != metering.OriginLocal {
			continue
		}
		for _, measure := range obs.Measures {
			value, ok := legMeasureInt64(measure)
			if !ok || measure.Key.Component != metering.ComponentTextToken ||
				measure.Key.Unit != metering.UnitToken || len(measure.Key.Dimensions) != 0 {
				continue
			}
			switch obs.Boundary {
			case metering.BoundaryBackendEgress:
				if measure.Key.Direction == metering.DirectionInput &&
					(!input.Present || obs.Sequence > inputSeq || (obs.Sequence == inputSeq && obs.Revision >= inputRev)) {
					input = Quantity{Value: value, Present: true}
					inputSeq, inputRev = obs.Sequence, obs.Revision
					found = true
				}
			case metering.BoundaryBackendIngress:
				if measure.Key.Direction == metering.DirectionOutput &&
					(!output.Present || obs.Sequence > outputSeq || (obs.Sequence == outputSeq && obs.Revision >= outputRev)) {
					output = Quantity{Value: value, Present: true}
					outputSeq, outputRev = obs.Sequence, obs.Revision
					found = true
				}
			}
		}
	}
	if !found {
		return LegUsage{}, false
	}
	return LegUsage{
		Source:        LegUsageSourceEstimated,
		Family:        LegUsageFamilyLocal,
		InputUncached: input,
		OutputVisible: output,
	}, true
}
