//go:build linux

package processhost_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	inframanifest "github.com/aiproxer/aiproxer/internal/infra/backendplugins/manifest"
	"github.com/aiproxer/aiproxer/internal/infra/backendplugins/processhost"
	"github.com/aiproxer/aiproxer/internal/infra/backendplugins/trust"
)

// denseFDState returns the open-FD count and maxFD+1, excluding the
// directory FD used to enumerate /proc/self/fd itself.
func denseFDState(t *testing.T) (count, dense int) {
	t.Helper()
	dir, err := os.Open("/proc/self/fd")
	if err != nil {
		t.Fatalf("open fd dir: %v", err)
	}
	defer func() { _ = dir.Close() }()
	self := int(dir.Fd())
	names, err := dir.Readdirnames(-1)
	if err != nil {
		t.Fatalf("read fd dir: %v", err)
	}
	maxFD := -1
	for _, name := range names {
		n, err := strconv.Atoi(name)
		if err != nil || n == self {
			continue
		}
		count++
		if n > maxFD {
			maxFD = n
		}
	}
	return count, maxFD + 1
}

// fdOpen reports whether fd is currently open in this process.
func fdOpen(fd int) bool {
	_, err := unix.FcntlInt(uintptr(fd), syscall.F_GETFD, 0)
	return err == nil
}

// Claim: when StdoutPipe fails before Start (here: EMFILE after StderrPipe
// consumed the last FDs), Launch releases every FD it acquired -- the dup'd
// held file, the stderr read end, and the stderr write end stored in
// cmd.Stderr. (Source: os/exec closes childIOFiles/parentIOPipes only inside
// Start; a pipe failure never reaches Start, so the write end otherwise stays
// open until GC finalizes it. Mutant: `_ = stderr.Close()` added without
// closing cmd.Stderr leaves one pipe FD open.)
//
// The test is intentionally not parallel: it lowers the process-wide soft
// RLIMIT_NOFILE for the duration of the Launch call.
func TestLinuxLaunchStdoutPipeFailureReleasesAllFDs(t *testing.T) {
	// Keep GC off so an unreachable pipe FD cannot be finalizer-closed
	// before the assertion: the claim is deterministic release on the error
	// path, not eventual cleanup.
	oldGC := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(oldGC)

	root := stageLaunchCauseFixture(t)
	raw, err := os.ReadFile(filepath.Join(root, "plugin.backendplugin.json"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := inframanifest.ParseStrictBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	res := trust.Verify(root, m, trust.VerifyOptions{})
	if res.Reason != trust.ReasonOK || res.Artifact == nil {
		t.Fatalf("verify: %+v", res)
	}
	t.Cleanup(func() { _ = res.Artifact.Close() })

	// Fill any FD gaps so the lowest free FDs are predictable: after this
	// loop FDs 0..denseCount-1 are all open.
	var fillers []*os.File
	defer func() {
		for _, f := range fillers {
			_ = f.Close()
		}
	}()
	for {
		count, dense := denseFDState(t)
		if count >= dense {
			break
		}
		f, err := os.OpenFile(os.DevNull, os.O_RDONLY, 0)
		if err != nil {
			t.Fatalf("fill fd gap: %v", err)
		}
		fillers = append(fillers, f)
	}
	_, dense := denseFDState(t)

	orig := &unix.Rlimit{}
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, orig); err != nil {
		t.Fatal(err)
	}
	// Exactly three slots free: dup(1) + StderrPipe pair(2). StdoutPipe must
	// then fail with EMFILE before Start ever runs.
	limited := &unix.Rlimit{Cur: uint64(dense + 3), Max: orig.Max}
	if err := unix.Setrlimit(unix.RLIMIT_NOFILE, limited); err != nil {
		t.Skipf("cannot lower RLIMIT_NOFILE: %v", err)
	}
	defer func() { _ = unix.Setrlimit(unix.RLIMIT_NOFILE, orig) }()

	proc, err := processhost.NewPlatformLauncher().Launch(context.Background(), processhost.LaunchSpec{
		Artifact:   res.Artifact,
		Generation: 1,
		Env:        []string{"PATH=/usr/bin:/bin"},
	})
	_ = unix.Setrlimit(unix.RLIMIT_NOFILE, orig)
	if proc != nil {
		_ = proc.Close()
		t.Fatal("launch with exhausted FDs reported success")
	}
	if err == nil {
		t.Fatal("expected StdoutPipe failure under FD exhaustion")
	}
	if !errors.Is(err, syscall.EMFILE) {
		t.Fatalf("launch error = %v, want EMFILE reachable", err)
	}
	if !errors.Is(err, processhost.ReasonLaunchFailed) {
		t.Errorf("launch error = %v, want ReasonLaunchFailed reachable", err)
	}
	if !strings.Contains(err.Error(), "stdout pipe") {
		t.Fatalf("launch error = %v, want stdout pipe stage", err)
	}

	// FDs dense (dup), dense+1 (stderr read), dense+2 (stderr write in
	// cmd.Stderr) must all be released deterministically, not left for GC.
	for fd := dense; fd <= dense+2; fd++ {
		if fdOpen(fd) {
			t.Errorf("FD %d still open after StdoutPipe failure", fd)
		}
	}

	// Phase 2: fail at StderrPipe instead. Only the dup'd held descriptor is
	// acquired; Launch must release it and report the launch reason.
	_, dense = denseFDState(t)
	if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &unix.Rlimit{Cur: uint64(dense + 1), Max: orig.Max}); err != nil {
		t.Fatalf("lower RLIMIT_NOFILE for phase 2: %v", err)
	}
	proc, err = processhost.NewPlatformLauncher().Launch(context.Background(), processhost.LaunchSpec{
		Artifact:   res.Artifact,
		Generation: 1,
		Env:        []string{"PATH=/usr/bin:/bin"},
	})
	_ = unix.Setrlimit(unix.RLIMIT_NOFILE, orig)
	if proc != nil {
		_ = proc.Close()
		t.Fatal("launch with exhausted FDs reported success in phase 2")
	}
	if err == nil {
		t.Fatal("expected StderrPipe failure under FD exhaustion in phase 2")
	}
	if !errors.Is(err, syscall.EMFILE) {
		t.Fatalf("phase 2 launch error = %v, want EMFILE reachable", err)
	}
	if !errors.Is(err, processhost.ReasonLaunchFailed) {
		t.Errorf("phase 2 launch error = %v, want ReasonLaunchFailed reachable", err)
	}
	if !strings.Contains(err.Error(), "stderr pipe") {
		t.Fatalf("phase 2 launch error = %v, want stderr pipe stage", err)
	}
	if fdOpen(dense) {
		t.Errorf("FD %d still open after StderrPipe failure", dense)
	}
}
