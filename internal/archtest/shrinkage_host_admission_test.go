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

func TestShrinkage_HostAdmissionBaselinesArePinned(t *testing.T) {
	t.Parallel()
	if HostAdmissionGrowthBaselineSHA != "54a174fdb29c04bac850fb6c7dfbdcfba2e7e35b" || HostAdmissionGrowthOverlayMax != 294 {
		t.Fatal("host admission seam baseline SHA/cap drift")
	}
	want := []growthFile{
		{"internal/infra/runtimebundle/host_admission.go", 0},
		{"internal/stdhttp/admin/configreload/options.go", 152},
		{"internal/stdhttp/cancel.go", 96},
		{"internal/stdhttp/contract/host_admission.go", 0},
		{"internal/stdhttp/diagprotect.go", 15},
		{"internal/stdhttp/host_admission.go", 0},
		{"internal/stdhttp/mount_diagnostics.go", 138},
		{"pkg/aipruntime/host_admission.go", 0},
		{"pkg/aipruntime/hostadmission/contract.go", 0},
	}
	spec := growthSpec(t, "Host admission seam growth")
	if !slices.Equal(spec.files, want) {
		t.Fatal("host admission seam allowlist drift")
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
		skipMissingPublicBaseline(t, root, HostAdmissionGrowthBaselineSHA)
		baseline, err := loadGitCommitFSContext(t.Context(), root, HostAdmissionGrowthBaselineSHA+"^0")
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
	direct := measuredGrowthOverlay(t, root, "Host admission seam growth", nil)
	measured := overlayByName(t, m, "Host admission seam growth")
	if !openCoreSeamOverlayEqual(measured, direct) || direct.Lines != HostAdmissionGrowthOverlayMax {
		t.Fatalf("host admission allowance drift: measured %+v, aggregate %+v", direct, measured)
	}
	t.Logf("host admission actual=%d cap=%d; raw=%+d convergence=%+d required=%+d", direct.Lines, direct.Max, m.Delta, m.ConvergenceDelta, m.RequiredMax)
}

func TestShrinkage_HostAdmissionGrowthBoundaries(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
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
	for _, s := range RuntimeConvergenceAffectedSurfaces {
		if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(s.Tree)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	spec := growthSpec(t, "Host admission seam growth")
	for _, f := range spec.files {
		writeLines(f.path, f.baseline)
	}
	for _, path := range []string{"internal/stdhttp/extra_host_admission.go", "internal/stdhttp/host_admission_test.go", "tools/fixture/internal/stdhttp/host_admission.go"} {
		writeLines(path, 1000)
	}
	check := func(want int, pass bool) {
		t.Helper()
		m, err := MeasureRuntimeConvergenceShrinkage(root)
		if err != nil {
			t.Fatal(err)
		}
		overlay := overlayByName(t, m, "Host admission seam growth")
		if overlay.Lines != want || overlay.Max != HostAdmissionGrowthOverlayMax || overlay.Pass != pass || m.Pass != pass {
			t.Fatalf("host admission %+v, aggregate pass=%v; want lines=%d pass=%v", overlay, m.Pass, want, pass)
		}
		if m.ConvergenceDelta != m.Delta-want {
			t.Fatalf("convergence=%d, want raw delta %d minus actual credit %d", m.ConvergenceDelta, m.Delta, want)
		}
	}
	check(0, true)
	writeLines("internal/stdhttp/host_admission.go", 283)
	check(283, true)
	writeLines("internal/stdhttp/host_admission.go", HostAdmissionGrowthOverlayMax+1)
	check(HostAdmissionGrowthOverlayMax+1, false)
	if err := os.Remove(filepath.Join(root, "internal/stdhttp/diagprotect.go")); err != nil {
		t.Fatal(err)
	}
	check(HostAdmissionGrowthOverlayMax+1-15, true)
}
