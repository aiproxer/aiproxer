package product

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestModelsCommandErrorOmitsStderr(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell script as the subprocess fixture")
	}
	const detail = "opaque fixture detail 32418"
	binary := filepath.Join(t.TempDir(), "models-fixture")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nprintf '%s' '"+detail+"' >&2\nexit 17\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := defaultModelsCommandRunner(t.Context(), binary, "")
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 17 {
		t.Fatalf("want subprocess exit code 17, got %v", err)
	}
	if len(exitErr.Stderr) != 0 || strings.Contains(err.Error(), detail) {
		t.Fatal("model discovery retained raw subprocess stderr")
	}
}
