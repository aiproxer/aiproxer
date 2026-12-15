package secretguard

import (
	"bytes"
	"cmp"
	"errors"
	"sort"
	"strconv"
	"strings"

	sdk "github.com/aiproxer/aiproxer/pkg/aipsdk/secretguard"
)

var errPrivateOccurrenceSpan = errors.New("secretguard: exact occurrence span unavailable")

// exactPrivateFinding is the feature-private bridge from the exact matcher.
// Its occurrences contain request-local identity only and are discarded before
// a safe SDK finding is returned.
type exactPrivateFinding struct {
	finding     sdk.Finding
	occurrences []betterLeaksOccurrence
	// occurrencesOwned reports the occurrences slice was freshly built by
	// its producer, is referenced by no other finding, and is transferred
	// to the merger, which may retain, append to, sort, and compact it in
	// place instead of copying it. Per-value clone elision is governed by
	// betterLeaksOccurrence.valueOwned, independently of this flag.
	occurrencesOwned bool
	uncoveredCount   int
}

// privateHybridFinding is the merger's transient representation. Occurrences
// are intentionally retained only until public projection has completed.
type privateHybridFinding struct {
	finding       sdk.Finding
	occurrences   []betterLeaksOccurrence
	fallbackCount int
	// normalized reports occurrences are deduplicated, sorted, and hold
	// merger-owned value clones, so later merge stages must not redo that work.
	normalized bool
}

// discoveryReport pairs a caller-borrowed report with a presorted copy of its
// occurrences (duplicates retained) used only for deterministic tie-breaks.
// The sorted slice borrows the report when it holds at most one occurrence.
type discoveryReport struct {
	finding betterLeaksFinding
	sorted  []betterLeaksOccurrence
}

func spanForByteRange(raw []byte, start, end int) (betterLeaksSpan, error) {
	return spanForByteRangeWithLocationIndex(raw, newBetterLeaksLocationIndex(raw), start, end)
}

func spanForByteRangeWithLocationIndex(raw []byte, locationIndex *betterLeaksLocationIndex, start, end int) (betterLeaksSpan, error) {
	if start < 0 || end <= start || end > len(raw) {
		return betterLeaksSpan{}, errPrivateOccurrenceSpan
	}
	if locationIndex == nil {
		return betterLeaksSpan{}, errPrivateOccurrenceSpan
	}
	return locationIndex.spanForByteRange(start, end)
}

// mergeHybridFindings performs the complete private merge and safe projection.
// BetterLeaks facts are supplied by the immutable generation so untrusted rule
// metadata cannot cross the SDK boundary.
func mergeHybridFindings(exact []exactPrivateFinding, discovery []betterLeaksFinding, facts DetectorFacts) ([]sdk.Finding, error) {
	return projectMergedHybridFindings(mergePrivateHybridFindings(exact, discovery), facts)
}

// mergePrivateHybridFindings deduplicates concrete values and spans while they
// are still private. Equal value/span pairs in different canonical locations
// remain distinct because location is part of the identity boundary.
func mergePrivateHybridFindings(exact []exactPrivateFinding, discovery []betterLeaksFinding) []privateHybridFinding {
	exactGroups := make([]privateHybridFinding, 0, len(exact))
	exactIndexes := make(map[privateFindingKey]int, len(exact))
	for _, input := range exact {
		finding := input.finding
		if finding.DetectorID == "" {
			finding.DetectorID = sdk.DetectorIDExact
		}
		occurrences := input.occurrences
		fallback := positiveOccurrenceCount(input.uncoveredCount)
		if len(occurrences) == 0 && fallback == 0 {
			fallback = positiveOccurrenceCount(finding.OccurrenceCount)
		}
		finding.OccurrenceCount = len(occurrences) + fallback
		if finding.OccurrenceCount == 0 {
			continue
		}
		key := privateFindingGroupKey(finding)
		index, exists := exactIndexes[key]
		if !exists {
			exactIndexes[key] = len(exactGroups)
			groupOccurrences := occurrences
			if !input.occurrencesOwned {
				groupOccurrences = append([]betterLeaksOccurrence(nil), occurrences...)
			}
			exactGroups = append(exactGroups, privateHybridFinding{finding: finding, occurrences: groupOccurrences, fallbackCount: fallback})
			continue
		}
		group := &exactGroups[index]
		group.occurrences = append(group.occurrences, occurrences...)
		group.fallbackCount += fallback
		group.finding.OccurrenceCount = len(group.occurrences) + group.fallbackCount
	}

	// Normalize each accumulated group once. The overlap index contains only
	// request-private value/field/span identities and lists actual attributions.
	type overlapKey struct {
		location   string
		occurrence privateOccurrenceKey
	}
	overlaps := make(map[overlapKey][]int)
	if len(discovery) > 0 {
		for i := range exactGroups {
			group := &exactGroups[i]
			normalizePrivateHybridFinding(group)
			for _, occurrence := range group.occurrences {
				key := overlapKey{group.finding.Location, occurrenceKey(occurrence)}
				overlaps[key] = append(overlaps[key], i)
			}
		}
	}

	// Presort each report's occurrences once so the report ordering below
	// compares sorted lists without allocating per comparison. Sorting makes
	// duplicate-report handling independent of worker callback order.
	reports := make([]discoveryReport, len(discovery))
	for i := range discovery {
		reports[i] = discoveryReport{finding: discovery[i], sorted: sortedCopyPrivateOccurrences(discovery[i].occurrences)}
	}
	sort.SliceStable(reports, func(i, j int) bool {
		return compareBetterLeaksFindingsSorted(reports[i].finding, reports[i].sorted, reports[j].finding, reports[j].sorted) < 0
	})

	discoveryGroups := make([]privateHybridFinding, 0, len(reports))
	discoveryIndexes := make(map[privateFindingKey]int, len(reports))
	for _, report := range reports {
		input := report.finding
		all, owned := prepareReportOccurrences(input.occurrences)
		hasPrimary := false
		for _, occurrence := range all {
			hasPrimary = hasPrimary || occurrence.role == betterLeaksOccurrencePrimary
		}
		var residual []betterLeaksOccurrence
		if owned {
			kept := all[:0]
			for _, occurrence := range all {
				key := overlapKey{input.Location, occurrenceKey(occurrence)}
				matches, matched := overlaps[key]
				for _, index := range matches {
					attachBetterLeaksProvenance(&exactGroups[index].finding, input)
				}
				// Reports are ordered by rule/confidence, so the first report
				// supplies the winning provenance. Retain membership but consume
				// attribution lists once, including duplicate multipart reports.
				if len(matches) > 0 {
					overlaps[key] = nil
				}
				if !matched && (!hasPrimary || occurrence.role == betterLeaksOccurrencePrimary) {
					kept = append(kept, occurrence)
				}
			}
			residual = kept
		} else {
			for _, occurrence := range all {
				key := overlapKey{input.Location, occurrenceKey(occurrence)}
				matches, matched := overlaps[key]
				for _, index := range matches {
					attachBetterLeaksProvenance(&exactGroups[index].finding, input)
				}
				if len(matches) > 0 {
					overlaps[key] = nil
				}
				if !matched && (!hasPrimary || occurrence.role == betterLeaksOccurrencePrimary) {
					residual = all
				}
			}
		}
		fallback := 0
		count := primaryOccurrenceCount(residual)
		if len(all) == 0 {
			fallback = positiveOccurrenceCount(input.OccurrenceCount)
			count = fallback
		}
		if count == 0 {
			// A report whose only concrete occurrence overlapped an exact match
			// has already been represented by the exact result.
			continue
		}
		finding := sdk.Finding{
			SourceCategory:  sdk.SourceCategoryUnknown,
			Location:        input.Location,
			OccurrenceCount: count,
			DetectorID:      sdk.DetectorIDBetterLeaks,
			RuleID:          input.RuleID,
			Confidence:      input.Confidence,
		}
		key := privateFindingGroupKey(finding)
		index, exists := discoveryIndexes[key]
		if !exists {
			if !owned && len(residual) > 0 {
				// Final normalization clones values in place, so a stored
				// residual must be a merger-owned slice, never the caller's.
				residual = append([]betterLeaksOccurrence(nil), residual...)
			}
			discoveryIndexes[key] = len(discoveryGroups)
			discoveryGroups = append(discoveryGroups, privateHybridFinding{finding: finding, occurrences: residual, fallbackCount: fallback})
			continue
		}
		group := &discoveryGroups[index]
		group.occurrences = append(group.occurrences, residual...)
		group.fallbackCount += fallback
	}

	merged := append(exactGroups, discoveryGroups...)
	for i := range merged {
		normalizePrivateHybridFinding(&merged[i])
		if merged[i].fallbackCount > 0 && len(merged[i].occurrences) == 0 {
			merged[i].finding.OccurrenceCount = merged[i].fallbackCount
		} else if merged[i].finding.DetectorID == sdk.DetectorIDBetterLeaks {
			merged[i].finding.OccurrenceCount = primaryOccurrenceCount(merged[i].occurrences)
			if merged[i].finding.OccurrenceCount == 0 {
				merged[i].finding.OccurrenceCount = len(merged[i].occurrences)
			}
		} else {
			merged[i].finding.OccurrenceCount = len(merged[i].occurrences) + merged[i].fallbackCount
		}
	}
	sort.SliceStable(merged, func(i, j int) bool {
		return comparePrivateFindings(merged[i], merged[j]) < 0
	})
	return merged
}

func projectMergedHybridFindings(private []privateHybridFinding, facts DetectorFacts) ([]sdk.Finding, error) {
	if len(private) == 0 {
		return nil, nil
	}
	out := make([]sdk.Finding, 0, len(private))
	for _, item := range private {
		finding := item.finding
		if finding.DetectorID == sdk.DetectorIDBetterLeaks {
			projected, err := projectSafeBetterLeaksFinding(betterLeaksFinding{
				RuleID:          finding.RuleID,
				Confidence:      finding.Confidence,
				Location:        finding.Location,
				OccurrenceCount: finding.OccurrenceCount,
			}, facts)
			if err != nil {
				return nil, err
			}
			out = append(out, projected)
			continue
		}
		if err := finding.Validate(); err != nil {
			return nil, errSafeFindingProjection
		}
		out = append(out, finding)
	}
	return out, nil
}

func attachBetterLeaksProvenance(exact *sdk.Finding, discovery betterLeaksFinding) {
	if exact == nil {
		return
	}
	if exact.RuleID == "" || discovery.RuleID < exact.RuleID || (discovery.RuleID == exact.RuleID && discovery.Confidence < exact.Confidence) {
		exact.RuleID = discovery.RuleID
		exact.Confidence = discovery.Confidence
	}
}

// primaryOccurrenceCount counts primary occurrences in an already
// deduplicated list, falling back to the full list when none are primary.
// Callers pass deduplicated lists, so no second uniqueness pass is needed.
func primaryOccurrenceCount(occurrences []betterLeaksOccurrence) int {
	count := 0
	for _, occurrence := range occurrences {
		if occurrence.role == betterLeaksOccurrencePrimary {
			count++
		}
	}
	if count == 0 {
		return len(occurrences)
	}
	return count
}

// normalizePrivateHybridFinding deduplicates, sorts, and clones occurrence
// values exactly once. The group's slice must be merger-owned: exact groups
// hold accumulation copies or adopted exclusively-owned producer slices and
// discovery groups hold owned residuals, while caller-borrowed discovery
// inputs are copied before they can be stored. Values already marked owned
// by their producer are retained without a second clone; unowned values in
// mixed groups are still cloned individually.
func normalizePrivateHybridFinding(group *privateHybridFinding) {
	if group.normalized {
		return
	}
	group.occurrences = dedupPrivateOccurrencesInPlace(group.occurrences)
	sortPrivateOccurrencesInPlace(group.occurrences)
	for i := range group.occurrences {
		if group.occurrences[i].valueOwned {
			continue
		}
		group.occurrences[i].value = bytes.Clone(group.occurrences[i].value)
		group.occurrences[i].valueOwned = true
	}
	group.normalized = true
}

// prepareReportOccurrences deduplicates one report's occurrences with
// first-occurrence-wins semantics. Reports of at most one occurrence borrow
// the caller's slice read-only; larger reports are copied first so the
// caller-borrowed input is never sorted or compacted in place. Values are
// deliberately not cloned here: overlapping reports are discarded without
// paying for clones, and surviving occurrences are cloned once during
// group normalization.
func prepareReportOccurrences(in []betterLeaksOccurrence) ([]betterLeaksOccurrence, bool) {
	if len(in) <= 1 {
		return in, false
	}
	out := append([]betterLeaksOccurrence(nil), in...)
	return dedupPrivateOccurrencesInPlace(out), true
}

func samePrivateOccurrence(occurrences []betterLeaksOccurrence, want betterLeaksOccurrence) bool {
	for _, occurrence := range occurrences {
		if privateOccurrenceEqual(occurrence, want) {
			return true
		}
	}
	return false
}

// privateOccurrenceEqual deliberately ignores detector role, rule and decode
// representation: the same bytes at the same span are one concrete occurrence.
func privateOccurrenceEqual(left, right betterLeaksOccurrence) bool {
	return left.fieldID == right.fieldID && left.span == right.span && bytes.Equal(left.value, right.value)
}

// linearDedupLimit bounds the slices deduplicated by linear scan against
// the retained output; larger slices use a hash index instead.
const linearDedupLimit = 64

// dedupPrivateOccurrencesInPlace removes later duplicates from a
// merger-owned slice, keeping the first occurrence of each identity.
func dedupPrivateOccurrencesInPlace(in []betterLeaksOccurrence) []betterLeaksOccurrence {
	if len(in) <= 1 {
		return in
	}
	kept := in[:0]
	if len(in) <= linearDedupLimit {
		for _, occurrence := range in {
			if !samePrivateOccurrence(kept, occurrence) {
				kept = append(kept, occurrence)
			}
		}
		return kept
	}
	seen := make(map[privateOccurrenceKey]struct{}, len(in))
	for _, occurrence := range in {
		key := occurrenceKey(occurrence)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		kept = append(kept, occurrence)
	}
	return kept
}

// uniquePrivateOccurrences returns a fresh deduplicated slice whose values
// are clones, leaving the input untouched.
func uniquePrivateOccurrences(in []betterLeaksOccurrence) []betterLeaksOccurrence {
	if len(in) == 0 {
		return nil
	}
	out := make([]betterLeaksOccurrence, 0, len(in))
	if len(in) <= linearDedupLimit {
		for _, occurrence := range in {
			if samePrivateOccurrence(out, occurrence) {
				continue
			}
			occurrence.value = bytes.Clone(occurrence.value)
			out = append(out, occurrence)
		}
		return out
	}
	seen := make(map[privateOccurrenceKey]struct{}, len(in))
	for _, occurrence := range in {
		key := occurrenceKey(occurrence)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		occurrence.value = bytes.Clone(occurrence.value)
		out = append(out, occurrence)
	}
	return out
}

// privateOccurrenceKey encodes complete private identity, not a public hash.
// String conversion owns its bytes; no unsafe alias or request-external state is used.
type privateOccurrenceKey struct {
	fieldID string
	span    betterLeaksSpan
	value   string
}

func occurrenceKey(occurrence betterLeaksOccurrence) privateOccurrenceKey {
	return privateOccurrenceKey{occurrence.fieldID, occurrence.span, string(occurrence.value)}
}

func comparePrivateOccurrenceOrder(left, right betterLeaksOccurrence) int {
	if left.span != right.span {
		return compareBetterLeaksSpans(left.span, right.span)
	}
	if c := bytes.Compare(left.value, right.value); c != 0 {
		return c
	}
	if c := cmp.Compare(left.ruleID, right.ruleID); c != 0 {
		return c
	}
	if c := cmp.Compare(left.role, right.role); c != 0 {
		return c
	}
	return cmp.Compare(left.representation, right.representation)
}

func sortPrivateOccurrencesInPlace(occurrences []betterLeaksOccurrence) {
	if len(occurrences) <= 1 {
		return
	}
	sort.SliceStable(occurrences, func(i, j int) bool {
		return comparePrivateOccurrenceOrder(occurrences[i], occurrences[j]) < 0
	})
}

// sortedCopyPrivateOccurrences returns a stably sorted copy, retaining
// duplicates. Inputs of at most one occurrence are returned as-is because
// they are already sorted and callers only read them.
func sortedCopyPrivateOccurrences(in []betterLeaksOccurrence) []betterLeaksOccurrence {
	if len(in) <= 1 {
		return in
	}
	out := append([]betterLeaksOccurrence(nil), in...)
	sortPrivateOccurrencesInPlace(out)
	return out
}

type privateFindingKey struct {
	location, detectorID, reference string
	source                          sdk.SourceCategory
	ruleID, confidence, aliases     string
}

func privateFindingGroupKey(finding sdk.Finding) privateFindingKey {
	// Length prefixes distinguish arbitrary alias bytes and list boundaries.
	var aliases strings.Builder
	for _, alias := range finding.Aliases {
		aliases.WriteString(strconv.Itoa(len(alias)))
		aliases.WriteByte(':')
		aliases.WriteString(alias)
	}
	return privateFindingKey{
		finding.Location, finding.DetectorID, finding.SecretRefName,
		finding.SourceCategory, finding.RuleID, finding.Confidence, aliases.String(),
	}
}

func comparePrivateFindings(left, right privateHybridFinding) int {
	if c := cmp.Compare(left.finding.Location, right.finding.Location); c != 0 {
		return c
	}
	if c := cmp.Compare(detectorPriority(left.finding.DetectorID), detectorPriority(right.finding.DetectorID)); c != 0 {
		return c
	}
	if c := cmp.Compare(left.finding.RuleID, right.finding.RuleID); c != 0 {
		return c
	}
	if c := cmp.Compare(left.finding.SecretRefName, right.finding.SecretRefName); c != 0 {
		return c
	}
	if c := cmp.Compare(string(left.finding.SourceCategory), string(right.finding.SourceCategory)); c != 0 {
		return c
	}
	if c := cmp.Compare(left.finding.Confidence, right.finding.Confidence); c != 0 {
		return c
	}
	if c := compareStringSlices(left.finding.Aliases, right.finding.Aliases); c != 0 {
		return c
	}
	if c := cmp.Compare(left.finding.OccurrenceCount, right.finding.OccurrenceCount); c != 0 {
		return c
	}
	return compareSortedPrivateOccurrenceLists(left.occurrences, right.occurrences)
}

func compareStringSlices(left, right []string) int {
	for i := 0; i < len(left) && i < len(right); i++ {
		if c := cmp.Compare(left[i], right[i]); c != 0 {
			return c
		}
	}
	return cmp.Compare(len(left), len(right))
}

func compareSortedPrivateOccurrenceLists(left, right []betterLeaksOccurrence) int {
	for i := 0; i < len(left) && i < len(right); i++ {
		if c := compareBetterLeaksSpans(left[i].span, right[i].span); c != 0 {
			return c
		}
		if c := bytes.Compare(left[i].value, right[i].value); c != 0 {
			return c
		}
	}
	return cmp.Compare(len(left), len(right))
}

func compareBetterLeaksSpans(left, right betterLeaksSpan) int {
	for _, pair := range [][2]int{{left.StartLine, right.StartLine}, {left.EndLine, right.EndLine}, {left.StartColumn, right.StartColumn}, {left.EndColumn, right.EndColumn}} {
		if c := cmp.Compare(pair[0], pair[1]); c != 0 {
			return c
		}
	}
	return 0
}

func detectorPriority(detector string) int {
	if detector == sdk.DetectorIDExact || detector == "" {
		return 0
	}
	return 1
}

func positiveOccurrenceCount(count int) int {
	if count < 0 {
		return 0
	}
	return count
}

func compareBetterLeaksFindingsSorted(left betterLeaksFinding, leftSorted []betterLeaksOccurrence, right betterLeaksFinding, rightSorted []betterLeaksOccurrence) int {
	if c := cmp.Compare(left.Location, right.Location); c != 0 {
		return c
	}
	if c := cmp.Compare(left.RuleID, right.RuleID); c != 0 {
		return c
	}
	if c := cmp.Compare(left.Confidence, right.Confidence); c != 0 {
		return c
	}
	return compareSortedPrivateOccurrenceLists(leftSorted, rightSorted)
}
