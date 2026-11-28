package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestStagedAdvisoryUsesOnlyChangedIndexComments(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GIT_INDEX_FILE", filepath.Join(dir, ".git", "index"))
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q")
	write("a.go", "package p\n\n// Old comment.\nfunc a() {}\n")
	write("untouched.go", "package p\n// Untouched comment.\nfunc b() {}\n")
	git("add", ".")
	git("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "core.hooksPath=/dev/null", "commit", "-qm", "base")
	write("a.go", "package p\n\n// Old comment.\nfunc a() {}\n\n// Staged comment.\nfunc c() {}\n")
	git("add", "a.go")
	write("a.go", "package p\n// Working tree only.\nfunc a() {}\n")
	var out bytes.Buffer
	if err := stagedAdvisory(dir, &out); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	if !strings.Contains(s, "a.go:6") {
		t.Fatalf("missing staged added comment: %s", s)
	}
	for _, unwanted := range []string{"a.go:3", "untouched.go", "Working tree only"} {
		if strings.Contains(s, unwanted) {
			t.Fatalf("unexpected %q in %s", unwanted, s)
		}
	}
}

func TestStagedAdvisoryIncludesModifiedBlockAndIgnoresDeletedFiles(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GIT_INDEX_FILE", filepath.Join(dir, ".git", "index"))
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q")
	write("space name.go", "package p\n/* a\n b\n*/\nfunc a() {}\n")
	write("deleted.go", "package p\n// comment\nfunc b() {}\n")
	git("add", ".")
	git("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "core.hooksPath=/dev/null", "commit", "-qm", "base")
	write("space name.go", "package p\n/* a\n changed\n*/\nfunc a() {}\n")
	git("add", "space name.go")
	git("rm", "-q", "deleted.go")
	var out bytes.Buffer
	if err := stagedAdvisory(dir, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "space name.go:2") || strings.Contains(out.String(), "deleted.go") {
		t.Fatalf("unexpected output: %s", out.String())
	}
}
