package opensource

import (
	"os"
	"path/filepath"
	"testing"
)

// The public export omits enterprise; all other stat outcomes must fail closed.
func TestIsOpenSourceTree_RequiresAbsentEnterprise(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if !IsOpenSourceTree(root) {
		t.Fatal("absent enterprise must identify the public tree")
	}
	enterprise := filepath.Join(root, "enterprise")
	if err := os.Mkdir(enterprise, 0o755); err != nil {
		t.Fatal(err)
	}
	if IsOpenSourceTree(root) {
		t.Fatal("present enterprise must keep private checks enabled")
	}
	file := filepath.Join(root, "not-a-directory")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if IsOpenSourceTree(file) {
		t.Fatal("stat errors other than absence must keep private checks enabled")
	}
}

// The published distribution omits the development memory; a private checkout
// that carries it must not be mistaken for a published one.
func TestIsDevelopmentTree_RequiresDevelopmentMemory(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if IsDevelopmentTree(root) {
		t.Fatal("a tree without the Kiro workspace or agent skills is a published tree")
	}
	if err := os.Mkdir(filepath.Join(root, ".kiro"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !IsDevelopmentTree(root) {
		t.Fatal("the Kiro workspace marks a development tree")
	}
	if err := os.Remove(filepath.Join(root, ".kiro")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, ".agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !IsDevelopmentTree(root) {
		t.Fatal("the agent skill tree marks a development tree")
	}
	if err := os.Remove(filepath.Join(root, ".agents")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "enterprise"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !IsDevelopmentTree(root) {
		t.Fatal("private checks must remain enabled even if development memory was deleted")
	}
}
