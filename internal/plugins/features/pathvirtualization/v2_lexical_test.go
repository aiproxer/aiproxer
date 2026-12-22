package pathvirtualization_test

import (
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/features/pathvirtualization"
)

const (
	v2LexPOSIXRoot = "/home/dev/projects/aiproxer-example-project"
	v2LexDriveRoot = `C:\Users\dev\code\repos\aiproxer-example-project`
	v2LexUNCRoot   = `\\build01\team\code\repos\aiproxer-example-project`
	v2LexExtDrive  = `\\?\C:\Users\dev\code\repos\aiproxer-example-project`
	v2LexExtUNC    = `\\?\UNC\build01\team\code\repos\aiproxer-example-project`
)

func v2LexSingle(t *testing.T, root string) (pathvirtualization.MappingSet, pathvirtualization.V2Mapping) {
	t.Helper()
	set, statuses := v2MustSet(t, root)
	if len(statuses) != 1 || !statuses[0].Active {
		t.Fatalf("single set statuses = %+v, want one active", statuses)
	}
	return set, set.Mappings()[0]
}

func TestVirtualizeTextRewritesChildAndBareRoots(t *testing.T) {
	t.Parallel()

	set, m := v2LexSingle(t, v2LexPOSIXRoot)

	got, stats := pathvirtualization.VirtualizeText("open "+v2LexPOSIXRoot+"/src/main.go now", set)
	want := "open " + m.VirtualRoot + "src/main.go now"
	if got != want {
		t.Fatalf("child = %q, want %q", got, want)
	}
	if stats.Eligible != 1 || stats.Rewritten != 1 || stats.V1Normalized != 0 {
		t.Fatalf("child stats = %+v, want Eligible=1 Rewritten=1", stats)
	}
	if stats.BytesBefore != len("open "+v2LexPOSIXRoot+"/src/main.go now") || stats.BytesAfter != len(want) {
		t.Fatalf("child byte stats = %+v", stats)
	}

	// Bare root without a trailing separator omits the separator so ExpandText
	// reconstructs the original bare spelling byte-for-byte (critical for exact
	// edit.oldText matches). Bare root with a trailing separator keeps one.
	noSlash := strings.TrimSuffix(m.VirtualRoot, "/")
	if got, _ := pathvirtualization.VirtualizeText(v2LexPOSIXRoot, set); got != noSlash {
		t.Fatalf("bare EOF = %q, want %q", got, noSlash)
	}
	if got, _ := pathvirtualization.VirtualizeText(v2LexPOSIXRoot+"/", set); got != m.VirtualRoot {
		t.Fatalf("bare trailing slash = %q, want %q (no double slash)", got, m.VirtualRoot)
	}
	if got, _ := pathvirtualization.VirtualizeText(`"`+v2LexPOSIXRoot+`"`, set); got != `"`+noSlash+`"` {
		t.Fatalf("bare quoted = %q, want quoted bare virtual root", got)
	}
	if back, outcome := pathvirtualization.ExpandText(func() string { v, _ := pathvirtualization.VirtualizeText("cd "+v2LexPOSIXRoot+" && ls", set); return v }(), set, pathvirtualization.EmbeddedAliasReject); outcome.Refused || back != "cd "+v2LexPOSIXRoot+" && ls" {
		t.Fatalf("bare round-trip = %q %+v", back, outcome)
	}

	// Every occurrence rewrites in the one pass.
	text := v2LexPOSIXRoot + "/a.go and " + v2LexPOSIXRoot + "/b.go"
	got, stats = pathvirtualization.VirtualizeText(text, set)
	want = m.VirtualRoot + "a.go and " + m.VirtualRoot + "b.go"
	if got != want || stats.Rewritten != 2 {
		t.Fatalf("multi = %q stats %+v, want %q rewritten=2", got, stats, want)
	}

	// Suffix bytes survive untouched, including a POSIX backslash and spaces.
	got, _ = pathvirtualization.VirtualizeText(v2LexPOSIXRoot+`/a\b.go`, set)
	if got != m.VirtualRoot+`a\b.go` {
		t.Fatalf("backslash suffix = %q", got)
	}
	got, _ = pathvirtualization.VirtualizeText(v2LexPOSIXRoot+"/my file.go", set)
	if got != m.VirtualRoot+"my file.go" {
		t.Fatalf("space suffix = %q", got)
	}
}

func TestVirtualizeTextBoundaries(t *testing.T) {
	t.Parallel()

	set, m := v2LexSingle(t, v2LexPOSIXRoot)

	unchanged := []string{
		"foo" + v2LexPOSIXRoot + "/file.go",          // left-attached word
		"/backup" + v2LexPOSIXRoot + "/file.go",      // root is a deeper segment
		"file" + "://" + v2LexPOSIXRoot + "/file.go", // URL authority slashes
		"https://example.com" + v2LexPOSIXRoot + "/x",
		v2LexPOSIXRoot + "-extra/file.go", // right boundary: '-'
		v2LexPOSIXRoot + ".bak",           // right boundary: '.'
		v2LexPOSIXRoot + "_2/file.go",     // right boundary: '_'
		v2LexPOSIXRoot + "x/file.go",      // right boundary: alnum
		"prefix-" + v2LexPOSIXRoot,        // left boundary '-'
	}
	for _, text := range unchanged {
		got, stats := pathvirtualization.VirtualizeText(text, set)
		if got != text || stats.Rewritten != 0 {
			t.Fatalf("VirtualizeText(%q) = %q stats %+v, want unchanged", text, got, stats)
		}
	}

	noSlash := strings.TrimSuffix(m.VirtualRoot, "/")
	rewritten := []struct{ text, want string }{
		{"PATH=/bin:" + v2LexPOSIXRoot + "/file.go", "PATH=/bin:" + m.VirtualRoot + "file.go"},
		{"cd " + v2LexPOSIXRoot, "cd " + noSlash},
		{"(" + v2LexPOSIXRoot + ")", "(" + noSlash + ")"},
		{"[" + v2LexPOSIXRoot + "/a.go]", "[" + m.VirtualRoot + "a.go]"},
	}
	for _, tc := range rewritten {
		got, _ := pathvirtualization.VirtualizeText(tc.text, set)
		if got != tc.want {
			t.Fatalf("VirtualizeText(%q) = %q, want %q", tc.text, got, tc.want)
		}
	}

	// Ordinary text with no root returns the input verbatim.
	text := "nothing to see here"
	got, stats := pathvirtualization.VirtualizeText(text, set)
	if got != text || stats.BytesBefore != len(text) || stats.BytesAfter != len(text) {
		t.Fatalf("plain = %q %+v, want verbatim", got, stats)
	}
}

func TestVirtualizeTextLongestPrefixFirst(t *testing.T) {
	t.Parallel()

	short := "/home/dev/projects/alpha-workspace"
	long := short + "/sub/worktree/deep/path"
	set, _ := v2MustSet(t, short, long)
	mappings := set.Mappings()
	if len(mappings) != 2 || mappings[0].RealRoot != long {
		t.Fatalf("mappings order = %+v, want long root first", mappings)
	}
	longVirtual := mappings[0].VirtualRoot
	shortVirtual := mappings[1].VirtualRoot

	got, _ := pathvirtualization.VirtualizeText("open "+long+"/file.go", set)
	if got != "open "+longVirtual+"file.go" {
		t.Fatalf("long child = %q, want %q", got, "open "+longVirtual+"file.go")
	}
	got, _ = pathvirtualization.VirtualizeText("open "+short+"/other.go", set)
	if got != "open "+shortVirtual+"other.go" {
		t.Fatalf("short child = %q, want %q", got, "open "+shortVirtual+"other.go")
	}
	// A sibling whose name extends the long root's last segment stays with
	// the short root.
	got, _ = pathvirtualization.VirtualizeText(long+"-extra/file.go", set)
	if got != shortVirtual+"sub/worktree/deep/path-extra/file.go" {
		t.Fatalf("sibling = %q, want short-root rewrite", got)
	}
}

func TestVirtualizeTextWindowsFlavors(t *testing.T) {
	t.Parallel()

	cases := []struct {
		root, childSuffix, wantSuffix string
	}{
		{v2LexDriveRoot, `\src\main.go`, `\src\main.go`},
		{v2LexUNCRoot, `\src\main.go`, `\src\main.go`},
		{v2LexExtDrive, `\src\main.go`, `\src\main.go`},
		{v2LexExtUNC, `\src\main.go`, `\src\main.go`},
	}
	for _, tc := range cases {
		set, m := v2LexSingle(t, tc.root)
		got, _ := pathvirtualization.VirtualizeText("open "+tc.root+tc.childSuffix+" end", set)
		want := "open " + m.VirtualRoot + strings.TrimPrefix(tc.wantSuffix, `\`) + " end"
		if got != want {
			t.Fatalf("%q child = %q, want %q", tc.root, got, want)
		}
	}

	// Windows matching folds case and treats separators equivalently; the
	// emitted alias is the canonical spelling and the suffix keeps its bytes.
	set, m := v2LexSingle(t, v2LexDriveRoot)
	got, _ := pathvirtualization.VirtualizeText(`open c:/users/DEV/code/repos/aiproxer-example-project/src/main.go`, set)
	if want := "open " + m.VirtualRoot + "src/main.go"; got != want {
		t.Fatalf("folded drive = %q, want %q", got, want)
	}
	// Expansion reconstructs the authoritative stored spelling plus the
	// untouched suffix: the root part's case and separator folding is not
	// reversed, suffix bytes after the boundary separator are preserved.
	if back, outcome := pathvirtualization.ExpandText(got, set, pathvirtualization.EmbeddedAliasReject); back != `open `+v2LexDriveRoot+`\src/main.go` || outcome.Refused {
		t.Fatalf("folded round trip = %q %+v, want authoritative spelling", back, outcome)
	}
}

func TestVirtualizeTextNormalizesLegacyV1Only(t *testing.T) {
	t.Parallel()

	set, m := v2LexSingle(t, v2LexPOSIXRoot)
	v1, reason := pathvirtualization.DeriveMapping(v2LexPOSIXRoot)
	if reason != pathvirtualization.SkipReasonNone || v1.VirtualRoot == "" {
		t.Fatalf("V1 fixture inactive: %+v %v", v1, reason)
	}

	got, stats := pathvirtualization.VirtualizeText("open "+v1.VirtualRoot+"src/main.go end", set)
	want := "open " + m.VirtualRoot + "src/main.go end"
	if got != want {
		t.Fatalf("V1 normalize = %q, want %q", got, want)
	}
	if stats.V1Normalized != 1 || stats.Rewritten != 0 || stats.Eligible != 1 {
		t.Fatalf("V1 stats = %+v, want V1Normalized=1", stats)
	}

	// A stale V1 alias (another workspace) and a malformed V1 alias are left
	// byte-identical for inbound fail-closed handling to refuse.
	otherV1, _ := pathvirtualization.DeriveMapping("/home/dev/workspaces/aip-path-virtualization-main-checkout")
	stale := "open " + otherV1.VirtualRoot + "src/main.go"
	if got, stats := pathvirtualization.VirtualizeText(stale, set); got != stale || stats.V1Normalized != 0 {
		t.Fatalf("stale V1 = %q %+v, want unchanged", got, stats)
	}
	malformed := "open /.__aip_v1__/w_short/src/main.go"
	if got, _ := pathvirtualization.VirtualizeText(malformed, set); got != malformed {
		t.Fatalf("malformed V1 = %q, want unchanged", got)
	}

	// Unrecognized V2-shaped aliases are never dropped or altered outbound.
	staleV2 := "open /.aip" + v2WrongTag(m.V2Tag) + "/src/main.go"
	if got, _ := pathvirtualization.VirtualizeText(staleV2, set); got != staleV2 {
		t.Fatalf("stale V2 = %q, want unchanged", got)
	}
}

func TestExpandTextPOSIXChildBareAndDelimiters(t *testing.T) {
	t.Parallel()

	set, m := v2LexSingle(t, v2LexPOSIXRoot)
	noSlash := strings.TrimSuffix(m.VirtualRoot, "/")

	got, outcome := pathvirtualization.ExpandText(m.VirtualRoot+"src/main.go", set, pathvirtualization.EmbeddedAliasReject)
	if got != v2LexPOSIXRoot+"/src/main.go" || outcome.Refused || outcome.Expanded != 1 || outcome.Result != pathvirtualization.ExpandResultExpanded {
		t.Fatalf("child = %q %+v", got, outcome)
	}

	// Bare alias without trailing separator expands to the exact real root;
	// with one trailing separator it expands through joinRootSuffix.
	if got, _ := pathvirtualization.ExpandText(noSlash, set, pathvirtualization.EmbeddedAliasReject); got != v2LexPOSIXRoot {
		t.Fatalf("bare no-slash = %q, want real root", got)
	}
	if got, _ := pathvirtualization.ExpandText(m.VirtualRoot, set, pathvirtualization.EmbeddedAliasReject); got != v2LexPOSIXRoot+"/" {
		t.Fatalf("bare slash = %q, want real root + '/'", got)
	}
	if got, _ := pathvirtualization.ExpandText("cat "+noSlash+" now", set, pathvirtualization.EmbeddedAliasReject); got != "cat "+v2LexPOSIXRoot+" now" {
		t.Fatalf("bare delimited = %q", got)
	}
	if got, _ := pathvirtualization.ExpandText(`"`+noSlash+`"`, set, pathvirtualization.EmbeddedAliasReject); got != `"`+v2LexPOSIXRoot+`"` {
		t.Fatalf("bare quoted = %q", got)
	}

	// ':' and '=' are left delimiters (PATH-style lists).
	got, _ = pathvirtualization.ExpandText("PATH=/bin:"+m.VirtualRoot+"tool", set, pathvirtualization.EmbeddedAliasReject)
	if got != "PATH=/bin:"+v2LexPOSIXRoot+"/tool" {
		t.Fatalf("PATH list = %q", got)
	}

	// Ordinary real paths and prose pass through untouched even under Reject.
	plain := "open " + v2LexPOSIXRoot + "/src/main.go and hello"
	if got, outcome := pathvirtualization.ExpandText(plain, set, pathvirtualization.EmbeddedAliasReject); got != plain || outcome.Result != pathvirtualization.ExpandResultNotApplicable {
		t.Fatalf("plain = %q %+v, want unchanged not-applicable", got, outcome)
	}
}

func TestExpandTextRootWithTrailingSeparator(t *testing.T) {
	t.Parallel()

	set, m := v2LexSingle(t, v2LexPOSIXRoot+"/")
	if got, _ := pathvirtualization.ExpandText(m.VirtualRoot+"src/main.go", set, pathvirtualization.EmbeddedAliasReject); got != v2LexPOSIXRoot+"/src/main.go" {
		t.Fatalf("trailing-root child = %q, want single separator", got)
	}
	noSlash := strings.TrimSuffix(m.VirtualRoot, "/")
	if got, _ := pathvirtualization.ExpandText(noSlash, set, pathvirtualization.EmbeddedAliasReject); got != v2LexPOSIXRoot+"/" {
		t.Fatalf("trailing-root bare = %q, want spelled real root", got)
	}
	// Bare-root trailing-separator normalization: a bare occurrence spelled
	// without the configured trailing separator virtualizes to the bare
	// alias and expands to the authoritative stored spelling with it.
	virtual, _ := pathvirtualization.VirtualizeText("cd "+v2LexPOSIXRoot+" && ls", set)
	if got, outcome := pathvirtualization.ExpandText(virtual, set, pathvirtualization.EmbeddedAliasReject); got != "cd "+v2LexPOSIXRoot+"/ && ls" || outcome.Refused {
		t.Fatalf("bare round trip = %q %+v, want authoritative spelling", got, outcome)
	}
}

// TestVirtualizeExpandRoundTripMultipleTrailingSeparators pins exact
// round-trip fidelity for roots configured with a trailing-separator run:
// the run spelled by the text is part of the root occurrence, so
// virtualization consumes it (up to the stored run) instead of preserving
// all but one separator as suffix. Expansion would otherwise prepend the
// full stored run to the preserved remainder and invent separators the
// text never had. Fewer separators than stored still normalize to the
// authoritative stored spelling; separators beyond the stored run remain
// suffix bytes and round-trip exactly.
func TestVirtualizeExpandRoundTripMultipleTrailingSeparators(t *testing.T) {
	t.Parallel()

	for _, trail := range []string{"//", "///"} {
		root := v2LexPOSIXRoot + trail
		set, m := v2LexSingle(t, root)

		child := "open " + root + "src/main.go end"
		virtual, stats := pathvirtualization.VirtualizeText(child, set)
		if want := "open " + m.VirtualRoot + "src/main.go end"; virtual != want || stats.Rewritten != 1 {
			t.Fatalf("trail %q child virtual = %q stats %+v, want %q", trail, virtual, stats, want)
		}
		if back, outcome := pathvirtualization.ExpandText(virtual, set, pathvirtualization.EmbeddedAliasReject); back != child || outcome.Refused || outcome.Expanded != stats.Rewritten {
			t.Fatalf("trail %q child round trip = %q %+v, want exact %q", trail, back, outcome, child)
		}

		for _, bare := range []string{root, "cd " + root + " && ls"} {
			virtual, _ := pathvirtualization.VirtualizeText(bare, set)
			if want := strings.Replace(bare, root, m.VirtualRoot, 1); virtual != want {
				t.Fatalf("trail %q bare %q virtual = %q, want %q", trail, bare, virtual, want)
			}
			if back, outcome := pathvirtualization.ExpandText(virtual, set, pathvirtualization.EmbeddedAliasReject); back != bare || outcome.Refused {
				t.Fatalf("trail %q bare round trip = %q %+v, want exact %q", trail, back, outcome, bare)
			}
		}

		extra := "open " + root + "/src/main.go end"
		virtual, _ = pathvirtualization.VirtualizeText(extra, set)
		if want := "open " + m.VirtualRoot + "/src/main.go end"; virtual != want {
			t.Fatalf("trail %q extra virtual = %q, want %q", trail, virtual, want)
		}
		if back, outcome := pathvirtualization.ExpandText(virtual, set, pathvirtualization.EmbeddedAliasReject); back != extra || outcome.Refused {
			t.Fatalf("trail %q extra round trip = %q %+v, want exact %q", trail, back, outcome, extra)
		}

		fewer := "open " + v2LexPOSIXRoot + "/src/main.go end"
		virtual, _ = pathvirtualization.VirtualizeText(fewer, set)
		if want := "open " + m.VirtualRoot + "src/main.go end"; virtual != want {
			t.Fatalf("trail %q fewer virtual = %q, want %q", trail, virtual, want)
		}
		if back, outcome := pathvirtualization.ExpandText(virtual, set, pathvirtualization.EmbeddedAliasReject); back != "open "+root+"src/main.go end" || outcome.Refused {
			t.Fatalf("trail %q fewer round trip = %q %+v, want authoritative stored spelling", trail, back, outcome)
		}
	}

	// Windows flavors count both separator bytes in the stored trailing run
	// and in the text: a double-backslash stored run is consumed as root
	// spelling, and a forward-slash spelling of it folds to the stored run
	// on expansion, like every other folded Windows segment.
	driveRoot := v2LexDriveRoot + `\\`
	set, m := v2LexSingle(t, driveRoot)
	child := "open " + driveRoot + `src\main.go end`
	virtual, stats := pathvirtualization.VirtualizeText(child, set)
	if want := "open " + m.VirtualRoot + `src\main.go end`; virtual != want || stats.Rewritten != 1 {
		t.Fatalf("windows child virtual = %q stats %+v, want %q", virtual, stats, want)
	}
	if back, outcome := pathvirtualization.ExpandText(virtual, set, pathvirtualization.EmbeddedAliasReject); back != child || outcome.Refused {
		t.Fatalf("windows child round trip = %q %+v, want exact %q", back, outcome, child)
	}
	folded := "open " + v2LexDriveRoot + "//src/main.go end"
	virtual, _ = pathvirtualization.VirtualizeText(folded, set)
	if want := "open " + m.VirtualRoot + "src/main.go end"; virtual != want {
		t.Fatalf("windows folded virtual = %q, want %q", virtual, want)
	}
	if back, outcome := pathvirtualization.ExpandText(virtual, set, pathvirtualization.EmbeddedAliasReject); back != "open "+driveRoot+`src/main.go end` || outcome.Refused {
		t.Fatalf("windows folded round trip = %q %+v, want authoritative stored spelling", back, outcome)
	}
}

func TestExpandTextWindowsForms(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		root       string
		aliasChild string
		want       string
	}{
		{"drive", v2LexDriveRoot, `\src\main.go`, v2LexDriveRoot + `\src\main.go`},
		{"drive_forward_slash", v2LexDriveRoot, `/src/main.go`, v2LexDriveRoot + `/src/main.go`},
		{"unc", v2LexUNCRoot, `\branches\main\file.go`, v2LexUNCRoot + `\branches\main\file.go`},
		{"extended_drive", v2LexExtDrive, `\src\main.go`, v2LexExtDrive + `\src\main.go`},
		{"extended_unc", v2LexExtUNC, `\src\main.go`, v2LexExtUNC + `\src\main.go`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			set, m := v2LexSingle(t, tc.root)
			// aliasChild carries its own boundary separator, so drop the
			// virtual root's trailing separator before appending it.
			alias := m.VirtualRoot[:len(m.VirtualRoot)-1] + tc.aliasChild
			got, outcome := pathvirtualization.ExpandText(alias, set, pathvirtualization.EmbeddedAliasReject)
			if got != tc.want || outcome.Refused {
				t.Fatalf("%s = %q %+v, want %q", tc.name, got, outcome, tc.want)
			}
		})
	}

	// Bare UNC alias with no share is a complete alias root.
	set, m := v2LexSingle(t, v2LexUNCRoot)
	noSep := strings.TrimSuffix(m.VirtualRoot, `\`)
	if got, _ := pathvirtualization.ExpandText(noSep, set, pathvirtualization.EmbeddedAliasReject); got != v2LexUNCRoot {
		t.Fatalf("bare UNC = %q, want %q", got, v2LexUNCRoot)
	}
	if got, _ := pathvirtualization.ExpandText(m.VirtualRoot, set, pathvirtualization.EmbeddedAliasReject); got != v2LexUNCRoot+`\` {
		t.Fatalf("bare UNC slash = %q, want real root + separator", got)
	}

	// Mangled volume spellings of drive aliases expand under Windows rules.
	driveSet, dm := v2LexSingle(t, v2LexDriveRoot)
	mangled := "/C:/.aip" + dm.V2Tag + "/src/main.go"
	if got, _ := pathvirtualization.ExpandText("open "+mangled, driveSet, pathvirtualization.EmbeddedAliasReject); got != "open "+v2LexDriveRoot+"/src/main.go" {
		t.Fatalf("mangled drive = %q", got)
	}
	lower := "c:\\.aip" + dm.V2Tag + `\src\main.go`
	if got, _ := pathvirtualization.ExpandText(lower, driveSet, pathvirtualization.EmbeddedAliasReject); got != v2LexDriveRoot+`\src\main.go` {
		t.Fatalf("lower drive = %q", got)
	}

	extSet, em := v2LexSingle(t, v2LexExtDrive)
	mangledExt := "//?/C:/.aip" + em.V2Tag + "/src/main.go"
	if got, _ := pathvirtualization.ExpandText(mangledExt, extSet, pathvirtualization.EmbeddedAliasReject); got != v2LexExtDrive+"/src/main.go" {
		t.Fatalf("mangled extended drive = %q", got)
	}
	extUNCSet, um := v2LexSingle(t, v2LexExtUNC)
	mangledUNC := "//?/UNC/.aip" + um.V2Tag + "/src/main.go"
	if got, _ := pathvirtualization.ExpandText(mangledUNC, extUNCSet, pathvirtualization.EmbeddedAliasReject); got != v2LexExtUNC+"/src/main.go" {
		t.Fatalf("mangled extended UNC = %q", got)
	}
}

func TestExpandTextLeftBoundaryNotHijacked(t *testing.T) {
	t.Parallel()

	set, m := v2LexSingle(t, v2LexPOSIXRoot)
	notAliases := []string{
		"/backup" + m.VirtualRoot + "file.go",
		"foo" + m.VirtualRoot + "file.go",
		"/backup/.aip" + m.V2Tag + "/file.go",
	}
	for _, text := range notAliases {
		got, outcome := pathvirtualization.ExpandText(text, set, pathvirtualization.EmbeddedAliasReject)
		if got != text || outcome.Refused || outcome.Expanded != 0 {
			t.Fatalf("ExpandText(%q) = %q %+v, want untouched", text, got, outcome)
		}
	}
}

func TestExpandTextMalformedV2(t *testing.T) {
	t.Parallel()

	set, m := v2LexSingle(t, v2LexPOSIXRoot)
	_ = m
	malformed := []string{
		"/.aip1/file.go",
		"/.aip123456/file.go",
		"/.aip12345678/file.go",
		"/.aip123456a/file.go",
		"/.aip1234567x/file.go",
		"/.AIP1234567/file.go",
		`/.aip1234567\file.go`,
	}
	for _, text := range malformed {
		got, outcome := pathvirtualization.ExpandText(text, set, pathvirtualization.EmbeddedAliasReject)
		if got != "" || !outcome.Refused || outcome.Result != pathvirtualization.ExpandResultMalformedReservedAlias {
			t.Fatalf("reject %q = %q %+v, want refusal malformed", text, got, outcome)
		}
		got, outcome = pathvirtualization.ExpandText(text, set, pathvirtualization.EmbeddedAliasPassThrough)
		if got != text || outcome.Refused || outcome.Malformed != 1 {
			t.Fatalf("pass-through %q = %q %+v, want untouched malformed=1", text, got, outcome)
		}
	}

	ordinary := []string{
		"/.aiproxer/file.go",
		"/.aip/file.go",
		"/.aip_config/file.go",
		"/.aip-test/file.go",
		"my.aip1234567/file.go",
		"/home/u/.aip-config/file.go",
	}
	for _, text := range ordinary {
		got, outcome := pathvirtualization.ExpandText(text, set, pathvirtualization.EmbeddedAliasReject)
		if got != text || outcome.Refused {
			t.Fatalf("ordinary %q = %q %+v, want untouched", text, got, outcome)
		}
	}
}

func TestExpandTextMismatchPolicies(t *testing.T) {
	t.Parallel()

	set, m := v2LexSingle(t, v2LexPOSIXRoot)
	stale := "/.aip" + v2WrongTag(m.V2Tag) + "/file.go"

	got, outcome := pathvirtualization.ExpandText(stale, set, pathvirtualization.EmbeddedAliasReject)
	if got != "" || !outcome.Refused || outcome.Result != pathvirtualization.ExpandResultWorkspaceMismatch {
		t.Fatalf("stale reject = %q %+v, want refusal mismatch", got, outcome)
	}
	got, outcome = pathvirtualization.ExpandText(stale, set, pathvirtualization.EmbeddedAliasPassThrough)
	if got != stale || outcome.Mismatched != 1 || outcome.Refused {
		t.Fatalf("stale pass-through = %q %+v, want untouched mismatched=1", got, outcome)
	}

	// Wrong flavor and wrong drive are mismatches, never expansions.
	driveSet, dm := v2LexSingle(t, v2LexDriveRoot)
	wrongFlavor := "/.aip" + dm.V2Tag + "/file.go"
	if got, outcome := pathvirtualization.ExpandText(wrongFlavor, driveSet, pathvirtualization.EmbeddedAliasReject); !outcome.Refused || got != "" {
		t.Fatalf("wrong flavor = %q %+v, want refusal", got, outcome)
	}
	wrongDrive := `D:\.aip` + dm.V2Tag + `\file.go`
	if got, outcome := pathvirtualization.ExpandText(wrongDrive, driveSet, pathvirtualization.EmbeddedAliasReject); !outcome.Refused || got != "" {
		t.Fatalf("wrong drive = %q %+v, want refusal", got, outcome)
	}

	// Pass-through expands valid aliases around invalid ones; Reject never
	// returns a partially expanded string.
	mixed := m.VirtualRoot + "ok.go and " + stale + " and /.aip1/bad.go"
	got, outcome = pathvirtualization.ExpandText(mixed, set, pathvirtualization.EmbeddedAliasPassThrough)
	wantMixed := v2LexPOSIXRoot + "/ok.go and " + stale + " and /.aip1/bad.go"
	if got != wantMixed || outcome.Expanded != 1 || outcome.Mismatched != 1 || outcome.Malformed != 1 {
		t.Fatalf("mixed pass-through = %q %+v, want %q", got, outcome, wantMixed)
	}
	got, outcome = pathvirtualization.ExpandText(mixed, set, pathvirtualization.EmbeddedAliasReject)
	if got != "" || !outcome.Refused || outcome.Result != pathvirtualization.ExpandResultWorkspaceMismatch || outcome.Expanded != 0 {
		t.Fatalf("mixed reject = %q %+v, want refusal at first problem (mismatch) with no counted expansion", got, outcome)
	}
}

func TestExpandTextLegacyV1(t *testing.T) {
	t.Parallel()

	set, m := v2LexSingle(t, v2LexPOSIXRoot)
	_ = m
	v1, _ := pathvirtualization.DeriveMapping(v2LexPOSIXRoot)

	got, outcome := pathvirtualization.ExpandText(v1.VirtualRoot+"src/main.go", set, pathvirtualization.EmbeddedAliasReject)
	if got != v2LexPOSIXRoot+"/src/main.go" || outcome.Expanded != 1 {
		t.Fatalf("V1 child = %q %+v", got, outcome)
	}

	otherV1, _ := pathvirtualization.DeriveMapping("/home/dev/workspaces/aip-path-virtualization-main-checkout")
	stale := otherV1.VirtualRoot + "src/main.go"
	if got, outcome := pathvirtualization.ExpandText(stale, set, pathvirtualization.EmbeddedAliasReject); got != "" || !outcome.Refused || outcome.Result != pathvirtualization.ExpandResultWorkspaceMismatch {
		t.Fatalf("stale V1 = %q %+v, want refusal mismatch", got, outcome)
	}

	malformed := "/.__aip_v1__/w_short/src/main.go"
	if got, outcome := pathvirtualization.ExpandText(malformed, set, pathvirtualization.EmbeddedAliasReject); got != "" || !outcome.Refused || outcome.Result != pathvirtualization.ExpandResultMalformedReservedAlias {
		t.Fatalf("malformed V1 = %q %+v, want refusal malformed", got, outcome)
	}
	if got, outcome := pathvirtualization.ExpandText(malformed, set, pathvirtualization.EmbeddedAliasPassThrough); got != malformed || outcome.Malformed != 1 {
		t.Fatalf("malformed V1 pass-through = %q %+v, want untouched", got, outcome)
	}

	// Mangled V1 drive spelling expands through the shared V1 recognizer.
	driveSet, _ := v2LexSingle(t, v2LexDriveRoot)
	dv1, _ := pathvirtualization.DeriveMapping(v2LexDriveRoot)
	mangled := "/C:/.__aip_v1__/w_" + dv1.WorkspaceTag + "/src/main.go"
	if got, outcome := pathvirtualization.ExpandText(mangled, driveSet, pathvirtualization.EmbeddedAliasReject); got != v2LexDriveRoot+"/src/main.go" || outcome.Refused {
		t.Fatalf("mangled V1 drive = %q %+v", got, outcome)
	}
}

func TestExpandTextEmptySetFailsClosed(t *testing.T) {
	t.Parallel()

	set, _ := v2MustSet(t)
	alias := "/.aip1234567/file.go"
	if got, outcome := pathvirtualization.ExpandText(alias, set, pathvirtualization.EmbeddedAliasReject); got != "" || !outcome.Refused || outcome.Result != pathvirtualization.ExpandResultWorkspaceMismatch {
		t.Fatalf("empty-set reject = %q %+v, want refusal mismatch", got, outcome)
	}
	if got, outcome := pathvirtualization.ExpandText(alias, set, pathvirtualization.EmbeddedAliasPassThrough); got != alias || outcome.Mismatched != 1 {
		t.Fatalf("empty-set pass-through = %q %+v, want untouched mismatch", got, outcome)
	}
	if got, outcome := pathvirtualization.ExpandText("/.aip1/file.go", set, pathvirtualization.EmbeddedAliasReject); got != "" || !outcome.Refused || outcome.Result != pathvirtualization.ExpandResultMalformedReservedAlias {
		t.Fatalf("empty-set malformed = %q %+v, want refusal malformed", got, outcome)
	}
	plain := "just prose"
	if got, outcome := pathvirtualization.ExpandText(plain, set, pathvirtualization.EmbeddedAliasReject); got != plain || outcome.Refused {
		t.Fatalf("empty-set plain = %q %+v, want unchanged", got, outcome)
	}
}

func TestExpandTextWindowsUppercaseSegmentAndColonTerminator(t *testing.T) {
	t.Parallel()

	driveSet, dm := v2LexSingle(t, v2LexDriveRoot)
	upper := `C:\.AIP` + dm.V2Tag + `\src\main.go`
	if got, outcome := pathvirtualization.ExpandText(upper, driveSet, pathvirtualization.EmbeddedAliasReject); got != v2LexDriveRoot+`\src\main.go` || outcome.Refused {
		t.Fatalf("windows uppercase segment = %q %+v, want expansion", got, outcome)
	}

	posixSet, pm := v2LexSingle(t, v2LexPOSIXRoot)
	noSlash := strings.TrimSuffix(pm.VirtualRoot, "/")
	if got, _ := pathvirtualization.ExpandText("ls "+noSlash+":", posixSet, pathvirtualization.EmbeddedAliasReject); got != "ls "+v2LexPOSIXRoot+":" {
		t.Fatalf("colon-terminated bare = %q, want real root + ':'", got)
	}
}

func TestExpandTextMarginInactiveRootFailsClosed(t *testing.T) {
	t.Parallel()

	short := "/a/b"
	m, reason := pathvirtualization.DeriveV2Mapping(short)
	if reason != pathvirtualization.V2SkipReasonMarginTooSmall || m.V2Tag == "" {
		t.Fatalf("short derive = %+v %q, want margin-inactive with tag", m, reason)
	}
	set, _ := v2MustSet(t, short)
	alias := "/.aip" + m.V2Tag + "/file.go"
	if got, outcome := pathvirtualization.ExpandText(alias, set, pathvirtualization.EmbeddedAliasReject); got != "" || !outcome.Refused || outcome.Result != pathvirtualization.ExpandResultWorkspaceMismatch {
		t.Fatalf("margin-inactive alias = %q %+v, want refusal mismatch", got, outcome)
	}
}

func TestVirtualizeTextNormalizesWindowsV1(t *testing.T) {
	t.Parallel()

	set, m := v2LexSingle(t, v2LexDriveRoot)
	v1, _ := pathvirtualization.DeriveMapping(v2LexDriveRoot)
	got, stats := pathvirtualization.VirtualizeText("open "+v1.VirtualRoot+`src\main.go`, set)
	want := "open " + m.VirtualRoot + `src\main.go`
	if got != want || stats.V1Normalized != 1 {
		t.Fatalf("windows V1 normalize = %q %+v, want %q", got, stats, want)
	}
}

func TestLongestAliasRootLen(t *testing.T) {
	t.Parallel()

	empty, _ := v2MustSet(t)
	if got := pathvirtualization.LongestAliasRootLen(empty); got != 0 {
		t.Fatalf("empty LongestAliasRootLen = %d, want 0", got)
	}
	posixSet, m := v2LexSingle(t, v2LexPOSIXRoot)
	if got := pathvirtualization.LongestAliasRootLen(posixSet); got != len(m.VirtualRoot) {
		t.Fatalf("posix LongestAliasRootLen = %d, want %d", got, len(m.VirtualRoot))
	}
	extSet, _ := v2LexSingle(t, v2LexExtUNC)
	if got := pathvirtualization.LongestAliasRootLen(extSet); got != 20 {
		t.Fatalf("extended UNC LongestAliasRootLen = %d, want 20", got)
	}
	if pathvirtualization.MaxV2AliasRootLen != len(`\\?\UNC\.aip0000000\`) {
		t.Fatalf("MaxV2AliasRootLen = %d, want len of extended UNC form", pathvirtualization.MaxV2AliasRootLen)
	}
}

func TestScanReservedAliasAny(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		raw  string
		want pathvirtualization.ReservedAliasPresence
	}{
		{"empty", "", pathvirtualization.ReservedAliasAbsent},
		{"prose", "hello world", pathvirtualization.ReservedAliasAbsent},
		{"aiproxer", "/.aiproxer/", pathvirtualization.ReservedAliasAbsent},
		{"bare_aip", "/.aip/", pathvirtualization.ReservedAliasAbsent},
		{"aip_config", "/.aip_config/file", pathvirtualization.ReservedAliasAbsent},
		{"mid_segment", "my.aip1234567/file", pathvirtualization.ReservedAliasAbsent},
		{"posix_wellformed", "/.aip1234567/src/main.go", pathvirtualization.ReservedAliasWellFormed},
		{"start_of_bytes", ".aip1234567/src", pathvirtualization.ReservedAliasWellFormed},
		{"drive", `C:\.aip1234567\src`, pathvirtualization.ReservedAliasWellFormed},
		{"extended_unc", `\\?\UNC\.aip1234567\src`, pathvirtualization.ReservedAliasWellFormed},
		{"json_escaped_backslash_drive", `"C:\\.aip1234567\\src\\main.go"`, pathvirtualization.ReservedAliasWellFormed},
		{"json_unicode_projection", "\"/\\u002eaip1234567/src/main.go\"", pathvirtualization.ReservedAliasWellFormed},
		{"deep_segment", "/home/u/.aip1234567/file.go", pathvirtualization.ReservedAliasWellFormed},
		{"short_malformed", "/.aip1/file.go", pathvirtualization.ReservedAliasMalformedTag},
		{"six_digit_malformed", "/.aip123456/file.go", pathvirtualization.ReservedAliasMalformedTag},
		{"eight_digit_malformed", "/.aip12345678/file.go", pathvirtualization.ReservedAliasMalformedTag},
		{"v1_wellformed", "/.__aip_v1__/w_abcdefghijklmnopqrst/src", pathvirtualization.ReservedAliasWellFormed},
		{"v1_malformed", "/.__aip_v1__/w_short/src", pathvirtualization.ReservedAliasMalformedTag},
		{"quote_terminated_v2", `{"path":"/.aip1234567"}`, pathvirtualization.ReservedAliasWellFormed},
		{"quote_terminated_bad_v2", `{"path":"/.aip1234567x"}`, pathvirtualization.ReservedAliasMalformedTag},
		{"lt_terminated_v2", "<cwd>/.aip1234567</cwd>", pathvirtualization.ReservedAliasWellFormed},
		{"v1_bare_marker_space", "cd /.__aip_v1__ && ls", pathvirtualization.ReservedAliasMalformedTag},
		{"v1_bare_marker_quote_terminated", `{"dir":"/.__aip_v1__"}`, pathvirtualization.ReservedAliasMalformedTag},
		{"wellformed_wins", "/.aip1/bad and /.aip1234567/good", pathvirtualization.ReservedAliasWellFormed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := pathvirtualization.ScanReservedAliasAny([]byte(tc.raw)); got != tc.want {
				t.Fatalf("ScanReservedAliasAny(%q) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}

// TestVirtualizeTextWindowsMatchingIsByteExactBeyondASCII pins the package's
// ASCII-only folding contract (mapping.go segmentEqual) on the V2 real-root
// matcher: two roots whose names differ only in a UTF-8 continuation byte
// (\u00e9 vs \u00e8 share the lead byte 0xC3) are distinct roots, so the
// other root's text must not virtualize against this one.
func TestVirtualizeTextWindowsMatchingIsByteExactBeyondASCII(t *testing.T) {
	t.Parallel()

	rootEacute := `C:\Users\dev\code\repos\café-project-longname`
	set, m := v2LexSingle(t, rootEacute)

	other := `C:\Users\dev\code\repos\cafè-project-longname\src\main.go`
	text := "open " + other + " end"
	if got, stats := pathvirtualization.VirtualizeText(text, set); got != text || stats.Rewritten != 0 {
		t.Fatalf("distinct UTF-8 root virtualized: got %q stats %+v, want unchanged", got, stats)
	}

	own := `C:\Users\dev\code\repos\café-project-longname\src\main.go`
	if got, stats := pathvirtualization.VirtualizeText("open "+own+" end", set); got != "open "+m.VirtualRoot+`src\main.go end` || stats.Rewritten != 1 {
		t.Fatalf("own UTF-8 root not virtualized: got %q stats %+v", got, stats)
	}
}

// TestExpandTextDriveAliasNotReinterpretedAsPOSIX pins that a volume head is
// one lexical unit: the '/' after a drive colon must not be rescanned as a
// POSIX alias start. Under pass-through the drive alias stays byte-identical
// and counts exactly once; the same holds for mangled extended heads and for
// legacy V1 drive aliases.
func TestExpandTextDriveAliasNotReinterpretedAsPOSIX(t *testing.T) {
	t.Parallel()

	set, m := v2LexSingle(t, v2LexPOSIXRoot)
	v1, _ := pathvirtualization.DeriveMapping(v2LexPOSIXRoot)

	cases := []struct {
		name string
		text string
		want pathvirtualization.ExpandTextOutcome
	}{
		{
			name: "v2_forward_slash_drive",
			text: "D:/.aip" + m.V2Tag + "/file.go",
			want: pathvirtualization.ExpandTextOutcome{Result: pathvirtualization.ExpandResultWorkspaceMismatch, Mismatched: 1},
		},
		{
			name: "v2_mangled_extended_drive",
			text: "//?/D:/.aip" + m.V2Tag + "/file.go",
			want: pathvirtualization.ExpandTextOutcome{Result: pathvirtualization.ExpandResultWorkspaceMismatch, Mismatched: 1},
		},
		{
			name: "v2_malformed_drive",
			text: "D:/.aip1/file.go",
			want: pathvirtualization.ExpandTextOutcome{Result: pathvirtualization.ExpandResultMalformedReservedAlias, Malformed: 1},
		},
		{
			name: "v1_forward_slash_drive",
			text: "D:/.__aip_v1__/w_" + v1.WorkspaceTag + "/file.go",
			want: pathvirtualization.ExpandTextOutcome{Result: pathvirtualization.ExpandResultWorkspaceMismatch, Mismatched: 1},
		},
		{
			name: "v1_malformed_forward_slash_drive",
			text: "D:/.__aip_v1__/w_short/file.go",
			want: pathvirtualization.ExpandTextOutcome{Result: pathvirtualization.ExpandResultMalformedReservedAlias, Malformed: 1},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, outcome := pathvirtualization.ExpandText(tc.text, set, pathvirtualization.EmbeddedAliasPassThrough)
			if got != tc.text || outcome != tc.want {
				t.Fatalf("pass-through = %q %+v, want unchanged %+v", got, outcome, tc.want)
			}
		})
	}

	// The empty set counts the same drive alias exactly once.
	empty, _ := v2MustSet(t)
	text := cases[0].text
	if got, outcome := pathvirtualization.ExpandText(text, empty, pathvirtualization.EmbeddedAliasPassThrough); got != text || outcome.Mismatched != 1 {
		t.Fatalf("empty-set drive alias = %q %+v, want unchanged mismatched=1", got, outcome)
	}

	// A valid alias before the drive alias still expands; the drive alias is
	// left byte-identical and counted once.
	mixed := m.VirtualRoot + "ok.go and " + text
	wantMixed := v2LexPOSIXRoot + "/ok.go and " + text
	if got, outcome := pathvirtualization.ExpandText(mixed, set, pathvirtualization.EmbeddedAliasPassThrough); got != wantMixed || outcome.Expanded != 1 || outcome.Mismatched != 1 {
		t.Fatalf("mixed = %q %+v, want %q", got, outcome, wantMixed)
	}
}

// TestVirtualizeTextDriveQualifiedPOSIXSpellingUnchanged pins the outbound
// half of the same rule: a POSIX root spelled after a drive or extended
// volume head is a path in that volume's flavor, not a POSIX occurrence, so
// virtualizing it with a POSIX alias must not happen.
func TestVirtualizeTextDriveQualifiedPOSIXSpellingUnchanged(t *testing.T) {
	t.Parallel()

	set, _ := v2LexSingle(t, v2LexPOSIXRoot)
	v1, _ := pathvirtualization.DeriveMapping(v2LexPOSIXRoot)

	unchanged := []string{
		"D:" + v2LexPOSIXRoot + "/src/main.go",
		"open D:" + v2LexPOSIXRoot + "/src/main.go end",
		"//?/D:" + v2LexPOSIXRoot + "/src/main.go",
		`\\?\D:` + v2LexPOSIXRoot + "/src/main.go",
		"open D:/.__aip_v1__/w_" + v1.WorkspaceTag + "/file.go end",
	}
	for _, text := range unchanged {
		if got, stats := pathvirtualization.VirtualizeText(text, set); got != text || stats.Eligible != 0 {
			t.Fatalf("VirtualizeText(%q) = %q stats %+v, want unchanged", text, got, stats)
		}
	}

	// The PATH-list colon boundary still rewrites a genuine POSIX occurrence.
	m := set.Mappings()[0]
	pathList := "PATH=/bin:" + v2LexPOSIXRoot + "/file.go"
	if got, stats := pathvirtualization.VirtualizeText(pathList, set); got != "PATH=/bin:"+m.VirtualRoot+"file.go" || stats.Rewritten != 1 {
		t.Fatalf("PATH list = %q stats %+v, want rewritten", got, stats)
	}
}

// TestExpandTextLegacyV1BareAliasInProse pins that a bare legacy V1 alias
// terminated by a text delimiter (not only a separator or end of text)
// expands to the bare real root, exactly like a bare V2 alias.
func TestExpandTextLegacyV1BareAliasInProse(t *testing.T) {
	t.Parallel()

	set, _ := v2LexSingle(t, v2LexPOSIXRoot)
	v1, _ := pathvirtualization.DeriveMapping(v2LexPOSIXRoot)
	bare := v1.VirtualRoot[:len(v1.VirtualRoot)-1]

	cases := []struct{ in, want string }{
		{"cd " + bare + " && ls", "cd " + v2LexPOSIXRoot + " && ls"},
		{"\"" + bare + "\"", "\"" + v2LexPOSIXRoot + "\""},
		{"(" + bare + ")", "(" + v2LexPOSIXRoot + ")"},
	}
	for _, tc := range cases {
		got, outcome := pathvirtualization.ExpandText(tc.in, set, pathvirtualization.EmbeddedAliasReject)
		if got != tc.want || outcome.Refused || outcome.Expanded != 1 {
			t.Fatalf("ExpandText(%q) = %q %+v, want %q", tc.in, got, outcome, tc.want)
		}
	}

	driveSet, _ := v2LexSingle(t, v2LexDriveRoot)
	dv1, _ := pathvirtualization.DeriveMapping(v2LexDriveRoot)
	dBare := dv1.VirtualRoot[:len(dv1.VirtualRoot)-1]
	in := "cd " + dBare + " && ls"
	if got, outcome := pathvirtualization.ExpandText(in, driveSet, pathvirtualization.EmbeddedAliasReject); got != "cd "+v2LexDriveRoot+" && ls" || outcome.Refused {
		t.Fatalf("windows bare V1 = %q %+v", got, outcome)
	}
}

// TestVirtualizeTextNormalizesBareLegacyV1InProse pins outbound normalization
// of a delimiter-terminated bare V1 alias to the bare V2 alias, preserving
// the surrounding prose byte-for-byte.
func TestVirtualizeTextNormalizesBareLegacyV1InProse(t *testing.T) {
	t.Parallel()

	set, m := v2LexSingle(t, v2LexPOSIXRoot)
	v1, _ := pathvirtualization.DeriveMapping(v2LexPOSIXRoot)
	bareV1 := v1.VirtualRoot[:len(v1.VirtualRoot)-1]
	bareV2 := m.VirtualRoot[:len(m.VirtualRoot)-1]

	cases := []struct{ in, want string }{
		{"cd " + bareV1 + " && ls", "cd " + bareV2 + " && ls"},
		{"\"" + bareV1 + "\"", "\"" + bareV2 + "\""},
	}
	for _, tc := range cases {
		got, stats := pathvirtualization.VirtualizeText(tc.in, set)
		if got != tc.want || stats.V1Normalized != 1 || stats.Rewritten != 0 {
			t.Fatalf("VirtualizeText(%q) = %q stats %+v, want %q", tc.in, got, stats, tc.want)
		}
	}

	driveSet, dm := v2LexSingle(t, v2LexDriveRoot)
	dv1, _ := pathvirtualization.DeriveMapping(v2LexDriveRoot)
	in := "cd " + dv1.VirtualRoot[:len(dv1.VirtualRoot)-1] + " && ls"
	want := "cd " + dm.VirtualRoot[:len(dm.VirtualRoot)-1] + " && ls"
	if got, stats := pathvirtualization.VirtualizeText(in, driveSet); got != want || stats.V1Normalized != 1 {
		t.Fatalf("windows bare V1 normalize = %q stats %+v, want %q", got, stats, want)
	}
}

// TestVirtualizeTextNoMatchAllocatesNothing pins the documented zero-
// allocation no-op fast path, including for a root spelled with a long
// trailing-separator run. Serial on purpose: AllocsPerRun reads process-wide
// allocation state, so parallel siblings would be counted as this test's own.
func TestVirtualizeTextNoMatchAllocatesNothing(t *testing.T) {
	set, _ := v2MustSet(t, v2LexPOSIXRoot+strings.Repeat("/", 4096))
	text := strings.Repeat("plain prose without roots ", 64)
	if got := testing.AllocsPerRun(3, func() {
		_, _ = pathvirtualization.VirtualizeText(text, set)
	}); got != 0 {
		t.Fatalf("no-match VirtualizeText allocated %v objects per run, want 0", got)
	}
}

// TestExpandTextShellWordPrefixBoundaries pins that a well-formed alias
// directly after a shell redirection operator or a curl-style `@` prefix
// is still recognized inbound: `>` is a word boundary in shell text just
// like the already-recognized `<`, and `@` directly before a path is the
// `@file` operand spelling. Neither may pass through unexpanded (and,
// under Reject, unrefused) into a tool command.
func TestExpandTextShellWordPrefixBoundaries(t *testing.T) {
	t.Parallel()

	set, m := v2LexSingle(t, v2LexPOSIXRoot)
	cases := []struct{ in, want string }{
		{"cmd >" + m.VirtualRoot + "out.log", "cmd >" + v2LexPOSIXRoot + "/out.log"},
		{"cmd >>" + m.VirtualRoot + "out.log", "cmd >>" + v2LexPOSIXRoot + "/out.log"},
		{"cmd 2>" + m.VirtualRoot + "err.log", "cmd 2>" + v2LexPOSIXRoot + "/err.log"},
		{"curl -d @" + m.VirtualRoot + "payload.bin", "curl -d @" + v2LexPOSIXRoot + "/payload.bin"},
	}
	for _, tc := range cases {
		got, outcome := pathvirtualization.ExpandText(tc.in, set, pathvirtualization.EmbeddedAliasReject)
		if got != tc.want || outcome.Refused || outcome.Expanded != 1 {
			t.Fatalf("ExpandText(%q) = %q %+v, want %q", tc.in, got, outcome, tc.want)
		}
	}

	// A bare alias as a redirection target expands to the bare real root.
	noSlash := strings.TrimSuffix(m.VirtualRoot, "/")
	if got, outcome := pathvirtualization.ExpandText("cmd >"+noSlash, set, pathvirtualization.EmbeddedAliasReject); got != "cmd >"+v2LexPOSIXRoot || outcome.Refused {
		t.Fatalf("bare redirect = %q %+v", got, outcome)
	}
}

// TestVirtualizeTextShellWordPrefixBoundaries pins the outbound half of
// the same boundary rule: a real root directly after a redirection
// operator or `@` prefix virtualizes like any other word-initial root.
func TestVirtualizeTextShellWordPrefixBoundaries(t *testing.T) {
	t.Parallel()

	set, m := v2LexSingle(t, v2LexPOSIXRoot)
	cases := []struct{ in, want string }{
		{"cmd >" + v2LexPOSIXRoot + "/out.log", "cmd >" + m.VirtualRoot + "out.log"},
		{"cmd 2>" + v2LexPOSIXRoot + "/err.log", "cmd 2>" + m.VirtualRoot + "err.log"},
		{"curl -d @" + v2LexPOSIXRoot + "/payload.bin", "curl -d @" + m.VirtualRoot + "payload.bin"},
	}
	for _, tc := range cases {
		got, stats := pathvirtualization.VirtualizeText(tc.in, set)
		if got != tc.want || stats.Rewritten != 1 {
			t.Fatalf("VirtualizeText(%q) = %q %+v, want %q", tc.in, got, stats, tc.want)
		}
	}
}

// TestExpandTextAngleBracketTerminatedBareAliasExpands pins '<' as a right
// delimiter symmetric to '>': a bare alias directly before '<' (an XML
// closing tag or a shell stdin redirection with no intervening space) is a
// complete alias, not a malformed segment that swallowed the '<'.
func TestExpandTextAngleBracketTerminatedBareAliasExpands(t *testing.T) {
	t.Parallel()

	set, m := v2LexSingle(t, v2LexPOSIXRoot)
	bare := strings.TrimSuffix(m.VirtualRoot, "/")
	v1, _ := pathvirtualization.DeriveMapping(v2LexPOSIXRoot)
	bareV1 := strings.TrimSuffix(v1.VirtualRoot, "/")

	cases := []struct{ in, want string }{
		{"<cwd>" + bare + "</cwd>", "<cwd>" + v2LexPOSIXRoot + "</cwd>"},
		{"cmd " + bare + "<in.txt", "cmd " + v2LexPOSIXRoot + "<in.txt"},
		{"<cwd>" + m.VirtualRoot + "file.go</cwd>", "<cwd>" + v2LexPOSIXRoot + "/file.go</cwd>"},
		{"<cwd>" + bareV1 + "</cwd>", "<cwd>" + v2LexPOSIXRoot + "</cwd>"},
	}
	for _, tc := range cases {
		got, outcome := pathvirtualization.ExpandText(tc.in, set, pathvirtualization.EmbeddedAliasReject)
		if got != tc.want || outcome.Refused || outcome.Expanded != 1 {
			t.Fatalf("ExpandText(%q) = %q %+v, want %q expanded=1", tc.in, got, outcome, tc.want)
		}
	}
}

// TestVirtualizeTextAngleBracketTerminatedBareRootRewrites pins the outbound
// half of the '<' right-delimiter rule: a bare real root (or bare legacy V1
// alias) directly before '<' virtualizes like any other bare boundary.
func TestVirtualizeTextAngleBracketTerminatedBareRootRewrites(t *testing.T) {
	t.Parallel()

	set, m := v2LexSingle(t, v2LexPOSIXRoot)
	noSlash := strings.TrimSuffix(m.VirtualRoot, "/")
	v1, _ := pathvirtualization.DeriveMapping(v2LexPOSIXRoot)
	bareV1 := strings.TrimSuffix(v1.VirtualRoot, "/")

	if got, stats := pathvirtualization.VirtualizeText("<cwd>"+v2LexPOSIXRoot+"</cwd>", set); got != "<cwd>"+noSlash+"</cwd>" || stats.Rewritten != 1 {
		t.Fatalf("bare root before '<' = %q %+v, want rewritten", got, stats)
	}
	if got, stats := pathvirtualization.VirtualizeText("cmd "+v2LexPOSIXRoot+"<in.txt", set); got != "cmd "+noSlash+"<in.txt" || stats.Rewritten != 1 {
		t.Fatalf("bare root before stdin '<' = %q %+v, want rewritten", got, stats)
	}
	if got, stats := pathvirtualization.VirtualizeText("<cwd>"+bareV1+"</cwd>", set); got != "<cwd>"+noSlash+"</cwd>" || stats.V1Normalized != 1 {
		t.Fatalf("bare V1 before '<' = %q %+v, want normalized", got, stats)
	}
}

// TestExpandTextBareV1MarkerBeforeDelimiterRefused pins that a truncated
// legacy V1 marker segment terminated by a text delimiter (space, quote,
// '<') is a malformed reserved alias under EmbeddedAliasReject, exactly as
// the EOF- and separator-terminated spellings already are, instead of
// passing through as not-applicable prose.
func TestExpandTextBareV1MarkerBeforeDelimiterRefused(t *testing.T) {
	t.Parallel()

	set, _ := v2LexSingle(t, v2LexPOSIXRoot)
	cases := []string{
		"/.__aip_v1__",
		"/.__aip_v1__/",
		"cd /.__aip_v1__ && ls",
		`{"dir":"/.__aip_v1__"}`,
		`cd C:\.__aip_v1__ && ls`,
		`"/C:/.__aip_v1__"`,
		"<x>/.__aip_v1__<",
		`\\.__aip_v1__ && ls`,
		`\\?\UNC\.__aip_v1__ && ls`,
		`//?/C:/.__aip_v1__"`,
	}
	for _, text := range cases {
		got, outcome := pathvirtualization.ExpandText(text, set, pathvirtualization.EmbeddedAliasReject)
		if got != "" || !outcome.Refused || outcome.Result != pathvirtualization.ExpandResultMalformedReservedAlias || outcome.Malformed != 1 {
			t.Fatalf("reject %q = %q %+v, want refusal malformed=1", text, got, outcome)
		}
		got, outcome = pathvirtualization.ExpandText(text, set, pathvirtualization.EmbeddedAliasPassThrough)
		if got != text || outcome.Refused || outcome.Malformed != 1 {
			t.Fatalf("pass-through %q = %q %+v, want untouched malformed=1", text, got, outcome)
		}
	}
}
