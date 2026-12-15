package acceptance_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/testkit/acceptance"
	"github.com/aiproxer/aiproxer/internal/testkit/opensource"
	"github.com/aiproxer/aiproxer/internal/testkit/productsmoke"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	root := filepath.Join(".", "..", "..", "..")
	abs, err := filepath.Abs(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(abs, "Makefile")); err != nil {
		t.Fatalf("repo root %s has no Makefile: %v", abs, err)
	}
	return abs
}

// tier1JourneyBudget is the tier-1 journey budget. Raising it is an
// explicit, reviewable decision made in the same commit that registers the
// journey in acceptance.Required, which already forces the new journey's ID
// and protected claim into the diff.
const tier1JourneyBudget = 12

// TestAcceptance_TierRegistry_MatchesJourneyTestFunctions proves the tier-1
// registry and the behavior-named journey test functions cannot drift: every
// TestAcceptance_<Workflow>_<Scenario>_<Outcome> function is registered, and
// every registered journey exists.
func TestAcceptance_TierRegistry_MatchesJourneyTestFunctions(t *testing.T) {
	registered := map[string]bool{}
	for _, journey := range acceptance.Required {
		if registered[journey.ID] {
			t.Fatalf("duplicate Required journey %q", journey.ID)
		}
		registered[journey.ID] = true
		if journey.Protects == "" {
			t.Fatalf("Required journey %q names no protected behavior", journey.ID)
		}
	}

	namePattern := regexp.MustCompile(`^TestAcceptance(_[A-Z][A-Za-z0-9]*)+$`)
	funcPattern := regexp.MustCompile(`(?m)^func (TestAcceptance_[A-Za-z0-9_]+)\(t \*testing\.T\)`)
	files, err := filepath.Glob("*_test.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("glob acceptance tests: %d files: %v", len(files), err)
	}
	found := map[string]bool{}
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, match := range funcPattern.FindAllSubmatch(raw, -1) {
			name := string(match[1])
			found[name] = true
			if !namePattern.MatchString(name) || len(strings.Split(name, "_")) < 3 {
				t.Fatalf("%s: test name %q does not follow TestAcceptance_<Workflow>_<Scenario>_<ExpectedOutcome>", file, name)
			}
		}
	}
	for name := range found {
		if !registered[name] {
			t.Fatalf("journey test %q exists but is not in Required; register it or rename it out of the tier", name)
		}
	}
	for name := range registered {
		if !found[name] {
			t.Fatalf("Required journey %q has no matching test function", name)
		}
	}
	// The curated set stays small. The cap is a slow-moving budget: each added
	// journey must prove a claim no cheaper layer observes, and a change that
	// needs another slot states its justification instead of drifting past a
	// silent ceiling.
	if len(acceptance.Required) > tier1JourneyBudget {
		t.Fatalf("tier 1 grew to %d journeys, past its %d-journey budget; the curated set stays small — move micro-regressions to their owning packages or justify the new slot here",
			len(acceptance.Required), tier1JourneyBudget)
	}
}

// TestAcceptance_BlackBoxTier_DeclaresBinaryAcceptanceTargets proves tier 2
// stays wired: the Makefile declares the black-box binary acceptance targets
// and the productsmoke required-journey registry is present and well formed.
func TestAcceptance_BlackBoxTier_DeclaresBinaryAcceptanceTargets(t *testing.T) {
	root := repoRoot(t)
	if opensource.IsDevelopmentTree(root) {
		makefile, err := os.ReadFile(filepath.Join(root, "Makefile"))
		if err != nil {
			t.Fatal(err)
		}
		for _, target := range []string{"\nverify-product:", "\ntest-stock-sdk-matrix:"} {
			if !strings.Contains(string(makefile), target) {
				t.Fatalf("Makefile does not declare the tier-2 target %q", strings.TrimSpace(target))
			}
		}
	}
	if len(productsmoke.Required) == 0 {
		t.Fatal("tier-2 productsmoke Required registry is empty")
	}
	seen := map[string]bool{}
	for _, journey := range productsmoke.Required {
		if !strings.HasPrefix(journey.ID, "TestProduct_") {
			t.Fatalf("tier-2 journey %q does not follow the TestProduct_ naming", journey.ID)
		}
		if seen[journey.ID] {
			t.Fatalf("duplicate tier-2 journey %q", journey.ID)
		}
		seen[journey.ID] = true
	}
}

// canonicalHotPaths are the packages the canonical benchmark set must always
// cover: stream framing, admission, JSON codec, routing, frontend encoders,
// and the reasoning/secretguard scanners. Projection
// (internal/core/conversationprojection) joins this list only when its
// reassert benchmark fixtures pass again; until then securesession carries
// the admission representative.
var canonicalHotPaths = []string{
	"./internal/core/stream/...",
	"./internal/core/securesession/...",
	"./pkg/jsoncodec/...",
	"./internal/core/routing/...",
	"./internal/plugins/frontends/openailegacy/...",
	"./internal/plugins/frontends/frontendpipe/...",
	"./internal/plugins/features/secretguard/...",
	"./internal/plugins/features/reasoningpreservation/...",
}

func benchPackages(t *testing.T, makefile string) []string {
	t.Helper()
	var block []string
	inBlock := false
	for line := range strings.SplitSeq(makefile, "\n") {
		if strings.HasPrefix(line, "BENCH_PACKAGES") {
			inBlock = true
		}
		if inBlock {
			block = append(block, strings.TrimSuffix(line, "\\"))
			if !strings.HasSuffix(line, "\\") {
				break
			}
		}
	}
	if len(block) == 0 {
		t.Fatal("Makefile declares no BENCH_PACKAGES block")
	}
	// Drop the "BENCH_PACKAGES ?=" assignment prefix from the first line.
	_, after, _ := strings.Cut(block[0], "=")
	block[0] = after
	return strings.Fields(strings.Join(block, " "))
}

// TestAcceptance_CanonicalBenchmarks_CoverDeclaredHotPaths proves make bench
// and the default make bench-compare share the one canonical BENCH_PACKAGES
// set, every listed package really carries benchmarks, and the declared hot
// paths stay in the set.
func TestAcceptance_CanonicalBenchmarks_CoverDeclaredHotPaths(t *testing.T) {
	root := repoRoot(t)
	if !opensource.IsDevelopmentTree(root) {
		t.Skip("canonical benchmark make targets are excluded from the distribution")
	}
	raw, err := os.ReadFile(filepath.Join(root, "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	makefile := string(raw)
	if !strings.Contains(makefile, "-run=Benchmark $(BENCH_PACKAGES)") {
		t.Fatal("make bench does not run the canonical BENCH_PACKAGES set")
	}
	if !strings.Contains(makefile, "$(strip $(PKGS)),$(PKGS),$(BENCH_PACKAGES)") {
		t.Fatal("make bench-compare does not default its packages to BENCH_PACKAGES")
	}

	packages := benchPackages(t, makefile)
	seen := map[string]bool{}
	for _, pkg := range packages {
		if seen[pkg] {
			t.Fatalf("BENCH_PACKAGES lists %q twice", pkg)
		}
		seen[pkg] = true
		dir := strings.TrimSuffix(strings.TrimPrefix(pkg, "./"), "/...")
		info, err := os.Stat(filepath.Join(root, dir))
		if err != nil || !info.IsDir() {
			t.Fatalf("BENCH_PACKAGES entry %q: directory %s missing: %v", pkg, dir, err)
		}
		if !hasBenchmark(filepath.Join(root, dir)) {
			t.Fatalf("BENCH_PACKAGES entry %q carries no Benchmark functions", pkg)
		}
	}
	for _, hot := range canonicalHotPaths {
		if !seen[hot] {
			t.Fatalf("canonical hot path %q dropped out of BENCH_PACKAGES", hot)
		}
	}
}

func hasBenchmark(dir string) bool {
	found := false
	_ = filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, "_test.go") {
			return err
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if strings.Contains(string(raw), "\nfunc Benchmark") || strings.HasPrefix(string(raw), "func Benchmark") {
			found = true
		}
		return nil
	})
	return found
}
