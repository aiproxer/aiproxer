package archtest

import (
	"go/ast"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// refEmulatorBoundaryCase parameterizes the shared reference-emulator
// independence walk: the reference backend and reference client emulators
// must exist with non-test source, depend only on stdlib plus
// gorilla/websocket in non-test code, never import production OpenResponses
// codec/adapters or each other's wire types, never appear in production
// dependency graphs, and be registered in the permanent deny-list.
type refEmulatorBoundaryCase struct {
	tree             string
	forbiddenTargets []string
	// testExemptTarget, when non-empty, is not flagged in *_test.go files
	// (the direct wire suite legitimately imports it there).
	testExemptTarget string
	// allowedTestImport, when non-nil, permits extra imports in *_test.go.
	allowedTestImport   func(imp string) bool
	productionTarget    string
	productionMsg       string
	requiredRuleTargets []string
	matcherImports      []string
}

var refBackendEmulatorCase = refEmulatorBoundaryCase{
	tree: "internal/refbackend/openresponses",
	forbiddenTargets: []string{
		"/internal/plugins/protocols/openresponses",
		"/internal/plugins/frontends/openresponses",
		"/internal/plugins/backends/openresponsescompat",
		"/internal/refclient",
		"/internal/testkit/conformance",
		"/internal/testkit/openresponses",
	},
	testExemptTarget:  "/internal/refclient",
	allowedTestImport: refbackendAllowedTestImport,
	productionTarget:  "/internal/refbackend/openresponses",
	productionMsg:     "production imports reference backend emulator",
	requiredRuleTargets: []string{
		"/internal/plugins/protocols/openresponses",
		"/internal/plugins/frontends/openresponses",
		"/internal/plugins/backends/openresponsescompat",
		"/internal/refclient",
		"/internal/testkit/conformance",
	},
	matcherImports: []string{
		"github.com/aiproxer/aiproxer/internal/plugins/protocols/openresponses",
		"github.com/aiproxer/aiproxer/internal/plugins/frontends/openresponses/codec",
		"github.com/aiproxer/aiproxer/internal/plugins/backends/openresponsescompat/client",
		"github.com/aiproxer/aiproxer/internal/refclient/openresponses",
		"github.com/aiproxer/aiproxer/internal/testkit/conformance/matrix",
	},
}

var refClientEmulatorCase = refEmulatorBoundaryCase{
	tree: "internal/refclient/openresponses",
	forbiddenTargets: []string{
		"/internal/plugins/protocols/openresponses",
		"/internal/plugins/frontends/openresponses",
		"/internal/plugins/backends/openresponsescompat",
		"/internal/refbackend",
		"/internal/testkit/conformance",
		"/internal/testkit/openresponses",
	},
	productionTarget: "/internal/refclient/openresponses",
	productionMsg:    "production imports reference client emulator",
	requiredRuleTargets: []string{
		"/internal/plugins/protocols/openresponses",
		"/internal/plugins/frontends/openresponses",
		"/internal/plugins/backends/openresponsescompat",
		"/internal/refbackend",
		"/internal/testkit/conformance",
	},
	matcherImports: []string{
		"github.com/aiproxer/aiproxer/internal/plugins/protocols/openresponses",
		"github.com/aiproxer/aiproxer/internal/plugins/frontends/openresponses/codec",
		"github.com/aiproxer/aiproxer/internal/plugins/backends/openresponsescompat/client",
		"github.com/aiproxer/aiproxer/internal/refbackend/openresponses",
		"github.com/aiproxer/aiproxer/internal/testkit/conformance/matrix",
	},
}

// refbackendAllowedTestImports are the extra dependencies permitted only in
// *_test.go files (the direct wire suite and leak verification).
func refbackendAllowedTestImport(imp string) bool {
	return imp == "github.com/aiproxer/aiproxer/internal/refclient/openresponses" ||
		imp == "go.uber.org/goleak"
}

// TestOpenResponsesRefBackendBoundary is the Task 8.2 architecture gate. It proves
// the independent reference backend emulator exists with non-test source, depends
// only on stdlib plus gorilla/websocket in non-test code, never imports production
// OpenResponses codec/adapters or reference-client/testkit wire types, never
// appears in production dependency graphs, and the permanent deny-list registers
// the independence edges.
func TestOpenResponsesRefBackendBoundary(t *testing.T) {
	t.Parallel()
	checkRefEmulatorBoundary(t, refBackendEmulatorCase)
}

// TestOpenResponsesRefBackendBoundary_Matcher flags representative illegal imports.
func TestOpenResponsesRefBackendBoundary_Matcher(t *testing.T) {
	t.Parallel()
	checkRefEmulatorMatcher(t, refBackendEmulatorCase)
}

// TestOpenResponsesRefClientBoundary is the Task 8.1 architecture gate. It proves
// the independent reference client emulator exists, depends only on stdlib plus
// gorilla/websocket, never imports production OpenResponses codec/adapters or other
// emulator/matrix packages, and never appears in production dependency graphs.
func TestOpenResponsesRefClientBoundary(t *testing.T) {
	t.Parallel()
	checkRefEmulatorBoundary(t, refClientEmulatorCase)
}

// TestOpenResponsesRefClientBoundary_Matcher flags representative illegal imports.
func TestOpenResponsesRefClientBoundary_Matcher(t *testing.T) {
	t.Parallel()
	checkRefEmulatorMatcher(t, refClientEmulatorCase)
}

func checkRefEmulatorBoundary(t *testing.T, tc refEmulatorBoundaryCase) {
	t.Helper()
	root := repoRoot(t)
	dir := filepath.Join(root, filepath.FromSlash(tc.tree))
	label := strings.TrimPrefix(tc.tree, "internal/")

	// 1. The package must exist with non-test Go source (never empty).
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("%s package missing: %v", label, err)
	}
	nonTestCount := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if strings.HasSuffix(e.Name(), ".go") && !strings.HasSuffix(e.Name(), "_test.go") {
			nonTestCount++
		}
	}
	if nonTestCount == 0 {
		t.Fatalf("%s has no non-test Go files", label)
	}

	// 2. Non-test files: only stdlib + gorilla/websocket; no forbidden targets.
	//    Test files may additionally use per-case allowances, but still never
	//    production codec/adapters or matrix wire packages.
	if err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			t.Errorf("walk %s: %v", path, err)
			return nil
		}
		if info.IsDir() {
			if info.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		isTest := strings.HasSuffix(path, "_test.go")
		src, err := os.ReadFile(path)
		if err != nil {
			t.Errorf("read %s: %v", path, err)
			return nil
		}
		_, f, err := ParseGoSource(path, src)
		if err != nil {
			t.Errorf("parse %s: %v", path, err)
			return nil
		}
		for _, imp := range importsOf(f) {
			for _, forb := range tc.forbiddenTargets {
				if isTest && tc.testExemptTarget != "" && forb == tc.testExemptTarget {
					continue
				}
				if matchImportTarget(imp, forb) {
					t.Errorf("%s imports forbidden target %s (%s)", SlashPath(relOf(root, path)), imp, forb)
				}
			}
			allowed := isStdlibImport(imp) || imp == "github.com/gorilla/websocket"
			if isTest && tc.allowedTestImport != nil {
				allowed = allowed || tc.allowedTestImport(imp)
			}
			if !allowed {
				t.Errorf("%s imports disallowed dependency %q", SlashPath(relOf(root, path)), imp)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("walk %s: %v", dir, err)
	}

	// 3. Production must never import the reference emulator.
	findings, err := ScanForbiddenImports(root)
	if err != nil {
		t.Fatalf("ScanForbiddenImports: %v", err)
	}
	for _, f := range findings {
		if matchImportTarget(f.Detail, tc.productionTarget) {
			t.Errorf("%s: %s", tc.productionMsg, f.String())
		}
	}

	// 4. The permanent deny-list must register the independence edges.
	for _, target := range tc.requiredRuleTargets {
		found := false
		for _, rule := range ForbiddenImports {
			if rule.SourcePattern == tc.tree && rule.TargetPattern == target {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("ForbiddenImports missing rule source %q target %q", tc.tree, target)
		}
	}
}

func checkRefEmulatorMatcher(t *testing.T, tc refEmulatorBoundaryCase) {
	t.Helper()
	for _, imp := range tc.matcherImports {
		matched := false
		for _, rule := range ForbiddenImports {
			if rule.SourcePattern == tc.tree && matchImportTarget(imp, rule.TargetPattern) {
				matched = true
				break
			}
		}
		if !matched {
			t.Errorf("matcher failed to flag illegal import %q for %s", imp, tc.tree)
		}
	}
}

func importsOf(f *ast.File) []string {
	var out []string
	for _, imp := range f.Imports {
		if imp.Path == nil {
			continue
		}
		out = append(out, strings.Trim(imp.Path.Value, `"`))
	}
	return out
}

func relOf(root, path string) string {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return path
	}
	return filepath.ToSlash(rel)
}

func isStdlibImport(imp string) bool {
	first, _, _ := strings.Cut(imp, "/")
	return !strings.Contains(first, ".")
}
