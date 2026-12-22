package pathvirtualization

import (
	"bytes"
	"strings"
)

// This file is the V2 lexical engine: one forward, tool-agnostic pass in
// each direction over arbitrary text. VirtualizeText replaces real roots
// (and well-formed legacy V1 aliases of active roots) with V2 aliases;
// ExpandText replaces recognized V2 and legacy V1 aliases with real roots
// under a fail-closed or pass-through embedded-alias policy. Neither
// direction re-scans bytes it has already emitted, allocates when nothing
// changes, or invents a volume for text that does not spell one.

// EmbeddedAliasPolicy decides what ExpandText does with a reserved alias it
// cannot expand against the current MappingSet.
type EmbeddedAliasPolicy uint8

const (
	// EmbeddedAliasReject is the fail-closed policy for tool calls: any
	// malformed, stale, wrong-flavor, wrong-drive, or ambiguous reserved
	// alias refuses the whole expansion. It is the zero value so an unset
	// policy cannot silently pass aliases through.
	EmbeddedAliasReject EmbeddedAliasPolicy = iota
	// EmbeddedAliasPassThrough expands every valid current-workspace alias,
	// leaves invalid aliases byte-identical, and counts them for callers.
	// It suits streamed prose surfaces that must keep flowing.
	EmbeddedAliasPassThrough
)

// String returns the fixed label of a policy, or "unknown" outside the
// closed vocabulary.
func (p EmbeddedAliasPolicy) String() string {
	switch p {
	case EmbeddedAliasReject:
		return "reject"
	case EmbeddedAliasPassThrough:
		return "pass_through"
	default:
		return "unknown"
	}
}

// TextStats holds bounded, content-free counters for one VirtualizeText
// pass. Byte counts describe the input and output strings exactly.
type TextStats struct {
	// Eligible counts successful real-root and legacy-V1 matches.
	Eligible int
	// Rewritten counts real roots replaced by V2 aliases.
	Rewritten int
	// V1Normalized counts legacy V1 aliases replaced by V2 aliases.
	V1Normalized int
	// BytesBefore is len(text) as passed.
	BytesBefore int
	// BytesAfter is the length of the returned string.
	BytesAfter int
}

// ExpandTextOutcome is the bounded result of one ExpandText pass. Under
// EmbeddedAliasReject a refusal returns no text at all; under
// EmbeddedAliasPassThrough Refused is always false.
type ExpandTextOutcome struct {
	// Refused reports that expansion was refused and "" was returned.
	Refused bool
	// Result is the first bounded outcome encountered in scan order, or
	// ExpandResultNotApplicable when no reserved alias was recognized. A
	// refusal always reports the problem that caused it.
	Result ExpandResult
	// Expanded counts aliases replaced by real roots.
	Expanded int
	// Malformed counts recognized reserved aliases that are not
	// well-formed.
	Malformed int
	// Mismatched counts well-formed aliases that do not name an active
	// entry: stale tags, wrong flavor or drive, inactive margins, and tag
	// collisions.
	Mismatched int
}

// LongestAliasRootLen returns the longest active V2 virtual root length in
// the set, or zero for an inert set. For a bound independent of the set's
// roots, use MaxV2AliasRootLen.
func LongestAliasRootLen(mappings MappingSet) int {
	longest := 0
	for _, e := range mappings.entries {
		if e.mapping.Active && len(e.mapping.VirtualRoot) > longest {
			longest = len(e.mapping.VirtualRoot)
		}
	}
	return longest
}

// VirtualizeText replaces occurrences of active real roots in text with
// their V2 virtual roots in a single linear scan, preserving every suffix
// byte. A child occurrence consumes the matchable root plus its one
// boundary separator and emits the virtual root, which already ends with
// the flavor separator, so no separator is doubled. A bare occurrence
// consumes the matchable root and omits the alias's trailing separator when
// the source had none (or preserves one separator when the source had a
// trailing separator). Expansion of a bare alias returns the stored
// authoritative root spelling, so a bare round trip is byte-exact when the
// text spells the stored root exactly, trailing separator included; a
// differently spelled trailing separator normalizes to the stored spelling.
// Well-formed legacy V1 aliases naming
// an active root are normalized to the same V2 form; stale or malformed
// aliases are left byte-identical for inbound handling. A spelled volume
// head (a drive colon, in plain, mangled, or extended form) is one lexical
// unit: a root spelled after it belongs to that volume's flavor, so the
// scan resumes at the first segment below the head instead of matching
// inside it. When nothing matches, text is returned verbatim with zero
// allocations.
func VirtualizeText(text string, mappings MappingSet) (string, TextStats) {
	stats := TextStats{BytesBefore: len(text)}
	if len(mappings.entries) == 0 {
		stats.BytesAfter = len(text)
		return text, stats
	}
	var b strings.Builder
	last, i := 0, 0
	for i < len(text) {
		if !v2LeftBoundary(text, i) {
			i++
			continue
		}
		if entry, advance, withSep, ok := v2MatchRealRoot(text, i, mappings); ok {
			stats.Eligible++
			stats.Rewritten++
			b.WriteString(text[last:i])
			if withSep {
				b.WriteString(entry.VirtualRoot)
			} else {
				b.WriteString(entry.VirtualRoot[:len(entry.VirtualRoot)-1])
			}
			i += advance
			last = i
			continue
		}
		if isSeparator(text[i]) || isASCIILetter(text[i]) {
			if advance, virtual, ok := v2MatchV1At(text, i, mappings); ok {
				stats.Eligible++
				stats.V1Normalized++
				b.WriteString(text[last:i])
				b.WriteString(virtual)
				i += advance
				last = i
				continue
			}
		}
		if headEnd, ok := v2VolumeHeadEnd(text[i:]); ok {
			i += headEnd
			continue
		}
		i++
	}
	if stats.Rewritten == 0 && stats.V1Normalized == 0 {
		stats.BytesAfter = len(text)
		return text, stats
	}
	b.WriteString(text[last:])
	out := b.String()
	stats.BytesAfter = len(out)
	return out, stats
}

// ExpandText replaces recognized V2 and legacy V1 alias roots in text with
// real roots. Recognition happens only at a safe left boundary, so an alias
// segment nested below an ordinary segment is never hijacked. A segment is
// in the V2 reserved namespace when it starts with `.aip` under ASCII case
// folding followed by an ASCII digit; it is well-formed only with exactly
// seven digits and a valid terminator (exact lowercase prefix on POSIX).
//
// Child aliases expand to the stored authoritative root spelling plus the
// untouched suffix after the alias's boundary separator. Windows matching
// folds case and separator style outbound, so expansion of a folded
// spelling likewise returns the authoritative spelling; only the suffix
// bytes are preserved exactly.
//
// Under EmbeddedAliasReject the first malformed or mismatched alias returns
// "" with Refused set and its bounded ExpandResult; partially expanded text
// is never returned. Under EmbeddedAliasPassThrough valid aliases expand,
// invalid aliases stay byte-identical, and counters record both. A
// recognized alias is consumed as one lexical unit even when pass-through
// leaves it in place, so its volume head is never rescanned as another
// alias of a different flavor.
func ExpandText(text string, mappings MappingSet, policy EmbeddedAliasPolicy) (string, ExpandTextOutcome) {
	var outcome ExpandTextOutcome
	var b strings.Builder
	last, i := 0, 0
	expandedAny := false
	for i < len(text) {
		if !v2LeftBoundary(text, i) || (!isSeparator(text[i]) && !isASCIILetter(text[i])) {
			i++
			continue
		}
		cand, recognized := v2RecognizeExpandCandidate(text[i:], mappings)
		if !recognized {
			i++
			continue
		}
		if !cand.wellFormed || !cand.found {
			problem := ExpandResultWorkspaceMismatch
			if !cand.wellFormed {
				outcome.Malformed++
				problem = ExpandResultMalformedReservedAlias
			} else {
				outcome.Mismatched++
			}
			if policy != EmbeddedAliasPassThrough {
				outcome.Refused = true
				outcome.Result = problem
				outcome.Expanded = 0
				return "", outcome
			}
			outcome.Result = firstExpandResult(outcome.Result, problem)
			i += cand.advance
			continue
		}
		outcome.Expanded++
		expandedAny = true
		outcome.Result = firstExpandResult(outcome.Result, ExpandResultExpanded)
		b.WriteString(text[last:i])
		b.WriteString(cand.repl)
		i += cand.advance
		last = i
	}
	if !expandedAny {
		return text, outcome
	}
	b.WriteString(text[last:])
	return b.String(), outcome
}

// firstExpandResult keeps the first bounded outcome encountered in scan
// order; later outcomes still move the counters, never the headline result.
func firstExpandResult(current, problem ExpandResult) ExpandResult {
	if current == ExpandResultNotApplicable {
		return problem
	}
	return current
}

// ScanReservedAliasAny reports whether raw bytes spell either the legacy V1
// or the V2 reserved namespace anywhere inside them, over the literal bytes
// and their JSON \uXXXX-unescaped projection. V2 recognition mirrors the V1
// raw scanner: the `.aip` prefix (ASCII-folded) must start a segment —
// preceded by a separator or the first byte — and be followed by an ASCII
// digit, with a segment of exactly `.aip` plus seven digits counting as
// well-formed. A well-formed answer wins over a malformed one.
func ScanReservedAliasAny(raw []byte) ReservedAliasPresence {
	presence := maxPresence(scanReservedAliasSpelling(raw), scanV2ReservedSpelling(raw))
	presence = maxPresence(presence, scanV1BareMarkerSpelling(raw))
	if presence == ReservedAliasWellFormed {
		return presence
	}
	if bytes.Contains(raw, jsonUnicodeEscape) {
		projected := unescapeJSONProjection(raw)
		presence = maxPresence(presence, scanReservedAliasSpelling(projected))
		presence = maxPresence(presence, scanV2ReservedSpelling(projected))
		presence = maxPresence(presence, scanV1BareMarkerSpelling(projected))
	}
	return presence
}

// scanV1BareMarkerSpelling reports a truncated V1 marker segment terminated
// by a safe right delimiter. The frozen raw scanner requires a separator or
// end of input after the marker, so it reads a space- or quote-terminated
// bare marker as absent, while text recognition refuses the same spelling
// as malformed; keeping the two vocabularies in agreement ensures text the
// scan calls reserved-free really is reserved-free for a round trip.
func scanV1BareMarkerSpelling(raw []byte) ReservedAliasPresence {
	for offset := 0; ; {
		start, found := indexReservedMarker(raw, offset)
		if !found {
			return ReservedAliasAbsent
		}
		if !isSegmentBoundaryBefore(raw, start) {
			offset = start + 1
			continue
		}
		after := start + len(reservedNamespaceV1)
		if after < len(raw) && isV2RightDelimiter(raw[after]) {
			return ReservedAliasMalformedTag
		}
		offset = after
	}
}

func scanV2ReservedSpelling(raw []byte) ReservedAliasPresence {
	presence := ReservedAliasAbsent
	for offset := 0; ; {
		start, found := indexV2Marker(raw, offset)
		if !found {
			return presence
		}
		if !isSegmentBoundaryBefore(raw, start) {
			offset = start + 1
			continue
		}
		after := start + len(V2AliasSegmentPrefix)
		if after >= len(raw) || !isASCIIDigit(raw[after]) {
			offset = start + 1
			continue
		}
		// Bound the segment read to one byte past the well-formed width:
		// a longer segment is malformed regardless of what follows, and a
		// shorter one ends at a separator, safe right delimiter, or end of input.
		limit := min(after+V2TagDigits+1, len(raw))
		end := after
		for end < limit && !isSeparator(raw[end]) && !isV2RightDelimiter(raw[end]) {
			end++
		}
		if end-start == len(V2AliasSegmentPrefix)+V2TagDigits {
			allDigits := true
			for _, c := range raw[after:end] {
				if !isASCIIDigit(c) {
					allDigits = false
					break
				}
			}
			if allDigits {
				return ReservedAliasWellFormed
			}
		}
		presence = maxPresence(presence, ReservedAliasMalformedTag)
		offset = after
	}
}

func indexV2Marker(raw []byte, from int) (int, bool) {
	const markerLen = 4 // len(".aip")
	for offset := from; offset+markerLen <= len(raw); {
		gap := bytes.IndexByte(raw[offset:len(raw)-markerLen+1], '.')
		if gap < 0 {
			return 0, false
		}
		start := offset + gap
		if v2MarkerAt(raw, start) {
			return start, true
		}
		offset = start + 1
	}
	return 0, false
}

func v2MarkerAt(raw []byte, start int) bool {
	if start+len(V2AliasSegmentPrefix) > len(raw) {
		return false
	}
	for i := range V2AliasSegmentPrefix {
		if toLowerASCII(raw[start+i]) != toLowerASCII(V2AliasSegmentPrefix[i]) {
			return false
		}
	}
	return true
}

func isV2LeftDelimiter(b byte) bool {
	switch b {
	case ' ', '\t', '\r', '\n', '"', '\'', '`', '(', '[', '{', '<', '>', '=', ',', ';', ':', '|', '&', '@':
		return true
	default:
		return false
	}
}

func isV2RightDelimiter(b byte) bool {
	switch b {
	case ' ', '\t', '\r', '\n', '"', '\'', '`', ')', ']', '}', '>', '<', ',', ';', ':', '|', '&':
		return true
	default:
		return false
	}
}

func v2LeftBoundary(text string, i int) bool {
	return i == 0 || isV2LeftDelimiter(text[i-1])
}

// v2MatchRealRoot tries active entries longest-matchable-first (the stored
// order) at text[i:]. A match needs a flavor-separator or safe-delimiter
// right boundary; when the byte after a longer root fails the boundary, a
// shorter ancestor root may still legitimately match, so iteration
// continues instead of giving up. advance counts the root plus the
// boundary separator run when present (withSep == true): separators the
// text spells beyond the matchable root are part of this root's own
// trailing-separator spelling, so up to the stored run is consumed with
// the root (at least the one boundary separator) and any remainder stays
// suffix. Consuming only the first separator would leave the rest of a
// multi-separator stored run to be re-emitted after expansion prepends
// the full stored root, inventing separators the text never had.
func v2MatchRealRoot(text string, i int, mappings MappingSet) (V2Mapping, int, bool, bool) {
	for _, stored := range mappings.entries {
		entry := stored.mapping
		if !entry.Active {
			continue
		}
		root := stored.matchable
		if root == "" || i+len(root) > len(text) || !segmentEqual(entry.Flavor, text[i:i+len(root)], root) {
			continue
		}
		end := i + len(root)
		if end == len(text) {
			return entry, end - i, false, true
		}
		next := text[end]
		if isFlavorSeparator(entry.Flavor, next) {
			trail := len(entry.RealRoot) - len(root)
			if trail == 0 {
				trail = 1
			}
			advance := 1
			for advance < trail && end+advance < len(text) && isFlavorSeparator(entry.Flavor, text[end+advance]) {
				advance++
			}
			return entry, end - i + advance, true, true
		}
		if isV2RightDelimiter(next) {
			return entry, end - i, false, true
		}
	}
	return V2Mapping{}, 0, false, false
}

// v2MatchV1At recognizes a well-formed legacy V1 alias at text[i:] naming
// exactly one active entry and reports V2 normalization: advance past the
// alias root plus at most one boundary separator, and the entry's V2
// virtual root to emit.
func v2MatchV1At(text string, i int, mappings MappingSet) (advance int, virtual string, ok bool) {
	cand, reserved := parseTextReservedAlias(text[i:], false)
	if !reserved || !cand.alias.wellFormed {
		return 0, "", false
	}
	entry, found := v2FindV1Entry(mappings, cand.alias)
	if !found {
		return 0, "", false
	}
	if cand.hasSep {
		return cand.rootLen + 1, entry.VirtualRoot, true
	}
	return cand.rootLen, entry.VirtualRoot[:len(entry.VirtualRoot)-1], true
}

// v2FindV1Entry resolves a well-formed V1 alias to its unique active entry:
// flavor, drive, and V1 tag must all match, and a (Flavor, V1Tag) collision
// disables lookup for the key.
func v2FindV1Entry(mappings MappingSet, alias reservedAlias) (V2Mapping, bool) {
	if mappings.v1Collided(alias.flavor, alias.tag) {
		return V2Mapping{}, false
	}
	var found V2Mapping
	count := 0
	for _, stored := range mappings.entries {
		entry := stored.mapping
		if !entry.Active ||
			entry.Flavor != alias.flavor ||
			aliasDrive(entry.Flavor, entry.RealRoot) != alias.drive ||
			!segmentEqual(alias.flavor, alias.tag, entry.V1Tag) {
			continue
		}
		found = entry
		count++
	}
	if count != 1 {
		return V2Mapping{}, false
	}
	return found, true
}

func v2FindV2Entry(mappings MappingSet, cand v2AliasCandidate) (V2Mapping, bool) {
	var found V2Mapping
	count := 0
	for _, stored := range mappings.entries {
		entry := stored.mapping
		if !entry.Active ||
			entry.Flavor != cand.flavor ||
			entry.V2Tag != cand.tag ||
			aliasDrive(entry.Flavor, entry.RealRoot) != cand.drive {
			continue
		}
		found = entry
		count++
	}
	if count != 1 {
		return V2Mapping{}, false
	}
	return found, true
}

const (
	v2TermEOF = iota
	v2TermSep
	v2TermDelim
)

// v2AliasCandidate is one recognized V2 alias root at a candidate position:
// reserved is reported separately so malformed candidates can fail closed
// instead of passing through as ordinary words.
type v2AliasCandidate struct {
	flavor     PathFlavor
	drive      byte
	tag        string
	endSeg     int // offset in s just past the tag segment
	term       int // v2TermEOF, v2TermSep, or v2TermDelim
	wellFormed bool
}

// parseV2AliasCandidate recognizes a V2 alias root at the head of s. The
// second result reports reserved-namespace membership only; wellFormed
// carries the frozen-shape verdict. Segment scanning stops at either
// separator or a safe right delimiter, and a POSIX alias terminated by a
// backslash is recognized but malformed, mirroring takeSegment's strictness.
func parseV2AliasCandidate(s string) (v2AliasCandidate, bool) {
	flavor, drive, segStart, ok := v2AliasHead(s)
	if !ok {
		return v2AliasCandidate{}, false
	}
	end := segStart
	for end < len(s) && !isSeparator(s[end]) && !isV2RightDelimiter(s[end]) {
		end++
	}
	segment := s[segStart:end]
	if !isV2ReservedSegment(segment) {
		return v2AliasCandidate{}, false
	}
	cand := v2AliasCandidate{flavor: flavor, drive: drive, endSeg: end}
	switch {
	case end >= len(s):
		cand.term = v2TermEOF
	case isSeparator(s[end]):
		cand.term = v2TermSep
	default:
		cand.term = v2TermDelim
	}
	cand.wellFormed = len(segment) == len(V2AliasSegmentPrefix)+V2TagDigits &&
		v2TagPrefixOK(flavor, segment) &&
		v2AllDigitsString(segment[len(V2AliasSegmentPrefix):]) &&
		(cand.term != v2TermSep || flavor != FlavorPOSIX || s[end] != backslashSeparator)
	if cand.wellFormed {
		cand.tag = segment[len(V2AliasSegmentPrefix):]
	}
	return cand, true
}

func v2TagPrefixOK(flavor PathFlavor, segment string) bool {
	if flavor == FlavorPOSIX {
		return segment[:len(V2AliasSegmentPrefix)] == V2AliasSegmentPrefix
	}
	return hasPrefixFoldASCII(segment, V2AliasSegmentPrefix)
}

func v2AllDigitsString(s string) bool {
	for i := 0; i < len(s); i++ {
		if !isASCIIDigit(s[i]) {
			return false
		}
	}
	return true
}

// v2VolumeHead locates a spelled volume head at the head of s and returns
// its flavor, drive (0 outside drive flavors), and the offset of the first
// segment below it: canonical extended heads first, then the mangled
// separator-plus-drive lookalike, then the plain drive form.
func v2VolumeHead(s string) (flavor PathFlavor, drive byte, next int, ok bool) {
	if f, d, start, found := v2ExtendedHead(s); found {
		return f, d, start, true
	}
	if run := separatorRunAt(s, 0); run > 0 {
		if d, next, found := driveVolumeAt(s, run); found {
			return FlavorWindowsDrive, d, next, true
		}
	}
	if d, next, found := driveVolumeAt(s, 0); found {
		return FlavorWindowsDrive, d, next, true
	}
	return 0, 0, 0, false
}

// v2AliasHead locates the alias segment for every recognized head spelling
// and returns its flavor, drive (0 outside drive flavors), and the segment
// start offset in s: the volume heads of [v2VolumeHead], plain UNC
// (exactly `\\`), and POSIX.
func v2AliasHead(s string) (flavor PathFlavor, drive byte, segStart int, ok bool) {
	if len(s) == 0 {
		return 0, 0, 0, false
	}
	if f, d, start, found := v2VolumeHead(s); found {
		return f, d, start, true
	}
	if len(s) >= 2 && s[0] == backslashSeparator && s[1] == backslashSeparator {
		return FlavorWindowsUNC, 0, 2, true
	}
	if s[0] == slashSeparator {
		n := 0
		for n < len(s) && s[n] == slashSeparator {
			n++
		}
		return FlavorPOSIX, 0, n, true
	}
	return 0, 0, 0, false
}

// v2ExtendedHead parses a separator run, `?`, a separator run, and then an
// extended drive or the UNC marker. Canonical `\\?\` and mangled `//?/`
// spellings share this path; a head that spells neither volume is not an
// extended head at all.
func v2ExtendedHead(s string) (flavor PathFlavor, drive byte, segStart int, ok bool) {
	run := separatorRunAt(s, 0)
	if run == 0 || run >= len(s) || s[run] != extendedQuery {
		return 0, 0, 0, false
	}
	p := run + 1
	p += separatorRunAt(s, p)
	if p == run+1 {
		return 0, 0, 0, false
	}
	if d, next, found := driveVolumeAt(s, p); found {
		return FlavorWindowsExtendedDrive, d, next, true
	}
	if hasPrefixFoldASCII(s[p:], uncMarker) {
		after := p + len(uncMarker)
		if r := separatorRunAt(s, after); r > 0 {
			return FlavorWindowsExtendedUNC, 0, after + r, true
		}
	}
	return 0, 0, 0, false
}

// v2ExpandCandidate is one recognized reserved alias in text, already
// resolved against the set: wellFormed and found split the malformed and
// workspace-mismatch refusals, repl is the expansion text for a found
// candidate, and advance is how many bytes the candidate consumes (its
// root plus at most one boundary separator). Consuming the whole candidate
// even on a pass-through refusal keeps its volume head from being
// rescanned as a second, differently-flavored alias.
type v2ExpandCandidate struct {
	wellFormed bool
	found      bool
	repl       string
	advance    int
}

// v2RecognizeExpandCandidate recognizes one reserved alias at the head of
// s, V2 first and legacy V1 second, and resolves it against mappings.
func v2RecognizeExpandCandidate(s string, mappings MappingSet) (v2ExpandCandidate, bool) {
	if cand, reserved := parseV2AliasCandidate(s); reserved {
		out := v2ExpandCandidate{wellFormed: cand.wellFormed, advance: cand.endSeg}
		sep := ""
		if cand.term == v2TermSep {
			sep = s[cand.endSeg : cand.endSeg+1]
			out.advance++
		}
		if cand.wellFormed {
			if entry, found := v2FindV2Entry(mappings, cand); found {
				out.found = true
				out.repl = joinRootSuffix(entry.Flavor, entry.RealRoot, sep)
			}
		}
		return out, true
	}
	if cand, reserved := parseTextReservedAlias(s, true); reserved {
		out := v2ExpandCandidate{wellFormed: cand.alias.wellFormed, advance: cand.advance()}
		if cand.alias.wellFormed {
			if entry, found := v2FindV1Entry(mappings, cand.alias); found {
				out.found = true
				sep := ""
				if cand.hasSep {
					sep = s[cand.rootLen : cand.rootLen+1]
				}
				out.repl = joinRootSuffix(entry.Flavor, entry.RealRoot, sep)
			}
		}
		return out, true
	}
	return v2ExpandCandidate{}, false
}

// v1TextCandidate is one legacy V1 reserved alias as embedded in text: the
// frozen whole-path parse plus the consumed root length in text, which the
// whole-path rest cannot express for a bare alias terminated by a text
// delimiter. hasSep reports the separator-terminated (child) form.
type v1TextCandidate struct {
	alias   reservedAlias
	rootLen int
	hasSep  bool
}

// advance returns the bytes to consume for this candidate: its root plus
// one boundary separator when present, always at least one byte so callers
// make progress on a malformed candidate with no measurable span.
func (c v1TextCandidate) advance() int {
	n := c.rootLen
	if c.hasSep {
		n++
	}
	if n == 0 {
		return 1
	}
	return n
}

// parseTextReservedAlias adapts the frozen whole-path V1 recognizer to
// embedded text. A well-formed whole-path parse is used as-is. Otherwise,
// when the reserved marker matched but the tag segment swallowed the
// surrounding prose (a bare alias before a delimiter such as a space or a
// quote), the tag segment's end is located lexically and the prefix up to
// it is reparsed: well-formed there, the alias is bare and delimiter-
// terminated. A still-malformed candidate reports the same lexical span
// so pass-through handling can consume it as one unit. detectBareMarker
// additionally reports a truncated marker segment the whole-path parse
// cannot see (see v1BareMarkerCandidate); only inbound expansion needs it,
// because outbound normalization consumes well-formed candidates only and
// a bare malformed marker could never change its result.
func parseTextReservedAlias(s string, detectBareMarker bool) (v1TextCandidate, bool) {
	alias, reserved := parseReservedAlias(s)
	if !reserved {
		if detectBareMarker {
			return v1BareMarkerCandidate(s)
		}
		return v1TextCandidate{}, false
	}
	if alias.wellFormed {
		rootLen := len(s) - len(alias.rest)
		return v1TextCandidate{
			alias:   alias,
			rootLen: rootLen,
			hasSep:  len(alias.rest) > 0 && isSeparator(alias.rest[0]),
		}, true
	}
	end, ok := v1TagSegmentEnd(s)
	if !ok {
		return v1TextCandidate{alias: alias}, true
	}
	hasSep := end < len(s) && isSeparator(s[end])
	if end < len(s) && isV2RightDelimiter(s[end]) {
		if cut, cutReserved := parseReservedAlias(s[:end]); cutReserved && cut.wellFormed {
			return v1TextCandidate{alias: cut, rootLen: end}, true
		}
	}
	return v1TextCandidate{alias: alias, rootLen: end, hasSep: hasSep}, true
}

// v1BareMarkerCandidate recognizes a truncated legacy V1 alias whose
// marker segment is terminated by a text delimiter (or by end of a volume
// that cannot complete). parseReservedAlias cannot see that spelling: its
// segment split reads the delimiter and surrounding prose into the marker
// segment, so the marker never matches and recognition fails open. The
// candidate is malformed by construction: a marker below a recognized
// volume head with no valid tag segment following it. Its span is the same
// lexical tag-segment end the malformed whole-path parse reports, so
// pass-through handling consumes it as one unit.
func v1BareMarkerCandidate(s string) (v1TextCandidate, bool) {
	if len(s) == 0 {
		return v1TextCandidate{}, false
	}
	// Every head v2AliasHead recognizes starts with a separator or a plain
	// drive volume; an ordinary word starting otherwise cannot be a bare
	// marker, so skip the head parse at the many letter candidates prose
	// scan positions produce.
	if !isSeparator(s[0]) {
		if _, _, ok := driveVolumeAt(s, 0); !ok {
			return v1TextCandidate{}, false
		}
	}
	flavor, drive, segStart, ok := v2AliasHead(s)
	if !ok {
		return v1TextCandidate{}, false
	}
	end := segStart
	for end < len(s) && !isSeparator(s[end]) && !isV2RightDelimiter(s[end]) {
		end++
	}
	if !segmentEqual(flavor, s[segStart:end], reservedNamespaceV1) {
		return v1TextCandidate{}, false
	}
	rootLen := end
	if tagEnd, ok := v1TagSegmentEnd(s); ok {
		rootLen = tagEnd
	}
	return v1TextCandidate{
		alias:   reservedAlias{flavor: flavor, drive: drive},
		rootLen: rootLen,
		hasSep:  rootLen < len(s) && isSeparator(s[rootLen]),
	}, true
}

// v1TagSegmentEnd returns the offset just past the second segment of a
// legacy alias at the head of s (the tag segment, or the share segment for
// UNC flavors), where segments end at a separator, a safe right delimiter,
// or the end of text. The head is located with the V2 alias-head rules,
// which spell the same five volumes.
func v1TagSegmentEnd(s string) (int, bool) {
	_, _, segStart, ok := v2AliasHead(s)
	if !ok {
		return 0, false
	}
	end := segStart
	for end < len(s) && !isSeparator(s[end]) && !isV2RightDelimiter(s[end]) {
		end++
	}
	if end >= len(s) || isV2RightDelimiter(s[end]) {
		return end, true
	}
	for end < len(s) && isSeparator(s[end]) {
		end++
	}
	for end < len(s) && !isSeparator(s[end]) && !isV2RightDelimiter(s[end]) {
		end++
	}
	return end, true
}

// v2VolumeHeadEnd returns the offset of the first segment below a spelled
// volume head at the head of s (extended, mangled separator-plus-drive, or
// plain drive form), so a scanner that matched nothing at s can resume
// below the head instead of rescanning the colon as a text delimiter.
func v2VolumeHeadEnd(s string) (int, bool) {
	_, _, start, found := v2VolumeHead(s)
	return start, found
}
