package auxreq_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/auxreq"
	"github.com/aiproxer/aiproxer/internal/core/execctx"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/auxiliary"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/genpin"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/stretchr/testify/require"
)

const (
	auxPanicSecret = "aux-scheduler-panic-secret-NEVER-IN-ERROR"

	auxExecutionOperation  = "aux_background_execution"
	auxPinReleaseOperation = "aux_background_pin_release"
	auxFinishOperation     = "aux_background_finish"
)

type panicReleasePin struct {
	payload  string
	releases atomic.Int32
}

func (p *panicReleasePin) Kind() genpin.Kind { return genpin.KindAsync }

func (p *panicReleasePin) Release() {
	p.releases.Add(1)
	panic(p.payload)
}

type panicPinRetainer struct {
	pin   *panicReleasePin
	allow atomic.Bool
}

func (r *panicPinRetainer) RuntimeInstanceID() string   { return "panic-instance" }
func (r *panicPinRetainer) RuntimeGenerationID() string { return "panic-generation" }

func (r *panicPinRetainer) Retain(kind genpin.Kind) (genpin.Pin, bool) {
	if kind != genpin.KindAsync || !r.allow.Load() {
		return nil, false
	}
	return r.pin, true
}

// panickingDeadlineContext makes the first deadline inspection panic. The
// scheduler installs the job execution context inside its worker, so this is a
// deterministic setup-boundary panic that is not caused by the runner.
type panickingDeadlineContext struct {
	context.Context
	once    sync.Once
	payload string
}

func (c *panickingDeadlineContext) Deadline() (time.Time, bool) {
	c.once.Do(func() { panic(c.payload) })
	return c.Context.Deadline()
}

// armedPanicClock panics on the first clock read after arm is called. The
// scheduler reads its clock when it publishes a terminal result, so this is a
// finish-boundary panic after an otherwise successful execution.
type armedPanicClock struct {
	armed   atomic.Bool
	payload string
}

func (c *armedPanicClock) arm() { c.armed.Store(true) }

func (c *armedPanicClock) Now() time.Time {
	if c.armed.CompareAndSwap(true, false) {
		panic(c.payload)
	}
	return time.Now()
}

type armingReceiptRunner struct {
	arm     func()
	receipt execctx.ExecutionReceipt
	calls   atomic.Int32
}

func (r *armingReceiptRunner) Execute(ctx context.Context, call *aipapi.Call) (aipapi.EventStream, error) {
	stream, _, err := r.ExecuteWithReceipt(ctx, call)
	return stream, err
}

func (r *armingReceiptRunner) ExecuteWithReceipt(context.Context, *aipapi.Call) (aipapi.EventStream, execctx.ExecutionReceipt, error) {
	if r.calls.Add(1) == 1 {
		r.arm()
	}
	return finishedStream(), r.receipt, nil
}

func awaitAuxJob(t *testing.T, s *auxreq.BackgroundScheduler, id auxiliary.JobID) (aipapi.Collected, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return s.Await(ctx, id)
}

// requireAuxPanicError asserts a bounded, typed panic classification without
// ever printing the injected payload.
func requireAuxPanicError(t *testing.T, err error, operation string) {
	t.Helper()
	require.Error(t, err)
	var pe *safety.PanicError
	require.ErrorAs(t, err, &pe)
	require.Equal(t, safety.BoundaryWorker, pe.Boundary())
	require.Equal(t, operation, pe.Operation())
	if strings.Contains(err.Error(), auxPanicSecret) {
		t.Fatal("raw panic payload leaked into the terminal error")
	}
	if strings.Contains(fmt.Sprintf("%+v", err), auxPanicSecret) {
		t.Fatal("raw panic payload leaked into the formatted terminal error")
	}
}

// TestBackgroundSchedulerPanicContainmentProcessSurvives injects panics into
// every auxiliary scheduler boundary in a child process, then proves in that
// child that each affected job reached a typed terminal state, released its
// generation pin once and did not stop later work. The parent fails if the
// child dies, hangs, or leaks the raw panic payload.
func TestBackgroundSchedulerPanicContainmentProcessSurvives(t *testing.T) {
	const childEnv = "AIP_AUX_PANIC_CONTAINMENT_CHILD"
	if os.Getenv(childEnv) == "" {
		ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0],
			"-test.run=^TestBackgroundSchedulerPanicContainmentProcessSurvives$", "-test.v")
		cmd.Env = append(os.Environ(), childEnv+"=1")
		out, err := cmd.CombinedOutput()
		redacted := strings.ReplaceAll(string(out), auxPanicSecret, "[REDACTED]")
		if err != nil {
			t.Fatalf("auxiliary scheduler panic escaped containment: %v\n%s", err, redacted)
		}
		if bytes.Contains(out, []byte(auxPanicSecret)) {
			t.Fatalf("raw panic payload reached process output:\n%s", redacted)
		}
		return
	}

	t.Run("runner panic", testAuxRunnerPanicBoundary)
	t.Run("setup panic", testAuxSetupPanicBoundary)
	t.Run("pin release panic", testAuxPinReleasePanicBoundary)
	t.Run("finish panic", func(t *testing.T) { synctest.Test(t, testAuxFinishPanicBoundary) })
	t.Run("expiry panic", testAuxExpiryPanicBoundary)
	t.Run("expiry races execution", testAuxExpiryRacesExecution)
	t.Run("expiry races forget", testAuxExpiryRacesForget)
	t.Run("shutdown drain panic", testAuxShutdownDrainPanic)
	t.Run("collection panic retains receipt", testAuxCollectionReceipt)
	t.Run("coalescing context panic", testAuxCoalescingContextPanic)
	t.Run("rollback panic", testAuxRollbackPanic)
	t.Run("forget and close during expiry cleanup", testAuxForgetAndCloseDuringExpiry)
}

func testAuxRunnerPanicBoundary(t *testing.T) {
	panicPin := &countingRetainer{pin: &countingPin{}}
	panicPin.allow.Store(true)
	panicCtx := genpin.WithRetainer(scope.WithScope(context.Background(), scope.PrincipalScopeView{
		PrincipalID: scope.Known("principal-that-panics"),
	}), panicPin)
	healthyPin := &countingRetainer{pin: &countingPin{}}
	healthyPin.allow.Store(true)
	healthyCtx := genpin.WithRetainer(scope.WithScope(context.Background(), scope.PrincipalScopeView{
		PrincipalID: scope.Known("principal-that-continues"),
	}), healthyPin)

	var calls, panicked, healthy atomic.Int32
	s := newBackground(context.Background(), t, func() auxreq.ExecutorRunner {
		return backgroundRunner(func(ctx context.Context, _ *aipapi.Call) (aipapi.EventStream, error) {
			view, ok := scope.ScopeFromContext(ctx)
			require.True(t, ok, "the worker must preserve per-principal attribution")
			switch calls.Add(1) {
			case 1:
				panicked.Store(1)
				require.Equal(t, "principal-that-panics", view.PrincipalID.String())
				panic(auxPanicSecret)
			default:
				healthy.Store(1)
				require.Equal(t, "principal-that-continues", view.PrincipalID.String())
				return finishedStream(), nil
			}
		})
	}, auxreq.SchedulerConfig{Workers: 1, QueueCapacity: 2})

	panickingID, err := s.SubmitCollect(panicCtx, backgroundRequest(), auxiliary.SubmitOptions{CoalesceKey: "runner-panic"})
	require.NoError(t, err)
	collected, err := awaitAuxJob(t, s, panickingID)
	requireAuxPanicError(t, err, auxExecutionOperation)
	require.False(t, collected.FinishReceived, "a failed job must not publish a successful result")
	require.EqualValues(t, 1, panicPin.pin.releases.Load())
	require.EqualValues(t, 1, panicked.Load())

	poll, pollErr := s.Poll(context.Background(), panickingID)
	require.NoError(t, pollErr)
	require.Equal(t, auxiliary.PollFailed, poll.State)
	requireAuxPanicError(t, poll.Err, auxExecutionOperation)

	_, err = s.Await(context.Background(), panickingID)
	requireAuxPanicError(t, err, auxExecutionOperation)
	require.EqualValues(t, 1, panicPin.pin.releases.Load(), "the pin must be released exactly once")

	healthyID, err := s.SubmitCollect(healthyCtx, backgroundRequest(), auxiliary.SubmitOptions{CoalesceKey: "runner-healthy"})
	require.NoError(t, err)
	healthyResult, err := awaitAuxJob(t, s, healthyID)
	require.NoError(t, err)
	require.True(t, healthyResult.FinishReceived)
	require.EqualValues(t, 1, healthy.Load())
	require.EqualValues(t, 1, healthyPin.pin.releases.Load())
}

func testAuxSetupPanicBoundary(t *testing.T) {
	root := &panickingDeadlineContext{Context: context.Background(), payload: auxPanicSecret}
	panicPin := &countingRetainer{pin: &countingPin{}}
	panicPin.allow.Store(true)
	panicCtx := genpin.WithRetainer(scope.WithScope(context.Background(), scope.PrincipalScopeView{
		PrincipalID: scope.Known("principal-with-broken-setup"),
	}), panicPin)
	healthyPin := &countingRetainer{pin: &countingPin{}}
	healthyPin.allow.Store(true)
	healthyCtx := genpin.WithRetainer(scope.WithScope(context.Background(), scope.PrincipalScopeView{
		PrincipalID: scope.Known("principal-after-setup-panic"),
	}), healthyPin)

	var calls atomic.Int32
	s := newBackground(root, t, func() auxreq.ExecutorRunner {
		return backgroundRunner(func(ctx context.Context, _ *aipapi.Call) (aipapi.EventStream, error) {
			if calls.Add(1) > 1 {
				view, ok := scope.ScopeFromContext(ctx)
				require.True(t, ok)
				require.Equal(t, "principal-after-setup-panic", view.PrincipalID.String())
			}
			return finishedStream(), nil
		})
	}, auxreq.SchedulerConfig{Workers: 1, QueueCapacity: 2})

	brokenID, err := s.SubmitCollect(panicCtx, backgroundRequest(), auxiliary.SubmitOptions{CoalesceKey: "setup-panic"})
	require.NoError(t, err)
	collected, err := awaitAuxJob(t, s, brokenID)
	requireAuxPanicError(t, err, auxExecutionOperation)
	require.False(t, collected.FinishReceived)
	require.EqualValues(t, 1, panicPin.pin.releases.Load())

	healthyID, err := s.SubmitCollect(healthyCtx, backgroundRequest(), auxiliary.SubmitOptions{CoalesceKey: "setup-healthy"})
	require.NoError(t, err)
	healthyResult, err := awaitAuxJob(t, s, healthyID)
	require.NoError(t, err)
	require.True(t, healthyResult.FinishReceived)
	require.EqualValues(t, 1, healthyPin.pin.releases.Load())
}

func testAuxPinReleasePanicBoundary(t *testing.T) {
	pin := &panicReleasePin{payload: auxPanicSecret}
	ret := &panicPinRetainer{pin: pin}
	ret.allow.Store(true)
	ctx := genpin.WithRetainer(context.Background(), ret)
	healthyPin := &countingRetainer{pin: &countingPin{}}
	healthyPin.allow.Store(true)
	healthyCtx := genpin.WithRetainer(context.Background(), healthyPin)

	s := newBackground(context.Background(), t, func() auxreq.ExecutorRunner {
		return &receiptRunner{receipt: receiptFixture()}
	}, auxreq.SchedulerConfig{Workers: 1, QueueCapacity: 2})

	id, err := s.SubmitCollect(ctx, backgroundRequest(), auxiliary.SubmitOptions{CoalesceKey: "pin-release-panic"})
	require.NoError(t, err)
	collected, receipt, err := s.AwaitWithReceipt(context.Background(), id)
	requireAuxPanicError(t, err, auxPinReleaseOperation)
	require.False(t, collected.FinishReceived, "a cleanup failure must not surface a successful result")
	require.Equal(t, receiptFixture(), receipt.Execution, "the host receipt must survive a cleanup failure")
	require.EqualValues(t, 1, pin.releases.Load())

	poll, pollErr := s.Poll(context.Background(), id)
	require.NoError(t, pollErr)
	require.Equal(t, auxiliary.PollFailed, poll.State)
	requireAuxPanicError(t, poll.Err, auxPinReleaseOperation)

	healthyID, err := s.SubmitCollect(healthyCtx, backgroundRequest(), auxiliary.SubmitOptions{CoalesceKey: "pin-release-healthy"})
	require.NoError(t, err)
	healthyResult, err := awaitAuxJob(t, s, healthyID)
	require.NoError(t, err)
	require.True(t, healthyResult.FinishReceived)
	require.EqualValues(t, 1, healthyPin.pin.releases.Load())
	require.EqualValues(t, 1, pin.releases.Load(), "the failed pin must not be retried or double-released")
}

func testAuxFinishPanicBoundary(t *testing.T) {
	clock := &armedPanicClock{payload: auxPanicSecret}
	pin := &countingRetainer{pin: &countingPin{}}
	pin.allow.Store(true)
	ctx := genpin.WithRetainer(context.Background(), pin)
	healthyPin := &countingRetainer{pin: &countingPin{}}
	healthyPin.allow.Store(true)
	healthyCtx := genpin.WithRetainer(context.Background(), healthyPin)

	runner := &armingReceiptRunner{arm: clock.arm, receipt: receiptFixture()}
	s := newBackground(context.Background(), t, func() auxreq.ExecutorRunner {
		return runner
	}, auxreq.SchedulerConfig{Workers: 1, QueueCapacity: 2, Now: clock.Now})

	id, err := s.SubmitCollect(ctx, backgroundRequest(), auxiliary.SubmitOptions{CoalesceKey: "finish-panic"})
	require.NoError(t, err)
	synctest.Wait()
	collected, receipt, err := s.AwaitWithReceipt(context.Background(), id)
	requireAuxPanicError(t, err, auxFinishOperation)
	require.False(t, collected.FinishReceived)
	require.Equal(t, receiptFixture(), receipt.Execution, "the host receipt must survive a finish failure")
	require.EqualValues(t, 1, pin.pin.releases.Load())

	healthyID, err := s.SubmitCollect(healthyCtx, backgroundRequest(), auxiliary.SubmitOptions{CoalesceKey: "finish-healthy"})
	require.NoError(t, err)
	healthyResult, err := awaitAuxJob(t, s, healthyID)
	require.NoError(t, err)
	require.True(t, healthyResult.FinishReceived)
	require.EqualValues(t, 1, healthyPin.pin.releases.Load())
}

func testAuxExpiryPanicBoundary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		blockerPin := &countingRetainer{pin: &countingPin{}}
		blockerPin.allow.Store(true)
		blockerCtx := genpin.WithRetainer(context.Background(), blockerPin)
		expiringPin := &panicReleasePin{payload: auxPanicSecret}
		expiringRet := &panicPinRetainer{pin: expiringPin}
		expiringRet.allow.Store(true)
		expiringCtx := genpin.WithRetainer(context.Background(), expiringRet)

		var calls atomic.Int32
		s := newBackground(context.Background(), t, func() auxreq.ExecutorRunner {
			return backgroundRunner(func(ctx context.Context, _ *aipapi.Call) (aipapi.EventStream, error) {
				calls.Add(1)
				select {
				case <-release:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return finishedStream(), nil
			})
		}, auxreq.SchedulerConfig{Workers: 1, QueueCapacity: 2})

		blockerID, err := s.SubmitCollect(blockerCtx, backgroundRequest(), auxiliary.SubmitOptions{CoalesceKey: "expiry-blocker"})
		require.NoError(t, err)
		synctest.Wait()
		expiringID, err := s.SubmitCollect(expiringCtx, backgroundRequest(), auxiliary.SubmitOptions{
			CoalesceKey: "expiry-panic",
			Deadline:    time.Now().Add(time.Second),
			Timeout:     time.Hour,
		})
		require.NoError(t, err)

		_, err = s.Await(context.Background(), expiringID)
		requireAuxPanicError(t, err, auxPinReleaseOperation)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.EqualValues(t, 1, expiringPin.releases.Load())
		require.EqualValues(t, 1, calls.Load(), "an expired queued job must not reach the runner")

		close(release)
		_, err = s.Await(context.Background(), blockerID)
		require.NoError(t, err)
		require.EqualValues(t, 1, blockerPin.pin.releases.Load())

		afterID, err := s.SubmitCollect(context.Background(), backgroundRequest(), auxiliary.SubmitOptions{CoalesceKey: "expiry-after"})
		require.NoError(t, err)
		afterResult, err := s.Await(context.Background(), afterID)
		require.NoError(t, err)
		require.True(t, afterResult.FinishReceived)
		synctest.Wait()
	})
}

func testAuxExpiryRacesExecution(t *testing.T) {
	t.Run("worker claims first", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			expiringPin := &panicReleasePin{payload: auxPanicSecret}
			ret := &panicPinRetainer{pin: expiringPin}
			ret.allow.Store(true)
			ctx := genpin.WithRetainer(context.Background(), ret)
			started := make(chan struct{}, 1)
			var calls atomic.Int32
			s := newBackground(context.Background(), t, func() auxreq.ExecutorRunner {
				return backgroundRunner(func(ctx context.Context, _ *aipapi.Call) (aipapi.EventStream, error) {
					calls.Add(1)
					started <- struct{}{}
					<-ctx.Done()
					return nil, ctx.Err()
				})
			}, auxreq.SchedulerConfig{Workers: 1, QueueCapacity: 1})

			id, err := s.SubmitCollect(ctx, backgroundRequest(), auxiliary.SubmitOptions{
				CoalesceKey: "expiry-worker-wins",
				Deadline:    time.Now().Add(time.Second),
				Timeout:     time.Hour,
			})
			require.NoError(t, err)
			<-started

			_, err = s.Await(context.Background(), id)
			requireAuxPanicError(t, err, auxPinReleaseOperation)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.EqualValues(t, 1, expiringPin.releases.Load())
			require.EqualValues(t, 1, calls.Load())
			synctest.Wait()
		})
	})

	t.Run("expiry claims first", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			release := make(chan struct{})
			blockerPin := &countingRetainer{pin: &countingPin{}}
			blockerPin.allow.Store(true)
			blockerCtx := genpin.WithRetainer(context.Background(), blockerPin)
			expiringPin := &panicReleasePin{payload: auxPanicSecret}
			ret := &panicPinRetainer{pin: expiringPin}
			ret.allow.Store(true)
			expiringCtx := genpin.WithRetainer(context.Background(), ret)
			var calls atomic.Int32
			s := newBackground(context.Background(), t, func() auxreq.ExecutorRunner {
				return backgroundRunner(func(ctx context.Context, _ *aipapi.Call) (aipapi.EventStream, error) {
					calls.Add(1)
					select {
					case <-release:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
					return finishedStream(), nil
				})
			}, auxreq.SchedulerConfig{Workers: 1, QueueCapacity: 2})

			blockerID, err := s.SubmitCollect(blockerCtx, backgroundRequest(), auxiliary.SubmitOptions{CoalesceKey: "expiry-race-blocker"})
			require.NoError(t, err)
			synctest.Wait()
			id, err := s.SubmitCollect(expiringCtx, backgroundRequest(), auxiliary.SubmitOptions{
				CoalesceKey: "expiry-claims-first",
				Deadline:    time.Now().Add(time.Second),
				Timeout:     time.Hour,
			})
			require.NoError(t, err)

			_, err = s.Await(context.Background(), id)
			requireAuxPanicError(t, err, auxPinReleaseOperation)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			close(release)
			_, err = s.Await(context.Background(), blockerID)
			require.NoError(t, err)
			require.EqualValues(t, 1, expiringPin.releases.Load())
			require.EqualValues(t, 1, calls.Load(), "the worker must keep ownership of the blocker only")
			synctest.Wait()
		})
	})
}

func testAuxExpiryRacesForget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		blockerPin := &countingRetainer{pin: &countingPin{}}
		blockerPin.allow.Store(true)
		blockerCtx := genpin.WithRetainer(context.Background(), blockerPin)
		forgottenPin := &countingRetainer{pin: &countingPin{}}
		forgottenPin.allow.Store(true)
		forgottenCtx := genpin.WithRetainer(context.Background(), forgottenPin)
		var calls atomic.Int32
		s := newBackground(context.Background(), t, func() auxreq.ExecutorRunner {
			return backgroundRunner(func(ctx context.Context, _ *aipapi.Call) (aipapi.EventStream, error) {
				calls.Add(1)
				select {
				case <-release:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return finishedStream(), nil
			})
		}, auxreq.SchedulerConfig{Workers: 1, QueueCapacity: 2})

		blockerID, err := s.SubmitCollect(blockerCtx, backgroundRequest(), auxiliary.SubmitOptions{CoalesceKey: "forget-blocker"})
		require.NoError(t, err)
		synctest.Wait()
		id, err := s.SubmitCollect(forgottenCtx, backgroundRequest(), auxiliary.SubmitOptions{
			CoalesceKey: "expiry-forget",
			Deadline:    time.Now().Add(time.Second),
			Timeout:     time.Hour,
		})
		require.NoError(t, err)

		awaited := make(chan error, 1)
		go func() {
			_, awaitErr := s.Await(context.Background(), id)
			awaited <- awaitErr
		}()
		synctest.Wait()
		s.Forget(id)
		require.ErrorIs(t, <-awaited, auxreq.ErrJobNotFound)
		require.EqualValues(t, 1, forgottenPin.pin.releases.Load())

		poll, pollErr := s.Poll(context.Background(), id)
		require.NoError(t, pollErr)
		require.Equal(t, auxiliary.PollNotFound, poll.State)

		close(release)
		_, err = s.Await(context.Background(), blockerID)
		require.NoError(t, err)
		require.EqualValues(t, 1, calls.Load(), "the forgotten queued job must not reach the runner")
		synctest.Wait()
	})
}

func testAuxShutdownDrainPanic(t *testing.T) {
	started := make(chan struct{}, 1)
	blockerPin := &countingRetainer{pin: &countingPin{}}
	blockerPin.allow.Store(true)
	blockerCtx := genpin.WithRetainer(context.Background(), blockerPin)
	drainedPin := &panicReleasePin{payload: auxPanicSecret}
	ret := &panicPinRetainer{pin: drainedPin}
	ret.allow.Store(true)
	drainedCtx := genpin.WithRetainer(context.Background(), ret)

	var calls atomic.Int32
	s := newBackground(context.Background(), t, func() auxreq.ExecutorRunner {
		return backgroundRunner(func(ctx context.Context, _ *aipapi.Call) (aipapi.EventStream, error) {
			if calls.Add(1) == 1 {
				started <- struct{}{}
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return finishedStream(), nil
		})
	}, auxreq.SchedulerConfig{Workers: 1, QueueCapacity: 2})

	blockerID, err := s.SubmitCollect(blockerCtx, backgroundRequest(), auxiliary.SubmitOptions{CoalesceKey: "drain-blocker"})
	require.NoError(t, err)
	<-started
	drainedID, err := s.SubmitCollect(drainedCtx, backgroundRequest(), auxiliary.SubmitOptions{CoalesceKey: "drain-panic"})
	require.NoError(t, err)

	require.NoError(t, s.Close(), "a cleanup panic must not escape the shutdown drain")
	require.EqualValues(t, 1, drainedPin.releases.Load())

	_, err = s.Await(context.Background(), drainedID)
	requireAuxPanicError(t, err, auxPinReleaseOperation)
	require.ErrorIs(t, err, auxreq.ErrSchedulerClosed)

	poll, pollErr := s.Poll(context.Background(), drainedID)
	require.NoError(t, pollErr)
	require.Equal(t, auxiliary.PollFailed, poll.State)
	requireAuxPanicError(t, poll.Err, auxPinReleaseOperation)

	_, err = s.Await(context.Background(), blockerID)
	require.Error(t, err, "the canceled worker's job must reach a terminal state")
	require.EqualValues(t, 1, blockerPin.pin.releases.Load())
	require.EqualValues(t, 1, drainedPin.releases.Load(), "the drained pin must not be released twice")
}
