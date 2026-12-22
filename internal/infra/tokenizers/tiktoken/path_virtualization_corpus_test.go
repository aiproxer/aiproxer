package tiktoken

import (
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"

	tiktokenlib "github.com/tiktoken-go/tokenizer"
)

// pathVirtCorpusEncodingList names the local tiktoken encodings certified by
// this corpus test. Feature packages under internal/plugins/features/
// pathvirtualization cannot import github.com/tiktoken-go/tokenizer (guarded
// by internal/archtest/import_boundaries_test.go), so token-margin validation
// lives here. Slice 2a can cross-check directly against pathvirtualization.
var pathVirtCorpusEncodings = []string{"o200k_base", "cl100k_base"}

const (
	pathVirtV1Domain      = "aip:path-virtualization:v1"
	pathVirtV2Domain      = "aip:path-virtualization:v2"
	pathVirtV2TagModulus  = 10_000_000
	pathVirtV2CharMargin  = 18
	pathVirtV1TagBytes    = 12
	pathVirtV1Marker      = ".__aip_v1__"
	pathVirtV2AliasPrefix = ".aip"
)

var pathVirtV1Base32 = base32.StdEncoding.WithPadding(base32.NoPadding)

type pathVirtFlavor uint8

const (
	pathVirtPOSIX pathVirtFlavor = iota + 1
	pathVirtWinDrive
	pathVirtWinUNC
	pathVirtWinExtDrive
	pathVirtWinExtUNC
)

func (f pathVirtFlavor) String() string {
	switch f {
	case pathVirtPOSIX:
		return "posix"
	case pathVirtWinDrive:
		return "windows_drive"
	case pathVirtWinUNC:
		return "windows_unc"
	case pathVirtWinExtDrive:
		return "windows_extended_drive"
	case pathVirtWinExtUNC:
		return "windows_extended_unc"
	default:
		return "unknown"
	}
}

// pathVirtNormalizeWindowsIdentity mirrors production
// normalizeWindowsIdentity: `/` maps to `\` and ASCII letters fold to lower
// case; every other byte (including non-ASCII) is unchanged.
func pathVirtNormalizeWindowsIdentity(s string) string {
	out := make([]byte, len(s))
	for i := range len(s) {
		c := s[i]
		if c == '/' {
			c = '\\'
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		out[i] = c
	}
	return string(out)
}

func pathVirtCanonicalIdentity(flavor pathVirtFlavor, root string) string {
	if flavor == pathVirtPOSIX {
		trimmed := strings.TrimRight(root, "/")
		if trimmed == "" {
			return "/"
		}
		return trimmed
	}
	norm := pathVirtNormalizeWindowsIdentity(root)
	volLen := 0
	switch flavor {
	case pathVirtWinDrive:
		volLen = 3 // C:\
	case pathVirtWinExtDrive:
		volLen = 7 // \\?\C:\
	case pathVirtWinUNC:
		// \\server\share
		rest := norm[2:]
		s1 := strings.IndexByte(rest, '\\')
		s2 := strings.IndexByte(rest[s1+1:], '\\')
		if s2 < 0 {
			volLen = len(norm)
		} else {
			volLen = 2 + s1 + 1 + s2
		}
	case pathVirtWinExtUNC:
		// \\?\UNC\server\share
		rest := norm[8:]
		s1 := strings.IndexByte(rest, '\\')
		s2 := strings.IndexByte(rest[s1+1:], '\\')
		if s2 < 0 {
			volLen = len(norm)
		} else {
			volLen = 8 + s1 + 1 + s2
		}
	}
	for volLen < len(norm) && norm[len(norm)-1] == '\\' {
		norm = norm[:len(norm)-1]
	}
	return norm
}

func pathVirtV1Alias(flavor pathVirtFlavor, root string) string {
	id := pathVirtCanonicalIdentity(flavor, root)
	digest := sha256.Sum256([]byte(pathVirtV1Domain + "\x00" + strconv.Itoa(int(flavor)) + "\x00" + id))
	tag := "w_" + strings.ToLower(pathVirtV1Base32.EncodeToString(digest[:pathVirtV1TagBytes]))
	return pathVirtWrapAlias(flavor, root, pathVirtV1Marker, tag)
}

func pathVirtV2Alias(flavor pathVirtFlavor, root string) string {
	id := pathVirtCanonicalIdentity(flavor, root)
	digest := sha256.Sum256([]byte(pathVirtV2Domain + "\x00" + strconv.Itoa(int(flavor)) + "\x00" + id))
	tag := fmt.Sprintf("%s%07d", pathVirtV2AliasPrefix, binary.BigEndian.Uint64(digest[:8])%pathVirtV2TagModulus)
	return pathVirtWrapAlias(flavor, root, tag, "")
}

func pathVirtWrapAlias(flavor pathVirtFlavor, root, seg1, seg2 string) string {
	join := func(sep string) string {
		if seg2 == "" {
			return seg1 + sep
		}
		return seg1 + sep + seg2 + sep
	}
	switch flavor {
	case pathVirtPOSIX:
		return "/" + join("/")
	case pathVirtWinDrive:
		return strings.ToUpper(root[:1]) + `:\` + join(`\`)
	case pathVirtWinUNC:
		return `\\` + join(`\`)
	case pathVirtWinExtDrive:
		return `\\?\` + strings.ToUpper(root[4:5]) + `:\` + join(`\`)
	case pathVirtWinExtUNC:
		return `\\?\UNC\` + join(`\`)
	default:
		panic("unsupported flavor")
	}
}

func loadCorpusCodecs(t *testing.T) map[string]tiktokenlib.Codec {
	t.Helper()
	codecs := make(map[string]tiktokenlib.Codec, len(pathVirtCorpusEncodings))
	for _, enc := range pathVirtCorpusEncodings {
		c, err := tiktokenlib.Get(tiktokenlib.Encoding(enc))
		if err != nil {
			t.Fatalf("load tokenizer %s: %v", enc, err)
		}
		codecs[enc] = c
	}
	return codecs
}

func mustCount(t *testing.T, c tiktokenlib.Codec, s string) int {
	t.Helper()
	n, err := c.Count(s)
	if err != nil {
		t.Fatalf("count tokens: %v", err)
	}
	return n
}

// TestPathVirtualizationGoldenAliases pins the V1 and V2 derivations with one
// golden alias per flavor. The V1 goldens must match the production
// workspaceTag/virtualRoot derivation; the V2 goldens lock the decimal
// flavorID encoding and canonical identity so a Slice 2a implementation
// cannot silently diverge from this corpus.
func TestPathVirtualizationGoldenAliases(t *testing.T) {
	for _, tc := range []struct {
		flavor pathVirtFlavor
		root   string
		wantV1 string
		wantV2 string
	}{
		{pathVirtPOSIX, "/home/developer/work/repos/go-llm-interactive-proxy", "/.__aip_v1__/w_snoytj2saztg4twtlhna/", "/.aip3900799/"},
		{pathVirtWinDrive, `C:\Users\example\source\repos\go-llm-interactive-proxy`, `C:\.__aip_v1__\w_eap4k3ebazso4wzq3vsa\`, `C:\.aip0623406\`},
		{pathVirtWinUNC, `\\fileserver\team\source\repos\go-llm-interactive-proxy`, `\\.__aip_v1__\w_lqdyvmc436t3q7g4qtga\`, `\\.aip8926955\`},
		{pathVirtWinExtDrive, `\\?\C:\Users\example\source\repos\go-llm-interactive-proxy`, `\\?\C:\.__aip_v1__\w_u6axox4pje6hwdh67uxa\`, `\\?\C:\.aip0926080\`},
		{pathVirtWinExtUNC, `\\?\UNC\fileserver\team\source\repos\go-llm-interactive-proxy`, `\\?\UNC\.__aip_v1__\w_k57h5i7npbtuz4yfzceq\`, `\\?\UNC\.aip5367718\`},
	} {
		if got := pathVirtV1Alias(tc.flavor, tc.root); got != tc.wantV1 {
			t.Errorf("[%s] V1 alias for %q = %q, want golden %q", tc.flavor, tc.root, got, tc.wantV1)
		}
		if got := pathVirtV2Alias(tc.flavor, tc.root); got != tc.wantV2 {
			t.Errorf("[%s] V2 alias for %q = %q, want golden %q", tc.flavor, tc.root, got, tc.wantV2)
		}
	}
	// Canonical identity ignores trailing separators and Windows ASCII case.
	if got, want := pathVirtV2Alias(pathVirtPOSIX, "/home/developer/work/repos/go-llm-interactive-proxy/"), "/.aip3900799/"; got != want {
		t.Errorf("POSIX trailing-separator alias = %q, want %q", got, want)
	}
	if got, want := pathVirtV2Alias(pathVirtWinDrive, `c:\users\example\source\repos\go-llm-interactive-proxy\`), `C:\.aip0623406\`; got != want {
		t.Errorf("Windows case/trailing-separator alias = %q, want %q", got, want)
	}
}

func TestPathVirtualizationV2AliasTokenization(t *testing.T) {
	codecs := loadCorpusCodecs(t)
	flavorSamples := []struct {
		flavor pathVirtFlavor
		alias  string
		want   int
	}{
		{pathVirtPOSIX, "/.aip1234567/", 7},
		{pathVirtWinDrive, `C:\.aip1234567\`, 9},
		{pathVirtWinUNC, `\\.aip1234567\`, 7},
		{pathVirtWinExtDrive, `\\?\C:\.aip1234567\`, 11},
		{pathVirtWinExtUNC, `\\?\UNC\.aip1234567\`, 10},
	}
	for _, enc := range pathVirtCorpusEncodings {
		c := codecs[enc]
		for _, tc := range flavorSamples {
			got := mustCount(t, c, tc.alias)
			if got != tc.want {
				t.Errorf("[%s] %s alias %q = %d tokens, want %d", enc, tc.flavor, tc.alias, got, tc.want)
			}
		}
	}

	// Verify zero variance across the same 256 deterministic 7-digit tags in
	// context for every encoding.
	rng := rand.New(rand.NewPCG(3407, 1))
	tags := make([]string, 256)
	for i := range tags {
		tags[i] = fmt.Sprintf("/.aip%07d/", rng.IntN(pathVirtV2TagModulus))
	}
	for _, enc := range pathVirtCorpusEncodings {
		c := codecs[enc]
		minTok, maxTok := 1<<30, 0
		for _, tag := range tags {
			n := mustCount(t, c, `{"path":"`+tag+`branches/main/AGENTS.md"}`)
			if n < minTok {
				minTok = n
			}
			if n > maxTok {
				maxTok = n
			}
		}
		if minTok != maxTok {
			t.Errorf("[%s] 7-digit tag token variance observed: range %d..%d", enc, minTok, maxTok)
		}
		t.Logf("[%s] 256 sampled 7-digit tags in-context: exact %d tokens (variance 0)", enc, minTok)
	}

	// Record 5..9 digit comparison for owner visibility.
	for _, digits := range []int{5, 6, 7, 8, 9} {
		sample := "/.aip" + strings.Repeat("5", digits) + "/"
		_, toks, err := codecs["o200k_base"].Encode(sample)
		if err != nil {
			t.Fatalf("encode %q: %v", sample, err)
		}
		t.Logf(".aip+%ddig: o200k=%d cl100k=%d tokens=%q",
			digits,
			mustCount(t, codecs["o200k_base"], sample),
			mustCount(t, codecs["cl100k_base"], sample),
			strings.Join(toks, "|"))
	}
}

func TestPathVirtualizationCorpusV1VsV2AndMarginGate(t *testing.T) {
	codecs := loadCorpusCodecs(t)
	type corpusEntry struct {
		name   string
		flavor pathVirtFlavor
		root   string
		sep    string
		suffix string
		// dictBoundary marks adversarial roots composed of common English words
		// right at len(alias) + MinV2CharMargin to stress-test the char gate.
		dictBoundary bool
	}

	corpus := []corpusEntry{
		{name: "posix_short_12", flavor: pathVirtPOSIX, root: "/home/u/proj", sep: "/", suffix: "/pkg/main.go"},
		{name: "posix_med_24", flavor: pathVirtPOSIX, root: "/home/dev/app/my-project", sep: "/", suffix: "/pkg/main.go"},
		{name: "posix_31_repo", flavor: pathVirtPOSIX, root: "/Users/example/src/my-cool-repo", sep: "/", suffix: "/pkg/main.go"},
		{name: "posix_lab_51", flavor: pathVirtPOSIX, root: "/home/developer/work/repos/go-llm-interactive-proxy", sep: "/", suffix: "/branches/main/AGENTS.md"},
		{name: "posix_worktree_78", flavor: pathVirtPOSIX, root: "/home/developer/work/repos/go-llm-interactive-proxy/worktrees/fix/pathvirt-fix", sep: "/", suffix: "/internal/core/runtime/executor.go"},
		{name: "posix_ci_deep_115", flavor: pathVirtPOSIX, root: "/home/dev/build-agent/workspaces/aiproxer-example-project/monorepo/services/interactive-proxy/.worktrees/feat-12345", sep: "/", suffix: "/pkg/main.go"},
		{name: "win_short_8", flavor: pathVirtWinDrive, root: `C:\dev\p`, sep: `\`, suffix: `\src\main.go`},
		{name: "win_lab_54", flavor: pathVirtWinDrive, root: `C:\Users\example\source\repos\go-llm-interactive-proxy`, sep: `\`, suffix: `\branches\main\AGENTS.md`},
		{name: "unc_lab_55", flavor: pathVirtWinUNC, root: `\\fileserver\team\source\repos\go-llm-interactive-proxy`, sep: `\`, suffix: `\branches\main\AGENTS.md`},
		{name: "ext_drive_58", flavor: pathVirtWinExtDrive, root: `\\?\C:\Users\example\source\repos\go-llm-interactive-proxy`, sep: `\`, suffix: `\branches\main\AGENTS.md`},
		{name: "ext_unc_61", flavor: pathVirtWinExtUNC, root: `\\?\UNC\fileserver\team\source\repos\go-llm-interactive-proxy`, sep: `\`, suffix: `\branches\main\AGENTS.md`},

		// Adversarial dictionary-word roots at and above len(alias) + 18:
		{name: "dict_posix_31", flavor: pathVirtPOSIX, root: "/home/user/codes/projects/sample", sep: "/", suffix: "/main.go", dictBoundary: true},
		{name: "dict_posix_31_b", flavor: pathVirtPOSIX, root: "/opt/work/app/service/code/main", sep: "/", suffix: "/main.go", dictBoundary: true},
		{name: "dict_posix_31_c", flavor: pathVirtPOSIX, root: "/home/admin/Documents/work/code", sep: "/", suffix: "/main.go", dictBoundary: true},
		{name: "dict_posix_34", flavor: pathVirtPOSIX, root: "/home/user/workspace/project/app/1", sep: "/", suffix: "/main.go", dictBoundary: true},
		{name: "dict_posix_38", flavor: pathVirtPOSIX, root: "/home/users/documents/projects/service", sep: "/", suffix: "/main.go", dictBoundary: true},
		{name: "dict_posix_42", flavor: pathVirtPOSIX, root: "/home/developer/documents/projects/service", sep: "/", suffix: "/main.go", dictBoundary: true},
		{name: "dict_posix_47", flavor: pathVirtPOSIX, root: "/Users/developer/Documents/engineering/platform", sep: "/", suffix: "/main.go", dictBoundary: true},
		{name: "dict_win_33", flavor: pathVirtWinDrive, root: `C:\Users\admin\source\repos\codes`, sep: `\`, suffix: `\main.go`, dictBoundary: true},
		{name: "dict_unc_32", flavor: pathVirtWinUNC, root: `\\server\share\home\user\project`, sep: `\`, suffix: `\main.go`, dictBoundary: true},
		{name: "dict_ext_drive_37", flavor: pathVirtWinExtDrive, root: `\\?\C:\Users\admin\source\repos\codes`, sep: `\`, suffix: `\main.go`, dictBoundary: true},
		{name: "dict_ext_unc_38", flavor: pathVirtWinExtUNC, root: `\\?\UNC\server\share\home\user\project`, sep: `\`, suffix: `\main.go`, dictBoundary: true},
	}

	var nonPositiveAtMargin []string
	for _, tc := range corpus {
		v1 := pathVirtV1Alias(tc.flavor, tc.root)
		v2 := pathVirtV2Alias(tc.flavor, tc.root)
		engages := len(tc.root) >= len(v2)+pathVirtV2CharMargin

		realPath := tc.root + tc.suffix
		v1Path := v1[:len(v1)-1] + tc.suffix
		v2Path := v2[:len(v2)-1] + tc.suffix
		realCtx := `{"path":"` + realPath + `"}`
		v1Ctx := `{"path":"` + v1Path + `"}`
		v2Ctx := `{"path":"` + v2Path + `"}`
		realBash := `{"command":"cd ` + tc.root + ` && rg foo ` + realPath + `"}`
		v2Bash := `{"command":"cd ` + v2[:len(v2)-1] + ` && rg foo ` + v2Path + `"}`

		row := fmt.Sprintf("%-20s len=%3d aliasLen=%2d engage=%-5v |", tc.name, len(tc.root), len(v2), engages)
		for _, enc := range pathVirtCorpusEncodings {
			c := codecs[enc]
			rCtx := mustCount(t, c, realCtx)
			s1 := rCtx - mustCount(t, c, v1Ctx)
			s2 := rCtx - mustCount(t, c, v2Ctx)
			sBash := mustCount(t, c, realBash) - mustCount(t, c, v2Bash)
			row += fmt.Sprintf(" %s v1=%+3d v2=%+3d bash2=%+3d |", enc, s1, s2, sBash)

			if tc.name == "posix_lab_51" && s1 >= 0 {
				t.Errorf("[%s] expected V1 to be token-negative on posix_lab_51, got %+d", enc, s1)
			}
			if engages && s2 <= 0 {
				msg := fmt.Sprintf("%s [%s] len=%d aliasLen=%d margin=%d v2PathSav=%+d bash2Sav=%+d",
					tc.name, enc, len(tc.root), len(v2), len(tc.root)-len(v2), s2, sBash)
				nonPositiveAtMargin = append(nonPositiveAtMargin, msg)
				if !tc.dictBoundary {
					t.Errorf("engaged non-adversarial root was not token-positive: %s", msg)
				}
			}
			if engages && s2 <= s1 {
				t.Errorf("%s [%s]: V2 (%+d) must beat V1 (%+d)", tc.name, enc, s2, s1)
			}
		}
		t.Log(row)
	}
	for _, note := range nonPositiveAtMargin {
		t.Logf("MARGIN_FINDING: %s", note)
	}
}
