package usageevidence

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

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
	Source            string           `json:"usage_source"`
	Family            string           `json:"family,omitempty"`
	InputUncached     Quantity         `json:"input_uncached"`
	CacheRead         Quantity         `json:"cache_read"`
	CacheWrite        Quantity         `json:"cache_write"`
	CacheWrite5m      Quantity         `json:"cache_write_5m"`
	CacheWrite1h      Quantity         `json:"cache_write_1h"`
	OutputVisible     Quantity         `json:"output_visible"`
	Reasoning         Quantity         `json:"reasoning"`
	ToolTokens        Quantity         `json:"tool_tokens"`
	ToolCalls         map[string]int64 `json:"tool_calls,omitempty"`
	TotalTokens       Quantity         `json:"total_tokens"`
	InputSplitUnknown bool             `json:"input_split_unknown,omitempty"`
	ConflictReason    string           `json:"conflict_reason,omitempty"`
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
		if strings.TrimSpace(kind) == "" || kind != strings.TrimSpace(kind) || count < 0 {
			return fmt.Errorf("%w: invalid leg usage tool call %q", ErrInvalidRecord, kind)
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
	for _, kind := range sortedToolCallKinds(lu.ToolCalls) {
		c.string(kind)
		c.i64(lu.ToolCalls[kind])
	}
}

func sortedToolCallKinds(calls map[string]int64) []string {
	kinds := make([]string, 0, len(calls))
	for kind := range calls {
		kinds = append(kinds, kind)
	}
	slices.Sort(kinds)
	return kinds
}

func (lu *LegUsage) clone() *LegUsage {
	if lu == nil {
		return nil
	}
	out := *lu
	if lu.ToolCalls != nil {
		out.ToolCalls = make(map[string]int64, len(lu.ToolCalls))
		for kind, count := range lu.ToolCalls {
			out.ToolCalls[kind] = count
		}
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
	counters, fromObservations := legCountersFromInput(in)
	conflict := ""
	if counters.anyPresent() && legProviderSourced(in, fromObservations) {
		if counters.anyNegative() {
			conflict = LegUsageConflictNegativeCounter
		} else if lu, reason := legNormalizeProvider(kind, counters, in, legScanProviderExtras(in.Observations)); reason == "" {
			lu.Source = LegUsageSourceProvider
			lu.Family = legFamilyName(family)
			return lu
		} else {
			conflict = reason
		}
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

func legProviderSourced(in LegUsageInput, fromObservations bool) bool {
	if fromObservations {
		return true
	}
	switch in.Evidence.Source {
	case EvidenceSourceProviderReported, EvidenceSourceProviderCountAPI:
		return true
	default:
		return false
	}
}

func legCountersFromInput(in LegUsageInput) (legCounters, bool) {
	ev := in.Evidence
	counters := legCounters{
		input: ev.InputTokens, output: ev.OutputTokens, cacheRead: ev.CacheReadTokens,
		cacheWrite: ev.CacheWriteTokens, reasoning: ev.ReasoningTokens, total: ev.TotalTokens,
	}
	if counters.anyPresent() {
		return counters, false
	}
	obs := legLatestProviderObservation(in.Observations)
	if obs == nil {
		return legCounters{}, false
	}
	read := func(component string, direction metering.FlowDirection) Quantity {
		for _, measure := range obs.Measures {
			if measure.Key.Component != component || measure.Key.Direction != direction ||
				measure.Key.Unit != metering.UnitToken || len(measure.Key.Dimensions) != 0 {
				continue
			}
			if value, ok := legMeasureInt64(measure); ok {
				return Quantity{Value: value, Present: true}
			}
			if measure.Value != nil {
				if value, err := strconv.ParseInt(measure.Value.Coefficient, 10, 64); err == nil && measure.Value.Scale == 0 {
					return Quantity{Value: value, Present: true}
				}
			}
			return Quantity{}
		}
		return Quantity{}
	}
	counters = legCounters{
		input:      read(metering.ComponentInputToken, metering.DirectionInput),
		output:     read(metering.ComponentOutputToken, metering.DirectionOutput),
		cacheRead:  read(metering.ComponentCacheReadInputToken, metering.DirectionInput),
		cacheWrite: read(metering.ComponentCacheWriteInputToken, metering.DirectionInput),
		reasoning:  read(metering.ComponentReasoningOutputToken, metering.DirectionOutput),
		total:      read(metering.ComponentTotalToken, metering.DirectionNone),
	}
	return counters, true
}

func legMeasureInt64(measure metering.Measure) (int64, bool) {
	if measure.Value == nil || measure.Value.Scale != 0 {
		return 0, false
	}
	value, err := strconv.ParseInt(measure.Value.Coefficient, 10, 64)
	if err != nil || value < 0 {
		return 0, false
	}
	return value, true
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

func legLatestProviderObservation(observations []metering.Observation) *metering.Observation {
	sources := legProviderSources(observations)
	if len(sources) == 0 {
		return nil
	}
	return sources[len(sources)-1]
}

type legExtras struct {
	cacheWrite5m Quantity
	cacheWrite1h Quantity
	grounded     Quantity
	toolCalls    map[string]int64
}

func legDimension(measure metering.Measure, name string) string {
	for _, dim := range measure.Key.Dimensions {
		if dim.Name == name {
			return dim.Value
		}
	}
	return ""
}

func legScanProviderExtras(observations []metering.Observation) legExtras {
	var extras legExtras
	for _, obs := range legProviderSources(observations) {
		for _, measure := range obs.Measures {
			value, ok := legMeasureInt64(measure)
			if !ok {
				continue
			}
			switch measure.Key.Component {
			case metering.ComponentCacheWriteInputToken:
				switch legDimension(measure, "cache_lifetime") {
				case "5m", "FIVE_MINUTES", "ephemeral_5m":
					extras.cacheWrite5m = Quantity{Value: value, Present: true}
				case "1h", "ONE_HOUR", "ephemeral_1h":
					extras.cacheWrite1h = Quantity{Value: value, Present: true}
				}
			case metering.ComponentToolQuery:
				if kind := legDimension(measure, "tool"); kind != "" {
					if extras.toolCalls == nil {
						extras.toolCalls = make(map[string]int64)
					}
					extras.toolCalls[kind] = value
				}
			case "grounded_tool_token":
				extras.grounded = Quantity{Value: value, Present: true}
			}
		}
	}
	return extras
}

func legApplyExtras(lu *LegUsage, generic Quantity, extras legExtras) {
	lu.CacheWrite5m = extras.cacheWrite5m
	lu.CacheWrite1h = extras.cacheWrite1h
	// TTL ownership: a carrier never carries the generic cache-write
	// quantity together with its TTL breakdowns. When a TTL split is
	// present the generic quantity is absent and the TTL sum is the
	// generic quantity, so rating cannot price the same tokens twice.
	if extras.cacheWrite5m.Present || extras.cacheWrite1h.Present {
		lu.CacheWrite = Quantity{}
	}
	// A partial split with no generic counter to reconstruct against keeps
	// the present bucket and leaves the missing bucket unavailable (never
	// a fabricated zero), stamped so pricing cannot mistake the present
	// bucket for a complete split.
	if !generic.Present && extras.cacheWrite5m.Present != extras.cacheWrite1h.Present {
		lu.ConflictReason = LegUsageConflictTTLPartial
	}
	if len(extras.toolCalls) != 0 {
		lu.ToolCalls = extras.toolCalls
	}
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
		values = append(values, part.Value)
	}
	return legCheckedSum(values...)
}

// legDisjointParts returns the parts a total can be reconstructed from.
// Reasoning is folded into OutputVisible when the provider did not report
// it separately, so it joins the parts only when present.
func legDisjointParts(reasoning Quantity, parts ...Quantity) []Quantity {
	if reasoning.Present {
		parts = append(parts, reasoning)
	}
	return parts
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

func legAllPresent(parts ...Quantity) bool {
	for _, p := range parts {
		if !p.Present {
			return false
		}
	}
	return true
}

// legNormalizeProvider returns the normalized carrier, or a bounded
// conflict reason when the provider report cannot be normalized without
// invention (empty reason means success).
func legNormalizeProvider(kind legFamilyKind, c legCounters, in LegUsageInput, extras legExtras) (LegUsage, string) {
	switch kind {
	case legFamilyAnthropic:
		return legNormalizeAnthropic(c, extras)
	case legFamilyBedrock:
		return legNormalizeBedrock(c, extras)
	case legFamilyGemini:
		return legNormalizeGemini(c, extras)
	default:
		return legNormalizeInclusive(c, in, extras)
	}
}

// legNormalizeInclusive covers OpenAI-family inclusive counters and the
// generic canonical rule driven by the producer's exclusion declarations.
// When both cache relations are declared exclusive, the legacy total counter
// does not cover cache quantities (the Anthropic/Bedrock convention), so the
// total is the disjoint sum rather than a validated provider total.
func legNormalizeInclusive(c legCounters, in LegUsageInput, extras legExtras) (LegUsage, string) {
	var lu LegUsage
	lu.CacheRead = c.cacheRead
	lu.CacheWrite = c.cacheWrite
	excludeRead := in.ExcludeCacheRead
	excludeWrite := in.ExcludeCacheWrite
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
			if !c.cacheWrite.Present {
				ok = false
				lu.InputSplitUnknown = true
			} else if ok {
				if v, subOK := legSubtract(uncached, c.cacheWrite); subOK {
					uncached = v
				} else {
					return LegUsage{}, LegUsageConflictCacheOverSubset
				}
			}
		}
		if ok {
			lu.InputUncached = uncached
		}
	}
	if v, ok := legOutputVisibleQuantity(c.output, c.reasoning); ok {
		lu.OutputVisible = v
	} else {
		return LegUsage{}, LegUsageConflictReasoningOverrun
	}
	lu.Reasoning = c.reasoning
	if reason := legTTLBreakdownConflict(c.cacheWrite, extras); reason != "" {
		return LegUsage{}, reason
	}
	parts := legDisjointParts(c.reasoning, lu.InputUncached, lu.CacheRead, lu.CacheWrite, lu.OutputVisible)
	if legAllPresent(parts...) {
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
	} else if lu.InputSplitUnknown {
		// The cache split is unknown, but the prompt total is known: carry
		// prompt+output as the total instead of discarding it with the
		// uncached remainder. The prompt reconstructs from the input
		// counter plus whichever excluded subsets are present.
		promptParts := []int64{c.input.Value}
		promptKnown := true
		if excludeRead {
			if c.cacheRead.Present {
				promptParts = append(promptParts, c.cacheRead.Value)
			} else {
				promptKnown = false
			}
		}
		if excludeWrite {
			if c.cacheWrite.Present {
				promptParts = append(promptParts, c.cacheWrite.Value)
			} else {
				promptKnown = false
			}
		}
		if promptKnown && c.output.Present {
			promptPlusOutput, ok := legCheckedSum(append(promptParts, c.output.Value)...)
			if !ok {
				return LegUsage{}, LegUsageConflictCheckedSumOverflow
			}
			if c.total.Present && !excludeRead && !excludeWrite && c.total.Value != promptPlusOutput {
				return LegUsage{}, LegUsageConflictTotalMismatch
			}
			lu.TotalTokens = Quantity{Value: promptPlusOutput, Present: true}
		} else if promptKnown && c.total.Present && !excludeRead && !excludeWrite {
			lu.TotalTokens = c.total
		}
	}
	// Extras apply last: TTL ownership clears the generic cache-write the
	// total above was validated against, leaving the TTL sum as the
	// carrier's generic quantity.
	legApplyExtras(&lu, c.cacheWrite, extras)
	return lu, ""
}

func legNormalizeAnthropic(c legCounters, extras legExtras) (LegUsage, string) {
	var lu LegUsage
	lu.InputUncached = c.input
	lu.CacheRead = c.cacheRead
	lu.CacheWrite = c.cacheWrite
	lu.Reasoning = c.reasoning
	if v, ok := legOutputVisibleQuantity(c.output, c.reasoning); ok {
		lu.OutputVisible = v
	} else {
		return LegUsage{}, LegUsageConflictReasoningOverrun
	}
	if reason := legTTLBreakdownConflict(c.cacheWrite, extras); reason != "" {
		return LegUsage{}, reason
	}
	parts := legDisjointParts(c.reasoning, lu.InputUncached, lu.CacheRead, lu.CacheWrite, lu.OutputVisible)
	if legAllPresent(parts...) {
		sum, ok := legSumParts(parts)
		if !ok {
			return LegUsage{}, LegUsageConflictCheckedSumOverflow
		}
		lu.TotalTokens = Quantity{Value: sum, Present: true}
	}
	legApplyExtras(&lu, c.cacheWrite, extras)
	return lu, ""
}

func legNormalizeBedrock(c legCounters, extras legExtras) (LegUsage, string) {
	var lu LegUsage
	lu.InputUncached = c.input
	lu.CacheRead = c.cacheRead
	lu.CacheWrite = c.cacheWrite
	lu.OutputVisible = c.output
	// Converse usage exposes no reasoning counter; the quantity stays
	// unavailable rather than being reported as an observed zero.
	if reason := legTTLBreakdownConflict(c.cacheWrite, extras); reason != "" {
		return LegUsage{}, reason
	}
	parts := []Quantity{lu.InputUncached, lu.CacheRead, lu.CacheWrite, lu.OutputVisible}
	if legAllPresent(parts...) {
		sum, ok := legSumParts(parts)
		if !ok {
			return LegUsage{}, LegUsageConflictCheckedSumOverflow
		}
		lu.TotalTokens = Quantity{Value: sum, Present: true}
	}
	legApplyExtras(&lu, c.cacheWrite, extras)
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
	if !cacheRead.Present {
		// The genai scalar adapter cannot distinguish an omitted cached
		// counter from an explicit zero; both arrive as zero. The prompt
		// scalar is likewise always transmitted, so a zero cache read is
		// the only coherent reading for this family.
		cacheRead = Quantity{Value: 0, Present: true}
	}
	lu.CacheRead = cacheRead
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
	if reason := legTTLBreakdownConflict(c.cacheWrite, extras); reason != "" {
		return LegUsage{}, reason
	}
	legApplyExtras(&lu, c.cacheWrite, extras)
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
		if c.total.Value < rest {
			return LegUsage{}, LegUsageConflictTotalMismatch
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
	parts := legDisjointParts(c.reasoning, lu.InputUncached, lu.CacheRead, lu.OutputVisible, lu.ToolTokens)
	if legAllPresent(parts...) {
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
	var inputSeq, outputSeq uint64
	found := false
	for _, obs := range observations {
		if obs.Origin != metering.OriginLocal {
			continue
		}
		for _, measure := range obs.Measures {
			value, ok := legMeasureInt64(measure)
			if !ok || measure.Key.Component != metering.ComponentTextToken || measure.Key.Unit != metering.UnitToken {
				continue
			}
			switch obs.Boundary {
			case metering.BoundaryBackendEgress:
				if measure.Key.Direction == metering.DirectionInput && (!input.Present || obs.Sequence >= inputSeq) {
					input = Quantity{Value: value, Present: true}
					inputSeq = obs.Sequence
					found = true
				}
			case metering.BoundaryBackendIngress:
				if measure.Key.Direction == metering.DirectionOutput && (!output.Present || obs.Sequence >= outputSeq) {
					output = Quantity{Value: value, Present: true}
					outputSeq = obs.Sequence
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
