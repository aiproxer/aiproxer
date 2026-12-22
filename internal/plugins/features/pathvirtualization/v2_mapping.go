package pathvirtualization

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
	"strconv"
)

// V2 is the additive lexical core that replaces the V1 per-mapping B-leg alias
// namespace with one deterministic, token-minimal alias segment shared by
// every flavor: `.aip` followed by exactly seven decimal digits. The tag is
// deployment-local accidental-collision protection only; it is not a secret
// and carries no cryptographic strength claim. Nothing in this file changes
// the frozen V1 derivation: V1 tags are still derived for read compatibility
// and for normalizing well-formed legacy occurrences to V2 outbound.

// V2SkipReason is a bounded, path-content-free explanation of why a root is
// not a usable active V2 root. It is deliberately a separate closed enum from
// SkipReason so V1 behavior and its tests are untouched.
type V2SkipReason string

const (
	// V2SkipReasonNone marks an accepted root.
	V2SkipReasonNone V2SkipReason = ""
	// V2SkipReasonEmptyRoot marks an empty path.
	V2SkipReasonEmptyRoot V2SkipReason = "empty_root"
	// V2SkipReasonRelativeRoot marks a path with no absolute anchor.
	V2SkipReasonRelativeRoot V2SkipReason = "relative_root"
	// V2SkipReasonMalformedVolumeRoot marks a volume prefix that cannot denote
	// an absolute root.
	V2SkipReasonMalformedVolumeRoot V2SkipReason = "malformed_volume_root"
	// V2SkipReasonDeviceNamespace marks a Windows device-namespace path.
	V2SkipReasonDeviceNamespace V2SkipReason = "device_namespace"
	// V2SkipReasonReservedNamespaceCollision marks a root spelled inside the
	// V1 or V2 reserved alias namespace at the alias-root position.
	V2SkipReasonReservedNamespaceCollision V2SkipReason = "reserved_namespace_collision"
	// V2SkipReasonRootShellUnsafe marks a root whose own bytes carry ASCII
	// whitespace or shell metacharacters, so it can never appear safely in
	// the shell-shaped text surfaces virtualization rewrites.
	V2SkipReasonRootShellUnsafe V2SkipReason = "root_shell_unsafe"
	// V2SkipReasonMarginTooSmall marks a supported root that is not at least
	// MinV2CharMargin characters longer than its V2 alias, so the alias
	// would not be strictly shorter on both real-root gates.
	V2SkipReasonMarginTooSmall V2SkipReason = "margin_too_small"
	// V2SkipReasonTagCollision marks an otherwise active root whose
	// (Flavor, V2Tag) key collides with a distinct root in the same set;
	// neither colliding root may be emitted or expanded.
	V2SkipReasonTagCollision V2SkipReason = "tag_collision"
)

// String returns the fixed label of a refusal code, or "unknown" for a value
// outside the closed vocabulary. It is total so a caller-constructed string
// value can never reach a log line or metric label verbatim.
func (r V2SkipReason) String() string {
	switch r {
	case V2SkipReasonNone:
		return ""
	case V2SkipReasonEmptyRoot:
		return "empty_root"
	case V2SkipReasonRelativeRoot:
		return "relative_root"
	case V2SkipReasonMalformedVolumeRoot:
		return "malformed_volume_root"
	case V2SkipReasonDeviceNamespace:
		return "device_namespace"
	case V2SkipReasonReservedNamespaceCollision:
		return "reserved_namespace_collision"
	case V2SkipReasonRootShellUnsafe:
		return "root_shell_unsafe"
	case V2SkipReasonMarginTooSmall:
		return "margin_too_small"
	case V2SkipReasonTagCollision:
		return "tag_collision"
	default:
		return "unknown"
	}
}

// MarshalText implements [encoding.TextMarshaler] through String, so an
// out-of-vocabulary value marshals as "unknown" rather than verbatim bytes.
func (r V2SkipReason) MarshalText() ([]byte, error) { return []byte(r.String()), nil }

const (
	// V2AliasSegmentPrefix opens the single V2 alias segment on every flavor.
	V2AliasSegmentPrefix = ".aip"
	// V2TagDigits is the exact number of ASCII decimal digits in a V2 tag.
	V2TagDigits = 7
	// MinV2CharMargin is the minimum number of characters by which a real
	// root (and its matchable prefix) must exceed its V2 virtual root for
	// the mapping to activate.
	MinV2CharMargin = 18
	// MaxMappingSetRoots bounds the number of distinct roots one MappingSet
	// may hold. The input count is checked before deduplication, so the
	// bound applies to the caller's slice exactly as passed.
	MaxMappingSetRoots = 8
	// MaxV2AliasRootLen is the length of the longest possible canonical V2
	// alias root, the extended-UNC form. A streaming consumer that only has
	// to recognize canonical V2 aliases split across chunks needs to hold
	// back at most this many bytes plus one terminator byte. That is not a
	// sufficient holdback for ExpandText recognition in general: it also
	// recognizes legacy V1 alias roots (up to 43 bytes, the extended-UNC
	// form) and non-canonical volume heads spelled with separator runs of
	// unbounded length, so a consumer that must recognize those has to hold
	// back until a separator, a safe right delimiter, or end of text
	// instead of a fixed byte count.
	MaxV2AliasRootLen = 20

	// v2TagDomainV2 version-separates the V2 derivation from V1.
	v2TagDomainV2 = "aip:path-virtualization:v2"
	// v2TagModulus is the exclusive upper bound of the seven-digit tag space.
	v2TagModulus = 10_000_000
)

// ErrTooManyMappingSetRoots reports a NewMappingSet call whose input count
// exceeds MaxMappingSetRoots. The error is a fixed sentinel: it never embeds
// a root or any other caller byte.
var ErrTooManyMappingSetRoots = errors.New("pathvirtualization: mapping set exceeds maximum roots")

// V2Mapping is the deterministic translation between one authoritative
// workspace root and its fixed V2 alias. RealRoot is the root exactly as
// spelled; VirtualRoot is empty unless Active is true.
type V2Mapping struct {
	// Flavor is the absolute-path form shared by both roots.
	Flavor PathFlavor
	// RealRoot is the project root exactly as spelled.
	RealRoot string
	// VirtualRoot is the fixed V2 alias, ending with the flavor separator.
	VirtualRoot string
	// V2Tag is the seven-digit V2 workspace tag inside VirtualRoot.
	V2Tag string
	// V1Tag is the legacy V1 workspace tag for the same root, derived by the
	// frozen V1 algorithm so legacy aliases can be recognized read-only.
	V1Tag string
	// Active reports whether VirtualRoot may be emitted and expanded.
	Active bool
	// Reason is the derivation outcome: V2SkipReasonNone when Active,
	// V2SkipReasonMarginTooSmall for a too-short supported root, and
	// V2SkipReasonTagCollision for a set-collided root. Unusable roots are
	// reported through DeriveV2Mapping's reason and carry the zero mapping.
	Reason V2SkipReason
}

// V2RootStatus is the per-input outcome of NewMappingSet, in input order.
// Root echoes the input exactly as passed so callers can correlate the
// bounded Reason without re-deriving it; Reason and Active are the final
// set-level outcome for that input, after deduplication and collision
// resolution, so duplicate inputs mirror the entry they deduplicated to.
type V2RootStatus struct {
	// Root is the input string exactly as passed.
	Root string
	// Reason is the bounded derivation or collision outcome.
	Reason V2SkipReason
	// Active reports whether this input's root may be emitted and expanded.
	Active bool
}

// MappingSet is a bounded set of distinct V2 mappings sharing one namespace.
// The zero value is valid and inert: outbound text changes nothing, and
// inbound alias recognition still fails closed under EmbeddedAliasReject.
type MappingSet struct {
	entries []v2Entry
}

// v2Entry is one stored mapping with its precomputed matchable real-root
// prefix. Computing matchable once in NewMappingSet keeps a text scan from
// re-deriving the invariant prefix at every candidate position.
type v2Entry struct {
	mapping   V2Mapping
	matchable string
}

// Mappings returns a copy of the stored distinct mappings, longest matchable
// real root first (deterministic tie-breaks), including inactive margin and
// collided entries whose tags still fail closed on expansion.
func (s MappingSet) Mappings() []V2Mapping {
	out := make([]V2Mapping, len(s.entries))
	for i, e := range s.entries {
		out[i] = e.mapping
	}
	return out
}

// Len returns the number of distinct stored mappings.
func (s MappingSet) Len() int { return len(s.entries) }

// DeriveV2Mapping derives the single-root V2 mapping without filesystem I/O.
// Classifier failures, reserved-namespace roots, and shell-unsafe roots
// return the zero mapping with their bounded reason. A supported root always
// returns its RealRoot and both tags; VirtualRoot is set only when both
// length gates pass by at least MinV2CharMargin.
func DeriveV2Mapping(projectRoot string) (V2Mapping, V2SkipReason) {
	mapping, _, reason, _ := deriveV2Mapping(projectRoot)
	return mapping, reason
}

// NewMappingSet derives a bounded MappingSet from roots.
//
// More than MaxMappingSetRoots inputs is an error before any deduplication.
// Inputs are deduplicated by (flavor, canonical identity), so the same root
// spelled twice, with a trailing separator, or in another Windows case or
// separator spelling is one entry, never a false tag collision. Distinct
// stored roots that collide on (Flavor, V2Tag) disable every active side:
// no virtual root is emitted for a collided active root and inbound
// references to the shared tag mismatch, because the tag alone cannot say
// which stored root it names. Stored entries are ordered longest matchable
// root first.
func NewMappingSet(roots ...string) (MappingSet, []V2RootStatus, error) {
	if len(roots) > MaxMappingSetRoots {
		return MappingSet{}, nil, ErrTooManyMappingSetRoots
	}

	entries := make([]v2Entry, 0, len(roots))
	indexByKey := make(map[string]int, len(roots))
	inputEntry := make([]int, len(roots))
	for i := range inputEntry {
		inputEntry[i] = -1
	}
	inputReason := make([]V2SkipReason, len(roots))
	for i, root := range roots {
		mapping, stored, reason, key := deriveV2Mapping(root)
		inputReason[i] = reason
		if !stored {
			continue
		}
		if idx, dup := indexByKey[key]; dup {
			inputEntry[i] = idx
			continue
		}
		idx := len(entries)
		indexByKey[key] = idx
		inputEntry[i] = idx
		entries = append(entries, v2Entry{mapping: mapping, matchable: matchableRoot(mapping.RealRoot)})
	}

	// (Flavor, V2Tag) collisions among distinct stored roots disable every
	// active side, mirroring the legacy (Flavor, V1Tag) rule. Margin-
	// inactive roots keep their margin reason and emit nothing already, but
	// they still count: their shared tag may not resolve to an active twin.
	type tagKey struct {
		flavor PathFlavor
		tag    string
	}
	counts := make(map[tagKey]int, len(entries))
	for _, e := range entries {
		counts[tagKey{e.mapping.Flavor, e.mapping.V2Tag}]++
	}
	for i := range entries {
		m := &entries[i].mapping
		if m.Active && counts[tagKey{m.Flavor, m.V2Tag}] > 1 {
			m.Active = false
			m.VirtualRoot = ""
			m.Reason = V2SkipReasonTagCollision
		}
	}

	statuses := make([]V2RootStatus, len(roots))
	for i, root := range roots {
		if inputEntry[i] >= 0 {
			e := entries[inputEntry[i]].mapping
			statuses[i] = V2RootStatus{Root: root, Reason: e.Reason, Active: e.Active}
			continue
		}
		statuses[i] = V2RootStatus{Root: root, Reason: inputReason[i]}
	}

	sort.SliceStable(entries, func(a, b int) bool {
		ea, eb := entries[a].mapping, entries[b].mapping
		la, lb := len(entries[a].matchable), len(entries[b].matchable)
		if la != lb {
			return la > lb
		}
		if ea.RealRoot != eb.RealRoot {
			return ea.RealRoot < eb.RealRoot
		}
		return ea.Flavor < eb.Flavor
	})

	return MappingSet{entries: entries}, statuses, nil
}

// deriveV2Mapping is the shared derivation. stored reports whether the root
// is a supported, usable-form root that belongs in a set even when inactive
// (margin or later collision); key is its dedup identity when stored.
func deriveV2Mapping(projectRoot string) (mapping V2Mapping, stored bool, reason V2SkipReason, key string) {
	parsed, skip := ClassifyPath(projectRoot)
	if skip != SkipReasonNone {
		return V2Mapping{}, false, v2SkipReasonFrom(skip), ""
	}
	if _, reserved := parseReservedAlias(projectRoot); reserved {
		return V2Mapping{}, false, V2SkipReasonReservedNamespaceCollision, ""
	}
	// A truncated V1 marker terminated by a text delimiter is invisible to
	// the whole-path recognizer above but reserved for inbound text
	// recognition, which refuses it as malformed; admission must claim the
	// same namespace at the root position or a set could hold a real root
	// its own expansion refuses to pass.
	if _, reserved := v1BareMarkerCandidate(projectRoot); reserved {
		return V2Mapping{}, false, V2SkipReasonReservedNamespaceCollision, ""
	}
	if v2ReservedAtRootPosition(parsed) {
		return V2Mapping{}, false, V2SkipReasonReservedNamespaceCollision, ""
	}
	if _, reserved := parseV2AliasCandidate(projectRoot); reserved {
		return V2Mapping{}, false, V2SkipReasonReservedNamespaceCollision, ""
	}
	if v2RootShellUnsafe(parsed) {
		return V2Mapping{}, false, V2SkipReasonRootShellUnsafe, ""
	}

	identity := canonicalRootIdentity(parsed)
	mapping = V2Mapping{
		Flavor:   parsed.Flavor,
		RealRoot: parsed.Root + parsed.Rest,
		V2Tag:    v2WorkspaceTag(parsed.Flavor, identity),
		V1Tag:    workspaceTag(parsed.Flavor, identity),
	}
	virtual := v2VirtualRoot(parsed, mapping.V2Tag)
	if len(mapping.RealRoot) >= len(virtual)+MinV2CharMargin &&
		len(matchableRoot(mapping.RealRoot)) >= len(virtual)+MinV2CharMargin {
		mapping.VirtualRoot = virtual
		mapping.Active = true
		mapping.Reason = V2SkipReasonNone
		return mapping, true, V2SkipReasonNone, v2EntryKey(parsed.Flavor, identity)
	}
	mapping.Reason = V2SkipReasonMarginTooSmall
	return mapping, true, V2SkipReasonMarginTooSmall, v2EntryKey(parsed.Flavor, identity)
}

func v2EntryKey(flavor PathFlavor, canonicalIdentity string) string {
	return strconv.FormatUint(uint64(flavor), 10) + "\x00" + canonicalIdentity
}

func v2SkipReasonFrom(skip SkipReason) V2SkipReason {
	switch skip {
	case SkipReasonEmptyRoot:
		return V2SkipReasonEmptyRoot
	case SkipReasonRelativeRoot:
		return V2SkipReasonRelativeRoot
	case SkipReasonMalformedVolumeRoot:
		return V2SkipReasonMalformedVolumeRoot
	case SkipReasonDeviceNamespace:
		return V2SkipReasonDeviceNamespace
	case SkipReasonReservedNamespaceCollision:
		return V2SkipReasonReservedNamespaceCollision
	default:
		return V2SkipReasonRelativeRoot
	}
}

// v2WorkspaceTag derives the seven-digit tag:
//
//	digest = SHA-256("aip:path-virtualization:v2\x00" + flavorID + "\x00" + canonicalIdentity)
//	tag    = decimal(digest[0:8] as big-endian uint64 mod 10^7), zero-padded to 7
func v2WorkspaceTag(flavor PathFlavor, canonicalIdentity string) string {
	digest := sha256.Sum256([]byte(v2TagDomainV2 + tagFieldSeparator +
		strconv.FormatUint(uint64(flavor), 10) + tagFieldSeparator +
		canonicalIdentity))
	return fmt.Sprintf("%07d", binary.BigEndian.Uint64(digest[:8])%v2TagModulus)
}

// v2VirtualRoot builds the V2 alias for a parsed root, mirroring virtualRoot's
// five spellings with the `.aip<tag>` segment in the marker position.
func v2VirtualRoot(parsed ParsedPath, tag string) string {
	segment := V2AliasSegmentPrefix + tag
	switch parsed.Flavor {
	case FlavorPOSIX:
		return string(slashSeparator) + segment + string(slashSeparator)
	case FlavorWindowsDrive:
		return string(toUpperASCII(parsed.Root[0])) + string(driveColon) + string(backslashSeparator) +
			segment + string(backslashSeparator)
	case FlavorWindowsUNC:
		return uncPrefix + segment + string(backslashSeparator)
	case FlavorWindowsExtendedDrive:
		drive := toUpperASCII(parsed.Root[len(uncPrefix)+len(extendedPrefix)])
		return uncPrefix + extendedPrefix + string(drive) + string(driveColon) + string(backslashSeparator) +
			segment + string(backslashSeparator)
	case FlavorWindowsExtendedUNC:
		return uncPrefix + extendedPrefix + uncMarker + string(backslashSeparator) +
			segment + string(backslashSeparator)
	default:
		return ""
	}
}

// isV2ReservedSegment reports whether a path segment is in the V2 reserved
// namespace: it starts with `.aip` under ASCII case folding and the next byte
// is an ASCII digit. `.aiproxer`, `.aip`, and `.aip_config` are ordinary
// names because the byte after the prefix is not a digit.
func isV2ReservedSegment(segment string) bool {
	if len(segment) < len(V2AliasSegmentPrefix)+1 {
		return false
	}
	if !hasPrefixFoldASCII(segment, V2AliasSegmentPrefix) {
		return false
	}
	return isASCIIDigit(segment[len(V2AliasSegmentPrefix)])
}

func isASCIIDigit(b byte) bool { return b >= '0' && b <= '9' }

// v2ReservedAtRootPosition reports whether the root's own alias-root segment
// is in the V2 reserved namespace: the first segment below the volume, or
// the server name for UNC flavors. Deeper `.aip<digit>` segments are
// ordinary client directories, exactly as a deeper V1 marker is.
func v2ReservedAtRootPosition(parsed ParsedPath) bool {
	switch parsed.Flavor {
	case FlavorWindowsUNC, FlavorWindowsExtendedUNC:
		server, _ := takeSegment(validatedUNCBody(parsed.Flavor, parsed.Root))
		return isV2ReservedSegment(server)
	default:
		segment, _ := takeSegment(trimLeadingSeparators(parsed.Rest))
		return isV2ReservedSegment(segment)
	}
}

// v2RootShellUnsafe reports whether the root's own bytes carry ASCII
// whitespace or a shell metacharacter. For UNC flavors the server and share
// inside the volume are checked; the fixed `\\?\` extended prefix is never
// checked, so its `?` cannot reject an extended root. Drive and POSIX
// checks read Rest only. On POSIX a backslash in Rest is unsafe as well:
// it is the shell escape character, so an unquoted expansion would change
// the path a command runs against. On Windows flavors a backslash is the
// separator, never an escape.
func v2RootShellUnsafe(parsed ParsedPath) bool {
	if v2ContainsShellUnsafe(parsed.Rest, parsed.Flavor == FlavorPOSIX) {
		return true
	}
	switch parsed.Flavor {
	case FlavorWindowsUNC, FlavorWindowsExtendedUNC:
		return v2ContainsShellUnsafe(validatedUNCBody(parsed.Flavor, parsed.Root), false)
	default:
		return false
	}
}

func v2ContainsShellUnsafe(s string, backslashUnsafe bool) bool {
	for i := 0; i < len(s); i++ {
		if isV2ShellUnsafeByte(s[i]) || (backslashUnsafe && s[i] == backslashSeparator) {
			return true
		}
	}
	return false
}

func isV2ShellUnsafeByte(b byte) bool {
	switch b {
	case ' ', '\t', '\r', '\n', '\v', '\f',
		'\'', '"', '`', '$', ';', '&', '|', '(', ')', '<', '>', '*', '?', '[', ']', '!', '#', '{', '}', '~', '^':
		return true
	default:
		return false
	}
}

// v1Collided reports whether two distinct stored entries share this
// (Flavor, V1Tag) key, which disables legacy V1 lookup for the key. Tags
// compare under the alias flavor's own rules, as in segmentEqual.
func (s MappingSet) v1Collided(flavor PathFlavor, tag string) bool {
	count := 0
	for _, e := range s.entries {
		if e.mapping.Flavor == flavor && segmentEqual(flavor, e.mapping.V1Tag, tag) {
			count++
			if count > 1 {
				return true
			}
		}
	}
	return false
}
