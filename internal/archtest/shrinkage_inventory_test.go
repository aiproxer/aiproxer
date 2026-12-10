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

// TestShrinkage_GrowthInventoryOrderedAndPinned is the independent inventory pin:
// it fixes the report/claim order, frozen baseline identity, cap, accounting
// method, and file count without deriving those oracles from the inventory.
func TestShrinkage_GrowthInventoryOrderedAndPinned(t *testing.T) {
	t.Parallel()
	want := []struct {
		name       string
		sha        string
		max        int
		accounting growthAccounting
		files      int
	}{
		{"Usage economics", "", 1588, growthPositivePerFile, 9},
		{"Config-source ownership", "09f93c1015eca50f51cba7f077f5cb0fb1a4189e", 906, growthPositivePerFile, 10},
		{
			name:       "API-key credential composition",
			sha:        "70992f12f45b9f697ea9af871abe43abc28c94b3",
			max:        75,
			accounting: growthPositivePerFile,
			files:      3,
		},
		{"Open-core seam growth", "413c4a9a7516f07dccece56c3110510cace140b9", 143, growthPositivePerFile, 7},
		{"Open-core admin seam growth", "cbd1762ddabccfef071d60924cb98c0539228e15", 233, growthSignedNet, 9},
		{"Open-core serve growth", "92cba5a2203e681903db52e5dfd760dedb2ce2b1", 436, growthSignedNet, 4},
		{"Live call management growth", "988a68a32104ce8a8bc990f1b6731ba7bbb072ab", 5367, growthSignedNet, 30},
		{"Native route delegation growth", "6d618aa348f51342ae46fef177bb7fcbfb52a21a", 312, growthSignedNet, 5},
		{"Host admission seam growth", "54a174fdb29c04bac850fb6c7dfbdcfba2e7e35b", 294, growthSignedNet, 9},
		{"Ingress admission seam growth", "569fa9f0ace8404be46c9a2189153282a414d4c1", 115, growthSignedNet, 3},
		{"Tenant tier authority composition growth", "d440295825d26a459f12465b0175e805f9b8bf32", 10, growthSignedNet, 1},
		{"Runtime policy seam growth", "d943b6513c4af5f290932c3a995f40f7ead72936", 259, growthSignedNet, 4},
	}
	if len(growthOverlaySpecs) != len(want) {
		t.Fatalf("growth inventory has %d entries, want %d", len(growthOverlaySpecs), len(want))
	}
	for i, spec := range growthOverlaySpecs {
		w := want[i]
		if spec.name != w.name || spec.baselineSHA != w.sha || spec.max != w.max || spec.accounting != w.accounting || len(spec.files) != w.files {
			t.Fatalf("growth inventory[%d] = %s sha=%q max=%d accounting=%d files=%d; want %s sha=%q max=%d accounting=%d files=%d",
				i, spec.name, spec.baselineSHA, spec.max, spec.accounting, len(spec.files),
				w.name, w.sha, w.max, w.accounting, w.files)
		}
		if (spec.prose == "") != (spec.baselineSHA == "") {
			t.Fatalf("growth inventory[%d] %s: prose=%q for baseline %q", i, spec.name, spec.prose, spec.baselineSHA)
		}
	}
	tier := growthSpec(t, "Tenant tier authority composition growth")
	if tier.files[0] != (growthFile{path: "internal/infra/runtimebundle/generation_compile.go", baseline: 134}) {
		t.Fatalf("tier authority growth file drift: %+v", tier.files)
	}
}

func TestShrinkage_RuntimePolicyGrowthPinned(t *testing.T) {
	t.Parallel()
	const name = "Runtime policy seam growth"
	spec := growthSpec(t, name)
	want := []growthFile{
		{"internal/infra/runtimehost/local_policy.go", 0},
		{"internal/infra/runtimehost/observability.go", 344},
		{"internal/stdhttp/admin/configreload/browser_guard.go", 42},
		{"internal/stdhttp/auth/local_key_grant.go", 0},
	}
	if !slices.Equal(spec.files, want) {
		t.Fatal("runtime policy growth allowlist drift")
	}
	root := repoRoot(t)
	m, err := MeasureRuntimeConvergenceShrinkage(root)
	if err != nil {
		t.Fatal(err)
	}
	claimed := claimedFilesExcept(m, name)
	for _, f := range spec.files {
		if owner := claimed[f.path]; owner != "" {
			t.Fatalf("runtime policy file %s already claimed by %s", f.path, owner)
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
		skipMissingPublicBaseline(t, root, RuntimePolicyGrowthBaselineSHA)
		baseline, err := loadGitCommitFSContext(t.Context(), root, RuntimePolicyGrowthBaselineSHA+"^0")
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range want {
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
	direct := measuredGrowthOverlay(t, root, name, nil)
	measured := overlayByName(t, m, name)
	if !openCoreSeamOverlayEqual(measured, direct) || direct.Lines != RuntimePolicyGrowthOverlayMax {
		t.Fatalf("runtime policy allowance drift: measured %+v, aggregate %+v", direct, measured)
	}
	t.Logf("runtime policy actual=%d cap=%d; raw=%+d convergence=%+d required=%+d", direct.Lines, direct.Max, m.Delta, m.ConvergenceDelta, m.RequiredMax)
}

// TestShrinkage_GrowthInventoryCapsAffectAggregate mutates one file in every
// inventory row above its cap and proves both that row and the aggregate fail.
// It also pins that each row credits measured lines, never its cap.
func TestShrinkage_GrowthInventoryCapsAffectAggregate(t *testing.T) {
	t.Parallel()
	for _, spec := range growthOverlaySpecs {
		t.Run(spec.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			for _, surface := range RuntimeConvergenceAffectedSurfaces {
				if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(surface.Tree)), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			for i, f := range spec.files {
				path := filepath.Join(root, filepath.FromSlash(f.path))
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				lines := f.baseline
				if i == 0 {
					lines += spec.max + 1
				}
				if err := os.WriteFile(path, []byte(strings.Repeat("line\n", lines)), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			m, err := MeasureRuntimeConvergenceShrinkage(root)
			if err != nil {
				t.Fatal(err)
			}
			overlay := overlayByName(t, m, spec.name)
			if overlay.Lines != spec.max+1 || overlay.Pass {
				t.Fatalf("%s lines=%d pass=%v, want measured %d and fail", spec.name, overlay.Lines, overlay.Pass, spec.max+1)
			}
			if m.ConvergenceDelta > m.RequiredMax {
				t.Fatalf("fixture independently fails convergence: %d > %d", m.ConvergenceDelta, m.RequiredMax)
			}
			for _, other := range m.Overlays {
				if other.Name != spec.name && !other.Pass {
					t.Fatalf("fixture independently fails %s", other.Name)
				}
			}
			if m.Pass {
				t.Fatalf("%s over-cap growth did not fail the aggregate", spec.name)
			}
		})
	}
}
