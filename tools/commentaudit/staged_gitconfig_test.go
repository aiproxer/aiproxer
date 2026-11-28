package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestStagedAdvisoryIsolatedFromGitDiffConfigurationAndPathspecs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("colon is not a valid Windows filename")
	}
	dir := t.TempDir()
	t.Setenv("GIT_INDEX_FILE", filepath.Join(dir, ".git", "index"))
	t.Setenv("GIT_DIFF_OPTS", "--unified=3")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q")
	write("ordinary.go", "package p\nfunc a() { println(1) }\n// unchanged rationale\nfunc b() { println(1) }\n")
	git("add", "ordinary.go")
	git("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "core.hooksPath=/dev/null", "commit", "-qm", "base")
	git("config", "color.ui", "always")
	git("config", "diff.interHunkContext", "10")
	write("ordinary.go", "package p\nfunc a() { println(2) }\n// unchanged rationale\nfunc b() { println(2) }\n")
	write(":(bogus).go", "package p\n// New comment.\nfunc c() {}\n")
	write(".gitattributes", "*.go -diff\n")
	git("--literal-pathspecs", "add", "--", ".gitattributes", "ordinary.go", ":(bogus).go")
	var out bytes.Buffer
	if err := stagedAdvisory(dir, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), ":(bogus).go:2") || strings.Contains(out.String(), "ordinary.go:3") {
		t.Fatalf("unexpected advisory: %q", out.String())
	}
}

func TestStagedAdvisoryReportsOtherFilesAfterParseFailure(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GIT_INDEX_FILE", filepath.Join(dir, ".git", "index"))
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	git("init", "-q")
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("package p\nfunc broken(\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.go"), []byte("package p\n// later comment\nfunc b() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "a.go", "b.go")
	var out bytes.Buffer
	if err := stagedAdvisory(dir, &out); err == nil {
		t.Fatal("expected parse error")
	}
	if !strings.Contains(out.String(), "b.go:2") {
		t.Fatalf("later file was not reported: %s", out.String())
	}
}
