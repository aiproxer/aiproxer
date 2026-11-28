package taskrunner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"
)

type waitForProcessTestAdapter struct {
	process *os.Process
	startup error
	cleanup error
}

func (a *waitForProcessTestAdapter) start() error { return nil }

func (a *waitForProcessTestAdapter) startupCleanupError() error { return a.startup }

func (a *waitForProcessTestAdapter) kill() error {
	if err := a.process.Kill(); err != nil {
		return errors.Join(a.cleanup, err)
	}
	return a.cleanup
}

func (a *waitForProcessTestAdapter) killGroup() error { return nil }

func (a *waitForProcessTestAdapter) accounting() (ProcessAccounting, error) {
	return ProcessAccounting{}, nil
}

func (a *waitForProcessTestAdapter) close() error { return nil }

func runCanceledProcess(t *testing.T, killErr error) (Result, error) {
	t.Helper()
	cmd := exec.Command(buildHelper(t), "-mode=sleep")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	startupErr := errors.New("startup cleanup failed")
	adapter := &waitForProcessTestAdapter{process: cmd.Process, startup: startupErr, cleanup: killErr}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return waitForProcess(ctx, cmd, adapter, Result{}, time.Now(), time.Minute, false), startupErr
}

func TestWaitForProcess_CancellationPreservesStartupCleanupAfterSuccessfulKill(t *testing.T) {
	t.Parallel()

	result, startupErr := runCanceledProcess(t, nil)

	if result.Kind != DeadlineExceeded {
		t.Fatalf("kind = %q, want deadline_exceeded", result.Kind)
	}
	if result.Cleanup.Err == nil {
		t.Fatal("cleanup error = nil, want startup cleanup error")
	}
	if !errors.Is(result.Cleanup.Err, startupErr) {
		t.Fatalf("cleanup error = %v, want startup cleanup error", result.Cleanup.Err)
	}
}

func TestWaitForProcess_CancellationJoinsStartupAndKillCleanupErrors(t *testing.T) {
	t.Parallel()

	killErr := errors.New("kill cleanup failed")
	result, startupErr := runCanceledProcess(t, killErr)

	if result.Kind != DeadlineExceeded {
		t.Fatalf("kind = %q, want deadline_exceeded", result.Kind)
	}
	if !errors.Is(result.Cleanup.Err, killErr) {
		t.Fatalf("cleanup error = %v, want kill cleanup error", result.Cleanup.Err)
	}
	if !errors.Is(result.Cleanup.Err, startupErr) {
		t.Fatalf("cleanup error = %v, want startup cleanup error", result.Cleanup.Err)
	}
}
