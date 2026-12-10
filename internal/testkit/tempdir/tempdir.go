// Package tempdir provides canonical per-test temporary directories for
// fixtures whose subject rejects symlinked paths.
package tempdir

import (
	"path/filepath"
	"testing"
)

// Canonical returns tb.TempDir() resolved through symlinks.
//
// Use it only for positive fixtures: subjects such as the continuation file
// store deliberately reject symlinked parents (deliberate negatives keep the
// raw tb.TempDir()), so a symlinked temp root — Darwin's /var -> /private/var
// or a symlinked TMPDIR — would otherwise fail every positive case. On a
// canonical temp root this is a no-op.
func Canonical(tb testing.TB) string {
	tb.Helper()
	resolved, err := filepath.EvalSymlinks(tb.TempDir())
	if err != nil {
		tb.Fatal(err)
	}
	return resolved
}
