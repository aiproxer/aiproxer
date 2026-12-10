package archtest

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestShrinkage_IngressAdmissionBaselinesArePinned(t *testing.T) {
	t.Parallel()
	if IngressAdmissionGrowthBaselineSHA != "569fa9f0ace8404be46c9a2189153282a414d4c1" || IngressAdmissionGrowthOverlayMax != 115 {
		t.Fatal("ingress admission seam baseline SHA/cap drift")
	}
	want := []growthFile{
		{"internal/stdhttp/accesslog.go", 49},
		{"internal/stdhttp/contract/ingress_admission.go", 0},
		{"pkg/aipruntime/ingress_admission.go", 0},
	}
	spec := growthSpec(t, "Ingress admission seam growth")
	if !slices.Equal(spec.files, want) {
		t.Fatal("ingress admission seam allowlist drift")
	}
	for _, f := range spec.files {
		inSurface := false
		for _, s := range RuntimeConvergenceAffectedSurfaces {
			inSurface = inSurface || strings.HasPrefix(f.path, s.Tree+"/")
		}
		if !inSurface || !strings.HasSuffix(f.path, ".go") || strings.HasSuffix(f.path, "_test.go") {
			t.Fatalf("allowlist outside production scanned surfaces: %s", f.path)
		}
	}
	root := repoRoot(t)
	t.Run("pinned-baseline", func(t *testing.T) {
		skipMissingPublicBaseline(t, root, IngressAdmissionGrowthBaselineSHA)
		baseline, err := loadGitCommitFSContext(t.Context(), root, IngressAdmissionGrowthBaselineSHA+"^0")
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range spec.files {
			src, err := baseline.ReadFile(f.path)
			if f.baseline == 0 {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("new file %s must be absent at baseline, got %v", f.path, err)
				}
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			lines := 0
			for range bytes.Lines(src) {
				lines++
			}
			if lines != f.baseline {
				t.Fatalf("%s baseline=%d, immutable tree has %d", f.path, f.baseline, lines)
			}
		}
	})
	m, err := MeasureRuntimeConvergenceShrinkage(root)
	if err != nil {
		t.Fatal(err)
	}
	direct := measuredGrowthOverlay(t, root, "Ingress admission seam growth", nil)
	measured := overlayByName(t, m, "Ingress admission seam growth")
	if !openCoreSeamOverlayEqual(measured, direct) || direct.Lines != IngressAdmissionGrowthOverlayMax {
		t.Fatalf("ingress admission allowance drift: measured %+v, aggregate %+v", direct, measured)
	}
	t.Logf("ingress admission actual=%d cap=%d; raw=%+d convergence=%+d required=%+d", direct.Lines, direct.Max, m.Delta, m.ConvergenceDelta, m.RequiredMax)
}

func TestShrinkage_IngressAdmissionGrowthBoundaries(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for _, s := range RuntimeConvergenceAffectedSurfaces {
		if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(s.Tree)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeLines := func(path string, lines int) {
		t.Helper()
		file := filepath.Join(root, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(strings.Repeat("line\n", lines)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want int, pass bool, files ...string) ShrinkageMeasurement {
		t.Helper()
		m, err := MeasureRuntimeConvergenceShrinkage(root)
		if err != nil {
			t.Fatal(err)
		}
		o := overlayByName(t, m, "Ingress admission seam growth")
		if o.Name != "Ingress admission seam growth" || o.Lines != want || o.Max != 115 || o.Pass != pass || m.Pass != pass || !slices.Equal(o.Files, files) {
			t.Fatalf("ingress admission %+v, aggregate pass=%v; want lines=%d files=%v pass=%v", o, m.Pass, want, files, pass)
		}
		if m.ConvergenceDelta != m.Delta-want || m.RequiredMax != -535 {
			t.Fatalf("convergence=%d, want raw delta %d minus actual credit %d (required max -535, got %d)", m.ConvergenceDelta, m.Delta, want, m.RequiredMax)
		}
		return m
	}
	const (
		accesslog = "internal/stdhttp/accesslog.go"
		contract  = "internal/stdhttp/contract/ingress_admission.go"
		public    = "pkg/aipruntime/ingress_admission.go"
	)
	writeLines(accesslog, 49)
	before := check(0, true)
	for _, path := range []string{"internal/stdhttp/contract/extra_ingress_admission.go", "pkg/aipruntime/ingress_admission_test.go", "tools/fixture/internal/stdhttp/contract/ingress_admission.go"} {
		writeLines(path, 1000)
	}
	if after := check(0, true); after.ConvergenceDelta != before.ConvergenceDelta+1000 {
		t.Fatal("unlisted production growth must remain charged; test and out-of-surface growth must not be credited")
	}
	writeLines(accesslog, 52)
	writeLines(contract, 64)
	writeLines(public, 48)
	check(115, true, accesslog, contract, public)
	// Simulate a connector-claimed file to exercise the aggregate exclusion,
	// independently of the disjointness check on the real tree.
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(contract)), []byte("// /backendplugins/trust\n"+strings.Repeat("line\n", 63)), 0o600); err != nil {
		t.Fatal(err)
	}
	claimed, err := MeasureRuntimeConvergenceShrinkage(root)
	if err != nil {
		t.Fatal(err)
	}
	connector := overlayByName(t, claimed, "Connector")
	ingress := overlayByName(t, claimed, "Ingress admission seam growth")
	if connector.Lines != 64 || ingress.Lines != 51 || !claimed.Pass || !slices.Equal(ingress.Files, []string{accesslog, public}) || claimed.ConvergenceDelta != claimed.Delta-115 {
		t.Fatalf("already claimed contract must not be double counted: connector=%+v ingress=%+v convergence=%d", connector, ingress, claimed.ConvergenceDelta)
	}
	writeLines(contract, 64)
	writeLines(public, 49)
	check(116, false, accesslog, contract, public)
	writeLines(accesslog, 48)
	check(112, true, contract, public)
	if err := os.Remove(filepath.Join(root, filepath.FromSlash(accesslog))); err != nil {
		t.Fatal(err)
	}
	check(64, true, contract, public)
	if err := os.Remove(filepath.Join(root, filepath.FromSlash(public))); err != nil {
		t.Fatal(err)
	}
	check(15, true, contract)
	if err := os.Remove(filepath.Join(root, filepath.FromSlash(contract))); err != nil {
		t.Fatal(err)
	}
	check(0, true)
}
