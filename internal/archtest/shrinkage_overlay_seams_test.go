package archtest

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestShrinkage_BillingHostOverlayOnlyCreditsMeasuredPaths(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	want := []string{
		"internal/infra/runtimebundle/billing_compose.go",
		"internal/stdhttp/admin/billing/commands.go",
	}
	for _, path := range append(slices.Clone(want), "enterprise/internal/stdhttp/admin/billing/commands.go") {
		file := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("package p\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	overlay := pathOverlayByName(t, root, "Billing host composition")
	if !overlay.Pass || overlay.Lines != len(want) || !slices.Equal(overlay.Files, want) {
		t.Fatalf("billing host overlay = %+v; want only %v", overlay, want)
	}
}

// TestShrinkage_NativeRouteDelegationBaselinesArePinnedAndDisjoint pins the
// native route-delegation seam's allowlist, cap and immutable baseline tree,
// proves the aggregate measurement embeds exactly the overlay it measures, and
// proves no allowlisted file is claimed by another overlay.
func TestShrinkage_NativeRouteDelegationBaselinesArePinnedAndDisjoint(t *testing.T) {
	t.Parallel()
	if NativeRouteDelegationBaselineSHA != "6d618aa348f51342ae46fef177bb7fcbfb52a21a" || NativeRouteDelegationOverlayMax != 312 {
		t.Fatal("native route-delegation seam baseline SHA/cap drift")
	}
	want := []growthFile{
		{"internal/stdhttp/contract/native_route.go", 250},
		{"internal/stdhttp/mount_native.go", 67},
		{"internal/stdhttp/mount.go", 171},
		{"internal/stdhttp/auth/adapter.go", 326},
		{"pkg/aipruntime/native.go", 207},
	}
	spec := growthSpec(t, "Native route delegation growth")
	if len(spec.files) != len(want) {
		t.Fatal("native route-delegation seam allowlist drift")
	}
	root := repoRoot(t)
	m, err := MeasureRuntimeConvergenceShrinkage(root)
	if err != nil {
		t.Fatal(err)
	}
	claimed := claimedFilesExcept(m, "Native route delegation growth")
	seen := make(map[string]bool)
	for i, f := range spec.files {
		if f != want[i] || seen[f.path] {
			t.Fatalf("allowlist entry drift/duplicate: %+v", f)
		}
		seen[f.path] = true
		if owner := claimed[f.path]; owner != "" {
			t.Fatalf("native route-delegation seam file %s already claimed by %s", f.path, owner)
		}
		inSurface := false
		for _, surface := range RuntimeConvergenceAffectedSurfaces {
			inSurface = inSurface || strings.HasPrefix(f.path, surface.Tree+"/")
		}
		if !inSurface || !strings.HasSuffix(f.path, ".go") || strings.HasSuffix(f.path, "_test.go") {
			t.Fatalf("allowlist outside production scanned surfaces: %s", f.path)
		}
	}
	t.Run("pinned-baseline", func(t *testing.T) {
		skipMissingPublicBaseline(t, root, NativeRouteDelegationBaselineSHA)
		baseline, err := loadGitCommitFSContext(context.Background(), root, NativeRouteDelegationBaselineSHA+"^0")
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range spec.files {
			src, err := baseline.ReadFile(f.path)
			if err != nil {
				t.Fatal(err)
			}
			if lines := len(strings.Split(strings.TrimSuffix(string(src), "\n"), "\n")); lines != f.baseline {
				t.Fatalf("%s baseline=%d, immutable tree has %d", f.path, f.baseline, lines)
			}
		}
	})
	direct := measuredGrowthOverlay(t, root, "Native route delegation growth", nil)
	measured := overlayByName(t, m, "Native route delegation growth")
	if !openCoreSeamOverlayEqual(measured, direct) {
		t.Fatalf("aggregate native route-delegation measurement %+v != direct measurement %+v", measured, direct)
	}
	t.Logf("native route delegation actual=%d cap=%d; raw=%+d convergence=%+d required=%+d", measured.Lines, measured.Max, m.Delta, m.ConvergenceDelta, m.RequiredMax)
}
