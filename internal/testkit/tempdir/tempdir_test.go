package tempdir

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCanonicalResolvesSymlinkedTempRoot(t *testing.T) {
	// Not parallel: sets the process temp environment. The subtest's temp
	// root is created after those variables are set (a test's temp root is
	// fixed at its first TempDir call), so it lands under the symlink. Every
	// alias must be set: Unix reads TMPDIR, Windows GetTempPath reads
	// TMP/TEMP, and testing.TempDir prefers GOTMPDIR over os.TempDir().
	real := t.TempDir()
	linkParent := t.TempDir()
	link := filepath.Join(linkParent, "tmp-link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	resolvedReal, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("canonical", func(t *testing.T) {
		for _, name := range []string{"TMPDIR", "TMP", "TEMP", "GOTMPDIR"} {
			t.Setenv(name, link)
		}
		got := Canonical(t)
		rel, err := filepath.Rel(resolvedReal, got)
		if err != nil {
			t.Fatalf("Canonical() = %q, want under resolved %q (via symlinked temp root %q): Rel: %v", got, resolvedReal, link, err)
		}
		if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			t.Fatalf("Canonical() = %q, want under resolved %q (via symlinked temp root %q); rel=%q", got, resolvedReal, link, rel)
		}
		if again, err := filepath.EvalSymlinks(got); err != nil || again != got {
			t.Fatalf("Canonical() = %q, re-resolving = %q, err=%v; want fixed point", got, again, err)
		}
	})
}
