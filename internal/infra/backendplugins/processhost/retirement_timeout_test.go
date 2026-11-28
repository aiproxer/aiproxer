package processhost

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/aiproxer/aiproxer/internal/core/safety"
)

func TestHost_IncompleteTeardownRetainsGeneration(t *testing.T) {
	for _, slowReap := range []bool{false, true} {
		name := "blocked diagnostic reader"
		if slowReap {
			name = "blocked process reap"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pipe := &faultyProcessPipe{
					fault: "close_before_unblock", ready: make(chan struct{}),
					closed: make(chan struct{}), reading: make(chan struct{}),
				}
				reapReady, unblockReap := make(chan struct{}), make(chan struct{})
				var unblockOnce sync.Once
				unblock := func() { unblockOnce.Do(func() { close(unblockReap) }) }
				defer unblock()
				defer pipe.releaseReader()
				launcher := &retirementFaultLauncher{pipe: pipe, reapReady: reapReady, unblockReap: unblockReap}
				if !slowReap {
					unblock()
				}
				want := errPipeDrainIncomplete
				if slowReap {
					want = errConnectorReapIncomplete
				}
				h := NewHost(Config{Launcher: launcher, Channel: &TestChannel{}})
				req := ownershipRequest(ProcessModelPerInstance)
				old := activateOwner(t, h, req)
				<-pipe.reading
				if err := h.InvalidateProcessGeneration(old.Generation); !errors.Is(err, want) {
					t.Fatalf("first invalidation: %v, want %v", err, want)
				}
				<-reapReady
				// A replacement under the same key can serve while ownership of
				// the old process and its drain is retained.
				current := activateOwner(t, h, req)
				if current.Generation == old.Generation {
					t.Fatal("reused generation with unconfirmed cleanup")
				}
				if err := h.InvalidateProcessGeneration(old.Generation); !errors.Is(err, want) {
					t.Errorf("second invalidation falsely confirmed cleanup: %v, want %v", err, want)
				}
				if err := old.Cleanup(); !errors.Is(err, want) {
					t.Errorf("old activation cleanup falsely confirmed retirement: %v, want %v", err, want)
				}
				if again := activateOwner(t, h, req); again.Generation != current.Generation {
					t.Fatal("retiring generation disturbed the replacement")
				}
				if err := h.Close(); !errors.Is(err, want) {
					t.Errorf("host Close falsely confirmed cleanup: %v, want %v", err, want)
				}

				unblock()
				pipe.releaseReader()
				synctest.Wait()
				if err := h.Close(); err != nil {
					t.Fatalf("host Close after physical completion: %v", err)
				}
				if err := h.InvalidateProcessGeneration(old.Generation); err != nil {
					t.Fatalf("confirmed retirement did not clear incomplete outcome: %v", err)
				}
				if got := launcher.reapCalls.Load(); got != 1 {
					t.Fatalf("old process reaped %d times, want 1", got)
				}
			})
		})
	}
}

func TestHost_IncompleteRejectedLaunchRetainsGeneration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pipe := &faultyProcessPipe{
			fault: "close_before_unblock", ready: make(chan struct{}),
			closed: make(chan struct{}), reading: make(chan struct{}),
		}
		defer pipe.releaseReader()
		unblockReap := make(chan struct{})
		close(unblockReap)
		launcher := &retirementFaultLauncher{pipe: pipe, reapReady: make(chan struct{}), unblockReap: unblockReap}
		h := NewHost(Config{Launcher: launcher, Channel: &TestChannel{StaleGen: true}})
		if _, err := h.Activate(t.Context(), ownershipRequest(ProcessModelPerInstance)); !errors.Is(err, ReasonStaleGeneration) ||
			!errors.Is(err, errPipeDrainIncomplete) {
			t.Fatalf("rejected launch did not preserve refusal and incomplete teardown: %v", err)
		}
		if err := h.Close(); !errors.Is(err, errPipeDrainIncomplete) {
			t.Fatalf("host Close forgot unpublished retirement: %v", err)
		}
		pipe.releaseReader()
		synctest.Wait()
		if err := h.Close(); err != nil {
			t.Fatalf("host Close after unpublished physical completion: %v", err)
		}
		if got := launcher.reapCalls.Load(); got != 1 {
			t.Fatalf("rejected process reaped %d times, want 1", got)
		}
	})
}

func TestHost_UnconfirmedProcessCloseRemainsOwned(t *testing.T) {
	const private = "private process close diagnostic"
	for _, fail := range []func() error{
		func() error { return errors.New(private) },
		func() error { panic(private) },
	} {
		h := NewHost(Config{
			Launcher: &retirementFaultLauncher{
				reapReady: make(chan struct{}), closeFailure: fail,
			},
			Channel: &TestChannel{},
		})
		old := activateOwner(t, h, ownershipRequest(ProcessModelPerInstance))
		assertIncomplete := func(err error) {
			t.Helper()
			if !errors.Is(err, errConnectorReapIncomplete) || strings.Contains(err.Error(), private) {
				t.Fatalf("expected safe unconfirmed reap: %v", err)
			}
		}
		assertIncomplete(h.InvalidateProcessGeneration(old.Generation))
		assertIncomplete(h.Close())
	}
}

func TestHost_DuplicateInvocationSeesRecordedRetirement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pipe := &faultyProcessPipe{
			fault: "close_before_unblock", ready: make(chan struct{}),
			closed: make(chan struct{}), reading: make(chan struct{}),
		}
		defer pipe.releaseReader()
		reapReady, unblockReap := make(chan struct{}), make(chan struct{})
		close(unblockReap)
		launcher := &retirementFaultLauncher{pipe: pipe, reapReady: reapReady, unblockReap: unblockReap}
		h := NewHost(Config{Launcher: launcher, Channel: &TestChannel{}})
		req := ownershipRequest(ProcessModelPerInstance)
		old := activateOwner(t, h, req)
		<-pipe.reading

		firstErr := make(chan error, 1)
		go func() { firstErr <- h.InvalidateProcessGeneration(old.Generation) }()
		// The first reaper is now inside its bounded wait, before it has
		// recorded any outcome.
		synctest.Wait()
		// A second caller arriving during that wait must observe the recorded
		// outcome rather than a stale success.
		if err := old.Cleanup(); !errors.Is(err, errPipeDrainIncomplete) {
			t.Fatalf("duplicate caller confirmed an incomplete retirement: %v", err)
		}
		if err := <-firstErr; !errors.Is(err, errPipeDrainIncomplete) {
			t.Fatalf("first caller: %v, want %v", err, errPipeDrainIncomplete)
		}

		pipe.releaseReader()
		synctest.Wait()
		if err := h.Close(); err != nil {
			t.Fatalf("host Close after physical completion: %v", err)
		}
		if err := h.InvalidateProcessGeneration(old.Generation); err != nil {
			t.Fatalf("confirmed retirement did not clear the incomplete outcome: %v", err)
		}
		if got := launcher.reapCalls.Load(); got != 1 {
			t.Fatalf("connector reaped %d times, want 1", got)
		}
	})
}

func TestHost_NonCooperativeProcessDoesNotBlockCallers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		unblockReap := make(chan struct{})
		launcher := &retirementFaultLauncher{reapReady: make(chan struct{}), unblockReap: unblockReap}
		h := NewHost(Config{Launcher: launcher, Channel: &TestChannel{}})
		old := activateOwner(t, h, ownershipRequest(ProcessModelPerInstance))

		// The connector never returns from Close. Teardown still hands the
		// caller an explicit bounded result instead of joining it forever.
		if err := h.InvalidateProcessGeneration(old.Generation); !errors.Is(err, errConnectorReapIncomplete) {
			t.Fatalf("caller was not bounded by the non-cooperative process: %v", err)
		}
		if err := old.Cleanup(); !errors.Is(err, errConnectorReapIncomplete) {
			t.Fatalf("activation cleanup confirmed an uncollected process: %v", err)
		}
		if err := h.Close(); !errors.Is(err, errConnectorReapIncomplete) {
			t.Fatalf("host Close did not report the retained retirement: %v", err)
		}

		close(unblockReap)
		synctest.Wait()
		if err := h.Close(); err != nil {
			t.Fatalf("host Close after physical completion: %v", err)
		}
		if got := launcher.reapCalls.Load(); got != 1 {
			t.Fatalf("connector reaped %d times, want 1", got)
		}
	})
}

type retirementFaultLauncher struct {
	closeFailure func() error
	pipe         *faultyProcessPipe
	reapReady    chan struct{}
	unblockReap  <-chan struct{}
	reapCalls    atomic.Int32
}

func (l *retirementFaultLauncher) Launch(ctx context.Context, spec LaunchSpec) (Process, error) {
	base := &TestLauncher{}
	if spec.Generation != 1 {
		return base.Launch(ctx, spec)
	}
	if l.pipe != nil {
		base.StderrReader = l.pipe
	}
	proc, err := base.Launch(ctx, spec)
	if err != nil {
		return nil, err
	}
	return retirementFaultProcess{Process: proc, fault: l}, nil
}

type retirementFaultProcess struct {
	Process
	fault *retirementFaultLauncher
}

func (p retirementFaultProcess) Close() error {
	p.fault.reapCalls.Add(1)
	close(p.fault.reapReady)
	if p.fault.closeFailure != nil {
		return p.fault.closeFailure()
	}
	<-p.fault.unblockReap
	return p.Wait()
}

type uninspectableReapError struct{}

func (uninspectableReapError) Error() string { return "unconfirmed reap" }
func (uninspectableReapError) As(any) bool   { panic("reap error matcher fault") }

type uninspectableReapProcess struct {
	Process
	waits int
}

func (*uninspectableReapProcess) Close() error { return uninspectableReapError{} }

func (p *uninspectableReapProcess) Wait() error {
	p.waits++
	return nil
}

func TestRetireContainsReapErrorMatchingPanic(t *testing.T) {
	t.Parallel()
	proc := &uninspectableReapProcess{}
	var drain *pipeDrain
	completed := make(chan struct{})
	err := drain.retire(proc, false, func() { close(completed) })
	if !errors.Is(err, errConnectorReapIncomplete) {
		t.Fatalf("retire did not report the unconfirmed collection: %v", err)
	}
	if pe, ok := errors.AsType[*safety.PanicError](err); !ok || pe.Operation() != "connector_reap" {
		t.Fatalf("retire lost the classified matcher failure: %v", err)
	}
	if proc.waits != 1 {
		t.Fatalf("fallback wait ran %d times, want 1", proc.waits)
	}
	select {
	case <-completed:
		t.Fatal("retirement completed without a confirmed reap")
	default:
	}
}
