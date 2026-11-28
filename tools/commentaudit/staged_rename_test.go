package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestStagedAdvisoryDoesNotReportUnchangedCommentsInRenames(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GIT_INDEX_FILE", filepath.Join(dir, ".git", "index"))
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "-q")
	original := "package p\n\n// Old rationale.\nfunc old() {}\n\nfunc keep() {}\n"
	if err := os.WriteFile(filepath.Join(dir, "old.go"), []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "old.go")
	git("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "core.hooksPath=/dev/null", "commit", "-qm", "base")
	git("mv", "old.go", "new.go")
	var out bytes.Buffer
	if err := stagedAdvisory(dir, &out); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Fatalf("unchanged rename produced noise: %s", &out)
	}
	if err := os.WriteFile(filepath.Join(dir, "new.go"), []byte(original+"\n// New rationale.\nfunc added() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "new.go")
	if err := stagedAdvisory(dir, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "new.go:8") || strings.Contains(out.String(), "new.go:3") {
		t.Fatalf("unexpected rename advisory: %s", &out)
	}
}
