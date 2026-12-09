package archtest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/testkit/opensource"
)

// TestLoadGitCommitFSContext_CancelledLoadDoesNotPoisonCache proves that a load
// cancelled while git archive is running removes its cache entry, so a later
// live-context load of the same commit succeeds. The pre-cancelled path returns
// before an entry exists; only a cancellation that lands during the archive
// exercises the cleanup in loadGitCommitFSContext's defer, which the pinned-ref
// ownership gates depend on when a caller gives up and retries.
func TestLoadGitCommitFSContext_CancelledLoadDoesNotPoisonCache(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	skipWithoutGitDirectory(t, root)
	// Resolve the full SHA: the cache is keyed by root+ref and other tests load
	// "HEAD", so sharing that key would let a warm entry answer this call.
	raw, err := runCmd(root, "git", "rev-parse", "HEAD")
	if err != nil {
		t.Fatalf("git rev-parse HEAD: %v", err)
	}
	sha := strings.TrimSpace(string(raw))
	if sha == "" {
		t.Fatal("git rev-parse HEAD returned no revision")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := loadGitCommitFSContext(ctx, root, sha); err == nil {
		t.Fatal("loadGitCommitFSContext with an expired context succeeded")
	} else if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		t.Fatalf("loadGitCommitFSContext error = %v, want deadline/cancel", err)
	}
	fs, err := loadGitCommitFSContext(t.Context(), root, sha)
	if err != nil {
		t.Fatalf("cancelled load poisoned the cache: %v", err)
	}
	if len(fs.files) == 0 {
		t.Fatal("reloaded gitCommitFS has no files")
	}
}

// skipWithoutGitDirectory skips a test that needs committed history only in a
// published source export that carries no Git directory at all. A development
// tree, an unreadable path, and any Git error that is not "no repository" keep
// the test running and failing.
func skipWithoutGitDirectory(t *testing.T, root string) {
	t.Helper()
	_, err := os.Stat(filepath.Join(root, ".git"))
	if err == nil {
		return
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stat the Git directory: %v", err)
	}
	if opensource.IsDevelopmentTree(root) {
		t.Fatalf("development tree has no Git directory: %v", err)
	}
	t.Skip("a published source export without Git history cannot read a committed tree")
}
