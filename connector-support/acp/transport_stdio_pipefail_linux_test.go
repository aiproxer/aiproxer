//go:build linux

package acp_test

import (
	"errors"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"testing"

	acp "github.com/aiproxer/aiproxer/connector-support/acp"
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

// Claim: when StdoutPipe fails before Start (here: EMFILE after StdinPipe
// consumed the last FDs), Start releases both ends of the stdin pipe -- the
// returned write end and the read end stored in cmd.Stdin. (Source: os/exec
// closes childIOFiles/parentIOPipes only inside Start; a pipe failure never
// reaches Start, so the read end otherwise stays open until GC finalizes it.
// Mutant: closing only the returned stdin writer leaves cmd.Stdin's FD open.)
//
// The test is intentionally not parallel: it lowers the process-wide soft
// RLIMIT_NOFILE for the duration of the Start call.
func TestStartStdoutPipeFailureReleasesStdinPipeFDs(t *testing.T) {
	// Keep GC off so an unreachable pipe FD cannot be finalizer-closed
	// before the assertion: the claim is deterministic release on the error
	// path, not eventual cleanup.
	oldGC := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(oldGC)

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

	orig := &syscall.Rlimit{}
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, orig); err != nil {
		t.Fatal(err)
	}
	// Exactly two slots free: the StdinPipe pair. StdoutPipe must then fail
	// with EMFILE before Start ever runs.
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &syscall.Rlimit{Cur: uint64(dense + 2), Max: orig.Max}); err != nil {
		t.Skipf("cannot lower RLIMIT_NOFILE: %v", err)
	}
	defer func() { _ = syscall.Setrlimit(syscall.RLIMIT_NOFILE, orig) }()

	proc, err := (acp.OSProcessStarter{}).Start([]string{"/bin/true"}, "", nil)
	_ = syscall.Setrlimit(syscall.RLIMIT_NOFILE, orig)
	if proc != nil {
		_ = proc.Kill()
		t.Fatal("start with exhausted FDs reported success")
	}
	if err == nil {
		t.Fatal("expected StdoutPipe failure under FD exhaustion")
	}
	if !errors.Is(err, syscall.EMFILE) {
		t.Fatalf("start error = %v, want EMFILE reachable", err)
	}
	if !strings.Contains(err.Error(), "stdout pipe") {
		t.Fatalf("start error = %v, want stdout pipe stage", err)
	}

	// FDs dense (cmd.Stdin read end) and dense+1 (returned stdin writer)
	// must both be released deterministically, not left for GC.
	for fd := dense; fd <= dense+1; fd++ {
		if _, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), uintptr(syscall.F_GETFD), 0); errno == 0 {
			t.Errorf("FD %d still open after StdoutPipe failure", fd)
		}
	}

	// Phase 2: fail at StderrPipe instead. The stdin and stdout pipe pairs
	// are created first, so both child ends (cmd.Stdin, cmd.Stdout) must also
	// be released on that branch.
	_, dense = denseFDState(t)
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &syscall.Rlimit{Cur: uint64(dense + 4), Max: orig.Max}); err != nil {
		t.Fatalf("lower RLIMIT_NOFILE for phase 2: %v", err)
	}
	proc, err = (acp.OSProcessStarter{}).Start([]string{"/bin/true"}, "", nil)
	_ = syscall.Setrlimit(syscall.RLIMIT_NOFILE, orig)
	if proc != nil {
		_ = proc.Kill()
		t.Fatal("start with exhausted FDs reported success in phase 2")
	}
	if err == nil {
		t.Fatal("expected StderrPipe failure under FD exhaustion in phase 2")
	}
	if !errors.Is(err, syscall.EMFILE) {
		t.Fatalf("phase 2 start error = %v, want EMFILE reachable", err)
	}
	if !strings.Contains(err.Error(), "stderr pipe") {
		t.Fatalf("phase 2 start error = %v, want stderr pipe stage", err)
	}
	for fd := dense; fd <= dense+3; fd++ {
		if _, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), uintptr(syscall.F_GETFD), 0); errno == 0 {
			t.Errorf("FD %d still open after StderrPipe failure", fd)
		}
	}
}
