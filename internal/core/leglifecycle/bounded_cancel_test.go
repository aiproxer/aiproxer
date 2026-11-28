package leglifecycle

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

type boundedCancelResult struct {
	res      CancelResult
	closeErr error
	elapsed  time.Duration
}

// runBoundedCancelAndClose keeps a regression from hanging the whole test
// binary when the bound is broken: the call runs in its own goroutine and the
// test fails at the guard instead of waiting for the package timeout.
func runBoundedCancelAndClose(
	t *testing.T,
	timeout time.Duration,
	cancelFn func(context.Context) CancelResult,
	closeFn func() error,
) boundedCancelResult {
	t.Helper()
	type outcome struct {
		res      CancelResult
		closeErr error
		elapsed  time.Duration
	}
	done := make(chan outcome, 1)
	go func() {
		start := time.Now()
		res, closeErr := BoundedCancelAndClose(context.Background(), timeout, cancelFn, closeFn, nil)
		done <- outcome{res: res, closeErr: closeErr, elapsed: time.Since(start)}
	}()
	select {
	case got := <-done:
		return boundedCancelResult(got)
	case <-time.After(2 * time.Second):
		t.Fatal("BoundedCancelAndClose hung past the bounded cancel budget")
		return boundedCancelResult{}
	}
}

// TestBoundedCancelAndClose_NonCooperativeCancelIsAbandoned pins that a Cancel
// which ignores its context and the transport close cannot hold the caller past
// the bound. The close still runs and owns transport release when Cancel
// eventually returns.
func TestBoundedCancelAndClose_NonCooperativeCancelIsAbandoned(t *testing.T) {
	t.Parallel()

	releaseCancel := make(chan struct{})
	t.Cleanup(func() { close(releaseCancel) })
	var closeCalls atomic.Int32

	got := runBoundedCancelAndClose(t, 60*time.Millisecond,
		func(context.Context) CancelResult {
			<-releaseCancel
			return CancelResult{Mode: CancelModeProvider}
		},
		func() error {
			closeCalls.Add(1)
			return nil
		},
	)

	if got.closeErr != nil {
		t.Fatalf("close error = %v, want nil", got.closeErr)
	}
	if !errors.Is(got.res.Err, ErrCleanupAbandoned) || got.res.Mode != CancelModeNone {
		t.Fatalf("unacknowledged cancel = %+v, want no physical mode and ErrCleanupAbandoned", got.res)
	}
	if !errors.Is(got.res.Err, context.DeadlineExceeded) {
		t.Fatalf("cancel error = %v, want context.DeadlineExceeded", got.res.Err)
	}
	if calls := closeCalls.Load(); calls != 1 {
		t.Fatalf("close calls = %d, want 1", calls)
	}
	if got.elapsed > time.Second {
		t.Fatalf("bounded cancel took %s, want a bound near 60ms + grace", got.elapsed)
	}
}

// TestBoundedCancelAndClose_NonCooperativeCloseIsAbandoned pins that a Close
// which never returns cannot hold the caller: the cancel is bounded too, and
// the still-running close keeps owning transport release.
func TestBoundedCancelAndClose_NonCooperativeCloseIsAbandoned(t *testing.T) {
	t.Parallel()

	closeStarted := make(chan struct{})
	releaseClose := make(chan struct{})
	t.Cleanup(func() { close(releaseClose) })

	got := runBoundedCancelAndClose(t, 60*time.Millisecond,
		func(context.Context) CancelResult {
			<-closeStarted
			<-releaseClose
			return CancelResult{Mode: CancelModeProvider}
		},
		func() error {
			close(closeStarted)
			<-releaseClose
			return errors.New("close failed after release")
		},
	)

	if got.closeErr != nil {
		t.Fatalf("close error = %v, want nil for an abandoned close", got.closeErr)
	}
	if !errors.Is(got.res.Err, ErrCleanupAbandoned) {
		t.Fatalf("cancel error = %v, want ErrCleanupAbandoned", got.res.Err)
	}
	if got.elapsed > time.Second {
		t.Fatalf("bounded cancel took %s, want a bound near 60ms + grace", got.elapsed)
	}
}

// TestBoundedCancelAndClose_CooperativeCloseStillReturnsItsError keeps the
// explicit close failure contract for a close that returns inside the bound.
func TestBoundedCancelAndClose_CooperativeCloseStillReturnsItsError(t *testing.T) {
	t.Parallel()

	closeErrWant := errors.New("close failed")
	got := runBoundedCancelAndClose(t, time.Second,
		func(context.Context) CancelResult {
			return CancelResult{Mode: CancelModeProvider}
		},
		func() error { return closeErrWant },
	)

	if !errors.Is(got.closeErr, closeErrWant) {
		t.Fatalf("close error = %v, want %v", got.closeErr, closeErrWant)
	}
	if got.res.Err != nil {
		t.Fatalf("cancel error = %v, want nil", got.res.Err)
	}
}
