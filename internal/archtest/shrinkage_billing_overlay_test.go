package archtest

import (
	"os"
	"path/filepath"
	"slices"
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
