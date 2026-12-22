package pathvirtualization_test

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/features/pathvirtualization"
)

const (
	v2POSIXRoot         = "/home/dev/projects/aiproxer-example-project"
	v2DriveRoot         = `C:\Users\dev\code\repos\aiproxer-example-project`
	v2UNCRoot           = `\\build01\team\code\repos\aiproxer-example-project`
	v2ExtendedDriveRoot = `\\?\C:\Users\dev\code\repos\aiproxer-example-project`
	v2ExtendedUNCRoot   = `\\?\UNC\build01\team\code\repos\aiproxer-example-project`
)

func v2MustMapping(t *testing.T, root string) pathvirtualization.V2Mapping {
	t.Helper()
	mapping, reason := pathvirtualization.DeriveV2Mapping(root)
	if reason != pathvirtualization.V2SkipReasonNone {
		t.Fatalf("DeriveV2Mapping(%q): reason %q", root, reason)
	}
	if !mapping.Active || mapping.VirtualRoot == "" {
		t.Fatalf("DeriveV2Mapping(%q): fixture root must be active, got %+v", root, mapping)
	}
	return mapping
}

func v2MustSet(t *testing.T, roots ...string) (pathvirtualization.MappingSet, []pathvirtualization.V2RootStatus) {
	t.Helper()
	set, statuses, err := pathvirtualization.NewMappingSet(roots...)
	if err != nil {
		t.Fatalf("NewMappingSet(%v): %v", roots, err)
	}
	return set, statuses
}

func v2WrongTag(tag string) string {
	if tag[0] == '0' {
		return "1" + tag[1:]
	}
	return "0" + tag[1:]
}

// v2SpecTag recomputes the V2 tag from the brief's formula alone, so the test
// pins the wire derivation rather than mirroring implementation helpers.
func v2SpecTag(flavor pathvirtualization.PathFlavor, canonicalIdentity string) string {
	digest := sha256.Sum256([]byte("aip:path-virtualization:v2\x00" +
		strconv.FormatUint(uint64(flavor), 10) + "\x00" + canonicalIdentity))
	return fmt.Sprintf("%07d", binary.BigEndian.Uint64(digest[:8])%10_000_000)
}

func TestV2TagDerivationMatchesSpec(t *testing.T) {
	t.Parallel()

	cases := []struct {
		root      string
		flavor    pathvirtualization.PathFlavor
		canonical string
	}{
		{v2POSIXRoot, pathvirtualization.FlavorPOSIX, v2POSIXRoot},
		{v2DriveRoot, pathvirtualization.FlavorWindowsDrive, `c:\users\dev\code\repos\aiproxer-example-project`},
		{v2ExtendedUNCRoot, pathvirtualization.FlavorWindowsExtendedUNC, `\\?\unc\build01\team\code\repos\aiproxer-example-project`},
	}
	for _, tc := range cases {
		mapping := v2MustMapping(t, tc.root)
		if mapping.Flavor != tc.flavor {
			t.Fatalf("%q flavor = %v, want %v", tc.root, mapping.Flavor, tc.flavor)
		}
		if want := v2SpecTag(tc.flavor, tc.canonical); mapping.V2Tag != want {
			t.Fatalf("%q V2Tag = %q, want spec-derived %q", tc.root, mapping.V2Tag, want)
		}
		if len(mapping.V2Tag) != 7 {
			t.Fatalf("%q V2Tag length = %d, want 7", tc.root, len(mapping.V2Tag))
		}
		if len(mapping.V1Tag) != 20 {
			t.Fatalf("%q V1Tag length = %d, want 20", tc.root, len(mapping.V1Tag))
		}
		// The legacy tag must agree with the V1 derivation so V1 normalization
		// can recognize aliases minted before V2.
		v1, reason := pathvirtualization.DeriveMapping(tc.root)
		if reason != pathvirtualization.SkipReasonNone {
			t.Fatalf("DeriveMapping(%q): %v", tc.root, reason)
		}
		if mapping.V1Tag != v1.WorkspaceTag {
			t.Fatalf("%q V1Tag = %q, want DeriveMapping tag %q", tc.root, mapping.V1Tag, v1.WorkspaceTag)
		}
	}

	// Trailing separators do not change identity.
	withSlash := v2MustMapping(t, v2POSIXRoot+"/")
	if withSlash.V2Tag != v2SpecTag(pathvirtualization.FlavorPOSIX, v2POSIXRoot) {
		t.Fatalf("trailing-slash root tag = %q, want %q", withSlash.V2Tag, v2SpecTag(pathvirtualization.FlavorPOSIX, v2POSIXRoot))
	}
}

func TestV2VirtualRootFormsAllFlavors(t *testing.T) {
	t.Parallel()

	cases := []struct {
		root string
		want string // %s is the tag
	}{
		{v2POSIXRoot, "/.aip%s/"},
		{v2DriveRoot, `C:\.aip%s\`},
		{v2UNCRoot, `\\.aip%s\`},
		{v2ExtendedDriveRoot, `\\?\C:\.aip%s\`},
		{v2ExtendedUNCRoot, `\\?\UNC\.aip%s\`},
	}
	for _, tc := range cases {
		mapping := v2MustMapping(t, tc.root)
		want := fmt.Sprintf(tc.want, mapping.V2Tag)
		if mapping.VirtualRoot != want {
			t.Fatalf("%q VirtualRoot = %q, want %q", tc.root, mapping.VirtualRoot, want)
		}
		if mapping.RealRoot != tc.root {
			t.Fatalf("%q RealRoot = %q", tc.root, mapping.RealRoot)
		}
	}
}

func TestDeriveV2MappingMarginGate(t *testing.T) {
	t.Parallel()

	// POSIX virtual root is 13 bytes; margin 18 makes 31 the activation floor.
	exact := "/" + strings.Repeat("a", 30)
	if got := v2MustMapping(t, exact); got.VirtualRoot != "/.aip"+got.V2Tag+"/" {
		t.Fatalf("exact-margin root must activate, got %+v", got)
	}

	short := "/" + strings.Repeat("a", 29)
	mapping, reason := pathvirtualization.DeriveV2Mapping(short)
	if reason != pathvirtualization.V2SkipReasonMarginTooSmall {
		t.Fatalf("short root reason = %q, want margin_too_small", reason)
	}
	if mapping.Active || mapping.VirtualRoot != "" || mapping.RealRoot != short {
		t.Fatalf("short root mapping = %+v, want inactive with RealRoot kept", mapping)
	}

	// Both gates bind: a trailing separator inflates RealRoot but not the
	// matchable prefix, so this root passes one gate and fails the other.
	trailing := "/" + strings.Repeat("a", 29) + "/"
	if len(trailing) != 31 {
		t.Fatalf("fixture len = %d, want 31", len(trailing))
	}
	mapping, reason = pathvirtualization.DeriveV2Mapping(trailing)
	if reason != pathvirtualization.V2SkipReasonMarginTooSmall || mapping.Active {
		t.Fatalf("trailing-separator root = %+v reason %q, want inactive margin_too_small", mapping, reason)
	}

	for _, root := range []string{`/`, `C:\`, `C:\x`, `/a/b`} {
		mapping, reason = pathvirtualization.DeriveV2Mapping(root)
		if reason != pathvirtualization.V2SkipReasonMarginTooSmall || mapping.Active {
			t.Fatalf("%q = %+v reason %q, want inactive margin_too_small", root, mapping, reason)
		}
	}
}

func TestDeriveV2MappingShellUnsafe(t *testing.T) {
	t.Parallel()

	unsafeSuffixes := []string{" with space", "\twith-tab", ";semi", "$dollar", "'quote", "\"dquote", "`tick", "*star", "?q", "[br", "~tilde", "^caret", "&amp", "|pipe", "(paren", "<lt", "#hash", "{brace", "!bang"}
	for _, suffix := range unsafeSuffixes {
		root := "/home/dev/projects/aiproxer-example-project" + suffix
		mapping, reason := pathvirtualization.DeriveV2Mapping(root)
		if reason != pathvirtualization.V2SkipReasonRootShellUnsafe {
			t.Fatalf("root %q reason = %q, want root_shell_unsafe", root, reason)
		}
		if mapping.RealRoot != "" || mapping.Active {
			t.Fatalf("root %q mapping = %+v, want zero/inactive", root, mapping)
		}
	}

	// UNC server/share bytes are checked too: '?' is unsafe there even though
	// the fixed extended prefix also contains '?'.
	uncServer := `\\build?01\team\code\repos\aiproxer-example-project`
	if _, reason := pathvirtualization.DeriveV2Mapping(uncServer); reason != pathvirtualization.V2SkipReasonRootShellUnsafe {
		t.Fatalf("UNC server root reason = %q, want root_shell_unsafe", reason)
	}
	uncShare := `\\build01\te am\code\repos\aiproxer-example-project`
	if _, reason := pathvirtualization.DeriveV2Mapping(uncShare); reason != pathvirtualization.V2SkipReasonRootShellUnsafe {
		t.Fatalf("UNC share root reason = %q, want root_shell_unsafe", reason)
	}

	// The fixed `\\?\` prefix must not trip the check on Rest.
	v2MustMapping(t, v2ExtendedDriveRoot)
	v2MustMapping(t, v2ExtendedUNCRoot)

	// A POSIX backslash is an ordinary name byte for matching, but it is
	// the shell escape character: expanded unquoted into shell text (the
	// alias hides it from the model) it would change the path the command
	// runs against (`alpha\beta` would execute as `alphabeta`), so such a
	// root is shell-unsafe on POSIX.
	backslashRoot := `/home/dev/projects/aiproxer-example-alpha\beta`
	bMapping, bReason := pathvirtualization.DeriveV2Mapping(backslashRoot)
	if bReason != pathvirtualization.V2SkipReasonRootShellUnsafe || bMapping.RealRoot != "" || bMapping.Active {
		t.Fatalf("posix backslash root = %+v reason %q, want zero/root_shell_unsafe", bMapping, bReason)
	}
	// On Windows flavors a backslash is the separator, not an escape, so
	// drive roots spelled with backslashes stay active.
	v2MustMapping(t, v2DriveRoot)
}

func TestDeriveV2MappingReservedCollisions(t *testing.T) {
	t.Parallel()

	reserved := []string{
		"/.aip1234567/home/dev/projects/aiproxer-example-project",
		"/.aip1234/home/dev/projects/aiproxer-example-project",
		"/.AIP1234567/home/dev/projects/aiproxer-example-project",
		`C:\.aip1234567\Users\dev\code\repos\aiproxer-example-project`,
		`\\.aip1234567\team\code\repos\aiproxer-example-project`,
		"/C:/.aip1234567/home/dev/projects/aiproxer-example-project",
		"//?/C:/.aip1234567/home/dev/projects/aiproxer-example-project",
		"/.__aip_v1__/w_abcdefghijklmnopqrst/home/dev/projects/aiproxer-example",
		// A truncated V1 marker segment terminated by a text delimiter is
		// reserved for inbound recognition (ExpandText refuses it as
		// malformed under EmbeddedAliasReject), so a root spelling it at the
		// alias-root position is not an admissible real root either.
		"/.__aip_v1__,archive/long-workspace-directory",
		"/.__aip_v1__:archive/long-workspace-directory",
		"/C:/.__aip_v1__,archive/long-workspace-directory",
		`C:\.__aip_v1__,archive\long-workspace-directory`,
		`\\.__aip_v1__,archive\share\long-workspace-directory`,
	}
	for _, root := range reserved {
		mapping, reason := pathvirtualization.DeriveV2Mapping(root)
		if reason != pathvirtualization.V2SkipReasonReservedNamespaceCollision {
			t.Fatalf("%q reason = %q, want reserved_namespace_collision", root, reason)
		}
		if mapping.RealRoot != "" {
			t.Fatalf("%q mapping = %+v, want zero", root, mapping)
		}
	}

	ordinary := []string{
		"/.aiproxer/home/dev/projects/aiproxer-example-project",
		"/.aip_config/home/dev/projects/aiproxer-example-project",
		"/home/u/.aip1234567/projects/aiproxer-example-project",
		// The same delimiter-terminated marker deeper than the root position
		// is an ordinary client directory: inbound recognition only claims
		// the alias-root position, so admission must not either.
		"/home/dev/.__aip_v1__,archive/long-workspace-directory",
	}
	for _, root := range ordinary {
		v2MustMapping(t, root)
	}
}

func TestDeriveV2MappingClassifyFailures(t *testing.T) {
	t.Parallel()

	cases := []struct {
		root string
		want pathvirtualization.V2SkipReason
	}{
		{"", pathvirtualization.V2SkipReasonEmptyRoot},
		{"relative/path", pathvirtualization.V2SkipReasonRelativeRoot},
		{`C:relative`, pathvirtualization.V2SkipReasonRelativeRoot},
		{`C:`, pathvirtualization.V2SkipReasonMalformedVolumeRoot},
		{`\\?\C:`, pathvirtualization.V2SkipReasonMalformedVolumeRoot},
		{`\\.\PIPE\some-pipe-name-here`, pathvirtualization.V2SkipReasonDeviceNamespace},
	}
	for _, tc := range cases {
		mapping, reason := pathvirtualization.DeriveV2Mapping(tc.root)
		if reason != tc.want {
			t.Fatalf("%q reason = %q, want %q", tc.root, reason, tc.want)
		}
		if mapping != (pathvirtualization.V2Mapping{}) {
			t.Fatalf("%q mapping = %+v, want zero", tc.root, mapping)
		}
	}
}

func TestV2SkipReasonStringIsTotalAndContentFree(t *testing.T) {
	t.Parallel()

	cases := []struct {
		reason pathvirtualization.V2SkipReason
		want   string
	}{
		{pathvirtualization.V2SkipReasonNone, ""},
		{pathvirtualization.V2SkipReasonEmptyRoot, "empty_root"},
		{pathvirtualization.V2SkipReasonRelativeRoot, "relative_root"},
		{pathvirtualization.V2SkipReasonMalformedVolumeRoot, "malformed_volume_root"},
		{pathvirtualization.V2SkipReasonDeviceNamespace, "device_namespace"},
		{pathvirtualization.V2SkipReasonReservedNamespaceCollision, "reserved_namespace_collision"},
		{pathvirtualization.V2SkipReasonRootShellUnsafe, "root_shell_unsafe"},
		{pathvirtualization.V2SkipReasonMarginTooSmall, "margin_too_small"},
		{pathvirtualization.V2SkipReasonTagCollision, "tag_collision"},
		{pathvirtualization.V2SkipReason("a-real-root-value"), "unknown"},
	}
	for _, tc := range cases {
		if got := tc.reason.String(); got != tc.want {
			t.Fatalf("%q String() = %q, want %q", string(tc.reason), got, tc.want)
		}
		text, err := tc.reason.MarshalText()
		if err != nil || string(text) != tc.want {
			t.Fatalf("%q MarshalText() = %q, %v, want %q", string(tc.reason), text, err, tc.want)
		}
	}
}

func TestNewMappingSetBoundsAndDedup(t *testing.T) {
	t.Parallel()

	if pathvirtualization.MaxMappingSetRoots != 8 {
		t.Fatalf("MaxMappingSetRoots = %d, want 8", pathvirtualization.MaxMappingSetRoots)
	}
	if pathvirtualization.MinV2CharMargin != 18 {
		t.Fatalf("MinV2CharMargin = %d, want 18", pathvirtualization.MinV2CharMargin)
	}
	if pathvirtualization.V2TagDigits != 7 || pathvirtualization.V2AliasSegmentPrefix != ".aip" {
		t.Fatalf("V2 constants = %d/%q, want 7/\".aip\"", pathvirtualization.V2TagDigits, pathvirtualization.V2AliasSegmentPrefix)
	}

	nine := make([]string, 9)
	for i := range nine {
		nine[i] = v2POSIXRoot
	}
	set, _, err := pathvirtualization.NewMappingSet(nine...)
	if !errors.Is(err, pathvirtualization.ErrTooManyMappingSetRoots) {
		t.Fatalf("9 roots err = %v, want ErrTooManyMappingSetRoots", err)
	}
	if len(set.Mappings()) != 0 {
		t.Fatalf("oversized set mappings = %d, want 0", len(set.Mappings()))
	}

	set, statuses := v2MustSet(t, v2POSIXRoot, v2POSIXRoot, v2POSIXRoot+"/")
	if len(set.Mappings()) != 1 {
		t.Fatalf("deduped mappings = %d, want 1", len(set.Mappings()))
	}
	if len(statuses) != 3 {
		t.Fatalf("statuses = %d, want one per input (3)", len(statuses))
	}
	for _, status := range statuses {
		if status.Reason != pathvirtualization.V2SkipReasonNone || !status.Active {
			t.Fatalf("duplicate status = %+v, want active/none (no false tag_collision)", status)
		}
	}

	winSet, _ := v2MustSet(t, `C:\Users\dev\code\repos\aiproxer-example-project`, `c:/users/DEV/code/repos/aiproxer-example-project/`)
	if len(winSet.Mappings()) != 1 {
		t.Fatalf("windows deduped mappings = %d, want 1", len(winSet.Mappings()))
	}
}

func TestNewMappingSetStatusesInInputOrder(t *testing.T) {
	t.Parallel()

	set, statuses := v2MustSet(t,
		v2POSIXRoot,
		"relative/path",
		"/a/b",
		"/home/dev/projects/aiproxer-example-project with space",
	)
	want := []pathvirtualization.V2SkipReason{
		pathvirtualization.V2SkipReasonNone,
		pathvirtualization.V2SkipReasonRelativeRoot,
		pathvirtualization.V2SkipReasonMarginTooSmall,
		pathvirtualization.V2SkipReasonRootShellUnsafe,
	}
	if len(statuses) != len(want) {
		t.Fatalf("statuses = %d, want %d", len(statuses), len(want))
	}
	for i, w := range want {
		if statuses[i].Reason != w {
			t.Fatalf("status[%d] reason = %q, want %q", i, statuses[i].Reason, w)
		}
	}
	if !statuses[0].Active || statuses[1].Active || statuses[2].Active || statuses[3].Active {
		t.Fatalf("active flags = %+v, want only first active", statuses)
	}
	// Margin-inactive roots are stored (their tags still fail closed on
	// expansion); classify/shell failures are not.
	if len(set.Mappings()) != 2 {
		t.Fatalf("stored mappings = %d, want 2", len(set.Mappings()))
	}
}

func v2FindTagCollision(t *testing.T) (rootA, rootB, tag string) {
	t.Helper()
	seen := map[string]string{}
	for i := 0; i < 300_000; i++ {
		root := fmt.Sprintf("/home/dev/projects/collision-probe-%06d", i)
		mapping, reason := pathvirtualization.DeriveV2Mapping(root)
		if reason != pathvirtualization.V2SkipReasonNone || !mapping.Active {
			t.Fatalf("probe root %q not active: %+v %q", root, mapping, reason)
		}
		if prev, ok := seen[mapping.V2Tag]; ok && prev != root {
			return prev, root, mapping.V2Tag
		}
		seen[mapping.V2Tag] = root
	}
	t.Fatal("no V2 tag collision found within probe bound")
	return "", "", ""
}

func TestNewMappingSetTagCollisionDisablesBoth(t *testing.T) {
	t.Parallel()

	rootA, rootB, tag := v2FindTagCollision(t)
	set, statuses := v2MustSet(t, rootA, rootB)
	for i, status := range statuses {
		if status.Reason != pathvirtualization.V2SkipReasonTagCollision || status.Active {
			t.Fatalf("status[%d] = %+v, want inactive tag_collision", i, status)
		}
	}
	mappings := set.Mappings()
	if len(mappings) != 2 {
		t.Fatalf("mappings = %d, want 2 stored (both collided)", len(mappings))
	}
	for _, m := range mappings {
		if m.V2Tag != tag || m.Active || m.VirtualRoot != "" {
			t.Fatalf("collided mapping = %+v, want tag %q inactive with no virtual root", m, tag)
		}
	}

	// Neither colliding root virtualizes outbound.
	text := "open " + rootA + "/file.go and " + rootB + "/file.go"
	got, stats := pathvirtualization.VirtualizeText(text, set)
	if got != text || stats.Rewritten != 0 {
		t.Fatalf("VirtualizeText(collided) = %q stats %+v, want unchanged", got, stats)
	}

	// The ambiguous alias fails closed inbound and is left alone in prose.
	alias := "/.aip" + tag + "/file.go"
	got, outcome := pathvirtualization.ExpandText(alias, set, pathvirtualization.EmbeddedAliasReject)
	if !outcome.Refused || got != "" || outcome.Result != pathvirtualization.ExpandResultWorkspaceMismatch {
		t.Fatalf("ExpandText reject collided = %q %+v, want refusal mismatch", got, outcome)
	}
	got, outcome = pathvirtualization.ExpandText(alias, set, pathvirtualization.EmbeddedAliasPassThrough)
	if got != alias || outcome.Mismatched != 1 || outcome.Refused {
		t.Fatalf("ExpandText pass-through collided = %q %+v, want untouched mismatch", got, outcome)
	}
}

// TestNewMappingSetInactiveCollisionDisablesActiveTwin pins the documented
// tag-collision contract over stored roots: a (Flavor, V2Tag) key shared by
// distinct stored roots may be emitted or expanded by neither, even when one
// side is margin-inactive. The pair below is a fixed derivation collision
// (tags are a pure function of flavor and canonical identity): the short
// root is margin-inactive, the long root would otherwise be active.
func TestNewMappingSetInactiveCollisionDisablesActiveTwin(t *testing.T) {
	t.Parallel()

	inactiveRoot := "/saaaaaaaaaaaaaaaaaaaa/139445"
	activeRoot := "/home/dev/projects/collision-probe-longname-10"

	inactive, inactiveReason := pathvirtualization.DeriveV2Mapping(inactiveRoot)
	if inactiveReason != pathvirtualization.V2SkipReasonMarginTooSmall || inactive.Active {
		t.Fatalf("inactive fixture = %+v reason %q, want margin-inactive", inactive, inactiveReason)
	}
	active, activeReason := pathvirtualization.DeriveV2Mapping(activeRoot)
	if activeReason != pathvirtualization.V2SkipReasonNone || !active.Active {
		t.Fatalf("active fixture = %+v reason %q, want active", active, activeReason)
	}
	if inactive.V2Tag != active.V2Tag {
		t.Fatalf("fixture tags differ: inactive %q active %q, want a shared tag", inactive.V2Tag, active.V2Tag)
	}

	set, statuses := v2MustSet(t, inactiveRoot, activeRoot)
	if statuses[0].Reason != pathvirtualization.V2SkipReasonMarginTooSmall || statuses[0].Active {
		t.Fatalf("inactive status = %+v, want margin_too_small inactive", statuses[0])
	}
	if statuses[1].Reason != pathvirtualization.V2SkipReasonTagCollision || statuses[1].Active {
		t.Fatalf("active-twin status = %+v, want tag_collision inactive", statuses[1])
	}
	for _, m := range set.Mappings() {
		if m.Active || m.VirtualRoot != "" {
			t.Fatalf("collided mapping = %+v, want inactive with no virtual root", m)
		}
	}

	if got, stats := pathvirtualization.VirtualizeText("open "+activeRoot+"/file.go", set); got != "open "+activeRoot+"/file.go" || stats.Rewritten != 0 {
		t.Fatalf("VirtualizeText(collided active twin) = %q stats %+v, want unchanged", got, stats)
	}
	alias := "/.aip" + active.V2Tag + "/file.go"
	if got, outcome := pathvirtualization.ExpandText(alias, set, pathvirtualization.EmbeddedAliasReject); got != "" || !outcome.Refused || outcome.Result != pathvirtualization.ExpandResultWorkspaceMismatch {
		t.Fatalf("ExpandText reject collided = %q %+v, want refusal mismatch", got, outcome)
	}
	if got, outcome := pathvirtualization.ExpandText(alias, set, pathvirtualization.EmbeddedAliasPassThrough); got != alias || outcome.Mismatched != 1 {
		t.Fatalf("ExpandText pass-through collided = %q %+v, want untouched mismatch", got, outcome)
	}
}

func TestNewMappingSetEmptyIsValidAndInert(t *testing.T) {
	t.Parallel()

	set, statuses := v2MustSet(t)
	if len(statuses) != 0 || len(set.Mappings()) != 0 || set.Len() != 0 {
		t.Fatalf("empty set = %+v statuses %d, want inert", set, len(statuses))
	}
	text := "open " + v2POSIXRoot + "/file.go"
	got, _ := pathvirtualization.VirtualizeText(text, set)
	if got != text {
		t.Fatalf("empty-set VirtualizeText = %q, want unchanged", got)
	}
}
