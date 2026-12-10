//go:build windows

package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/tools/taskrunner"
)

// The child must run non-admin and still be able to write cache-like files.
// When this test process is already non-admin, restrictAdmin is false and
// the child is a plain launch — the assertion still holds, without nesting
// a restricted token. When elevated, the restricted token is what makes
// the child non-admin.
func TestRun_WindowsChildIsNotAdministratorAndCanWrite(t *testing.T) {
	t.Parallel()

	restrict, err := restrictAdmin()
	if err != nil {
		t.Fatal(err)
	}
	cacheFile := filepath.Join(t.TempDir(), "cache-probe.txt")

	var stdout, stderr bytes.Buffer
	request := snapshotRequest(t.TempDir(), restrict, &stdout, &stderr)
	request.Argv = []string{
		"powershell", "-NoProfile", "-Command",
		`[IO.File]::WriteAllText($env:AIP_RUNRESTRICTED_CACHE_FILE, "restricted-ok"); ([Security.Principal.WindowsPrincipal]::new([Security.Principal.WindowsIdentity]::GetCurrent())).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)`,
	}
	request.Env = []string{"AIP_RUNRESTRICTED_CACHE_FILE=" + cacheFile}

	result := taskrunner.Run(context.Background(), request)
	if result.Kind != taskrunner.Success {
		t.Fatalf("kind = %s, err = %v, cleanup = %v; stderr=%q", result.Kind, result.Err, result.Cleanup.Err, stderr.String())
	}
	if got := strings.TrimSpace(stdout.String()); !strings.EqualFold(got, "false") {
		t.Fatalf("child administrative membership = %q, want false", got)
	}
	data, err := os.ReadFile(cacheFile)
	if err != nil {
		t.Fatalf("child did not create the cache-like file: %v", err)
	}
	if got := strings.TrimSpace(string(data)); got != "restricted-ok" {
		t.Fatalf("cache-like file = %q, want restricted-ok", got)
	}
}
