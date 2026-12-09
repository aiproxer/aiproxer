//go:build windows

package taskrunner

import (
	"errors"
	"os/exec"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// TestWindowsProcess_AssignmentFailureAfterChildExitIsNotReported proves the
// already-exited classification: the child's exit code is queryable, so only
// the normal Wait remains and no startup cleanup error is recorded.
func TestWindowsProcess_AssignmentFailureAfterChildExitIsNotReported(t *testing.T) {
	t.Parallel()

	cmd, handle := startChildWithRights(t, []string{"-mode=success"}, windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_TERMINATE|windows.SYNCHRONIZE)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("wait for exited child: %v", err)
	}
	p := &windowsProcess{cmd: cmd, process: handle}
	if got := p.classifyAssignmentFailure(errors.New("assign process to job object")); got != nil {
		t.Fatalf("startup cleanup error = %v, want nil for an exited child", got)
	}
}

// TestWindowsProcess_AssignmentFailureReportsUnqueryableChild proves the query
// failure is never read as a successful assignment: the assignment and query
// failures surface through the cleanup result, and the possibly live child is
// killed rather than left outside the job.
func TestWindowsProcess_AssignmentFailureReportsUnqueryableChild(t *testing.T) {
	t.Parallel()

	// Without PROCESS_QUERY_LIMITED_INFORMATION the real GetExitCodeProcess
	// call fails while TerminateProcess still succeeds.
	cmd, handle := startChildWithRights(t, []string{"-mode=sleep"}, windows.PROCESS_TERMINATE|windows.SYNCHRONIZE)
	p := &windowsProcess{cmd: cmd, process: handle}
	assignErr := errors.New("assign process to job object")
	startupErr := p.classifyAssignmentFailure(assignErr)
	assertChildExited(t, handle)

	adapter := &waitForProcessTestAdapter{startup: startupErr}
	result := waitForProcess(t.Context(), cmd, adapter, Result{}, time.Now(), time.Minute, false)
	if result.Kind != ChildFailure || !result.Cleanup.Attempted {
		t.Fatalf("kind = %q, cleanup attempted = %v, want child_failure and cleanup attempted", result.Kind, result.Cleanup.Attempted)
	}
	if !errors.Is(result.Cleanup.Err, assignErr) {
		t.Fatalf("cleanup error = %v, want the assignment failure", result.Cleanup.Err)
	}
	if !errors.Is(result.Cleanup.Err, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("cleanup error = %v, want the exit-code query failure", result.Cleanup.Err)
	}
}

// TestWindowsProcess_AssignmentFailureKillsLiveChild preserves the existing
// classification for a queryable, still-active child: the assignment failure is
// reported and the child is killed instead of surviving outside the job.
func TestWindowsProcess_AssignmentFailureKillsLiveChild(t *testing.T) {
	t.Parallel()

	cmd, handle := startChildWithRights(t, []string{"-mode=sleep"}, windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_TERMINATE|windows.SYNCHRONIZE)
	p := &windowsProcess{cmd: cmd, process: handle}
	assignErr := errors.New("assign process to job object")
	got := p.classifyAssignmentFailure(assignErr)
	if !errors.Is(got, assignErr) {
		t.Fatalf("startup cleanup error = %v, want the assignment failure", got)
	}
	if errors.Is(got, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("startup cleanup error = %v, want no exit-code query failure", got)
	}
	assertChildExited(t, handle)
}

func startChildWithRights(t *testing.T, args []string, rights uint32) (*exec.Cmd, windows.Handle) {
	t.Helper()
	cmd := exec.Command(buildHelper(t), args...)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	handle, err := windows.OpenProcess(rights, false, uint32(cmd.Process.Pid))
	if err != nil {
		t.Fatalf("open child process: %v", err)
	}
	t.Cleanup(func() { _ = windows.CloseHandle(handle) })
	return cmd, handle
}

func assertChildExited(t *testing.T, handle windows.Handle) {
	t.Helper()
	state, err := windows.WaitForSingleObject(handle, 10_000)
	if err != nil {
		t.Fatalf("wait for child: %v", err)
	}
	if state != windows.WAIT_OBJECT_0 {
		t.Fatalf("child state = %#x, want a terminated child", state)
	}
}
