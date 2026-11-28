//go:build precommit

package qa

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The runtime's pre-acceptance gate is production code with a no-op default; the
// installer that lets a composed test in another package reach it is
// integration-only. This guard keeps that boundary from silently widening: the
// installer must not exist in a production build's compiled symbols, and must
// exist in an integration build. Without it, a build-tag mistake would ship a
// test seam into the production binary.
const (
	preAcceptanceInstallerSymbol = "InstallPreAcceptanceGateForIntegration"
	preAcceptanceGateTypeSymbol  = "PreAcceptanceGateForIntegration"
	runtimePackagePath           = "./internal/core/runtime"
)

// TestBFPA1InstallerAbsentFromProductionBuild compares the compiled symbol tables
// of the runtime package built two ways. Symbols are read from the built package
// archive, so the result reflects exactly what a production link would contain
// rather than how the source happens to be organized.
func TestBFPA1InstallerAbsentFromProductionBuild(t *testing.T) {
	t.Parallel()

	rootDir, err := projectRoot()
	if err != nil {
		t.Fatalf("project root: %v", err)
	}

	prodSymbols := buildAndListSymbols(t, rootDir, nil)
	if strings.Contains(prodSymbols, preAcceptanceInstallerSymbol) {
		t.Errorf("production build contains %s; the pre-acceptance installer must be integration-only",
			preAcceptanceInstallerSymbol)
	}
	if n := strings.Count(prodSymbols, preAcceptanceGateTypeSymbol); n != 0 {
		t.Errorf("production build contains %d %s symbols; the gate handle must be integration-only",
			n, preAcceptanceGateTypeSymbol)
	}

	taggedSymbols := buildAndListSymbols(t, rootDir, []string{"integration"})
	if !strings.Contains(taggedSymbols, preAcceptanceInstallerSymbol) {
		t.Errorf("integration build does not contain %s; the composed BF-PA1 rows cannot install the gate",
			preAcceptanceInstallerSymbol)
	}
}

// buildAndListSymbols builds the runtime package with the supplied tags and
// returns the symbol names in the resulting archive.
func buildAndListSymbols(t *testing.T, dir string, tags []string) string {
	t.Helper()
	archive := filepath.Join(t.TempDir(), "runtime.a")

	buildArgs := []string{"build"}
	if len(tags) > 0 {
		buildArgs = append(buildArgs, "-tags="+strings.Join(tags, ","))
	}
	buildArgs = append(buildArgs, "-o", archive, runtimePackagePath)
	runTool(t, dir, "go", buildArgs...)

	return runTool(t, dir, "go", "tool", "nm", archive)
}

// runTool runs one tool in dir and returns its combined output, failing the test
// on error.
func runTool(t *testing.T, dir, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	combined, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s in %s: %v\n%s", name, strings.Join(args, " "), filepath.Base(dir), err, combined)
	}
	return string(combined)
}
