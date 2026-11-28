//go:build linux || darwin

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/testkit/gitscope"
)

// allowUncertainFixture records whether the host leaves same-user processes
// uninspectable (restricted /proc). The fixture below then exercises the
// explicit opt-in path instead of skipping, while confirmed occupants and
// dirty state still refuse.
var allowUncertainFixture bool

func TestCleanup_DryRunPreservesThenApplyRemovesOnlySelectedFixture(t *testing.T) {
	container := filepath.Join(t.TempDir(), "container")
	repo := filepath.Join(container, "branches", "main")
	path := filepath.Join(container, "worktrees", "task")
	if _, uncertain, err := activeUsers(t.Context(), path); err != nil {
		if os.Getenv("AIP_REQUIRE_CLEANUP_INTEGRATION") == "1" {
			t.Fatalf("required cleanup integration cannot run: %v", err)
		}
		t.Skipf("host cannot certify active-user ownership: %v", err)
	} else if len(uncertain) > 0 {
		t.Logf("host leaves %d same-user process(es) uninspectable; exercising the explicit opt-in path", len(uncertain))
		allowUncertainFixture = true
	}
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = gitscope.Environ()
		data, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, data)
		}
		return strings.TrimSpace(string(data))
	}
	git(repo, "init", "-q", "-b", "main")
	commitReadme := func(dir, message, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		git(dir, "add", "README.md")
		git(dir, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", message)
	}
	const middle = "\nkeep 1\nkeep 2\nkeep 3\nkeep 4\nkeep 5\nkeep 6\n"
	commitReadme(repo, "base", "base"+middle+"old tail\n")
	git(repo, "worktree", "add", "-b", "fix/task", path, "main")
	commitReadme(path, "task", "delivered"+middle+"old tail\n")
	head := git(path, "rev-parse", "HEAD")
	commitReadme(repo, "base advanced on same path", "base"+middle+"new tail\n")
	git(repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "merge", "--squash", "fix/task")
	git(repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "merge")
	merge := git(repo, "rev-parse", "HEAD")
	git(repo, "update-ref", "refs/remotes/origin/fix/task", head)
	git(repo, "config", "branch.fix/task.remote", "origin")
	git(repo, "config", "branch.fix/task.merge", "refs/heads/fix/task")
	bin := filepath.Join(container, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	reportMerge := func(oid string) {
		t.Helper()
		git(repo, "update-ref", "refs/remotes/origin/main", oid)
		script := "#!/bin/sh\nprintf '%s\\n' '{\"state\":\"MERGED\",\"headRefName\":\"fix/task\",\"headRefOid\":\"" + head + "\",\"mergeCommit\":{\"oid\":\"" + oid + "\"}}'\n"
		if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Chdir(repo)
	undelivered := git(repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
		"commit-tree", merge+"^^{tree}", "-p", merge+"^", "-m", "squash missing task change")
	reportMerge(undelivered)
	if err := cleanup(t.Context(), path, "fix/task", 42, true, false, allowUncertainFixture); err == nil {
		t.Fatal("removed work despite a squash that omitted the task change")
	}
	reportMerge(merge)
	if err := os.WriteFile(filepath.Join(path, "untracked.txt"), []byte("preserve me"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cleanup(t.Context(), path, "fix/task", 42, true, false, allowUncertainFixture); err == nil {
		t.Fatal("discarded untracked work")
	}
	if err := os.Remove(filepath.Join(path, "untracked.txt")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(path)
	if err := cleanup(t.Context(), path, "fix/task", 42, true, false, allowUncertainFixture); err == nil {
		t.Fatal("removed active worktree")
	}
	t.Chdir(repo)
	if err := cleanup(t.Context(), path, "fix/task", 42, false, false, allowUncertainFixture); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(path, ".git")); err != nil {
		t.Fatal("dry run removed selected worktree")
	}
	if err := cleanup(t.Context(), path, "fix/task", 42, true, false, allowUncertainFixture); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("applied cleanup retained worktree")
	}
	git(repo, "show-ref", "--verify", "refs/remotes/origin/fix/task")
	if data := git(repo, "status", "--porcelain"); data != "" {
		t.Fatalf("cleanup changed receiver: %s", data)
	}
}
