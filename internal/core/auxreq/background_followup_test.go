package auxreq_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/auxreq"
	"github.com/aiproxer/aiproxer/internal/core/execctx"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/auxiliary"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/genpin"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/stretchr/testify/require"
)

type panicCollectStream struct {
	aipapi.EventStream
	onClose bool
}

func (s panicCollectStream) Recv(ctx context.Context) (aipapi.Event, error) {
	if !s.onClose {
		panic(auxPanicSecret)
	}
	return s.EventStream.Recv(ctx)
}

func (s panicCollectStream) Close() error {
	if s.onClose {
		panic(auxPanicSecret)
	}
	return s.EventStream.Close()
}

type streamReceiptRunner struct {
	receiptRunner
	stream aipapi.EventStream
}

func (r streamReceiptRunner) ExecuteWithReceipt(context.Context, *aipapi.Call) (aipapi.EventStream, execctx.ExecutionReceipt, error) {
	return r.stream, r.receipt, nil
}

func testAuxCollectionReceipt(t *testing.T) {
	for _, stage := range []string{"Recv", "Close"} {
		t.Run(stage, func(t *testing.T) {
			pin := &countingRetainer{pin: &countingPin{}}
			pin.allow.Store(true)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			runner := streamReceiptRunner{
				receiptRunner: receiptRunner{receipt: receiptFixture()},
				stream:        panicCollectStream{EventStream: finishedStream(), onClose: stage == "Close"},
			}
			s := newBackground(context.Background(), t, func() auxreq.ExecutorRunner { return &runner }, auxreq.SchedulerConfig{})
			id, err := s.SubmitCollect(genpin.WithRetainer(ctx, pin), backgroundRequest(), auxiliary.SubmitOptions{CoalesceKey: stage})
			require.NoError(t, err)
			got, receipt, err := s.AwaitWithReceipt(ctx, id)
			requireAuxPanicError(t, err, auxExecutionOperation)
			require.False(t, got.FinishReceived)
			require.Equal(t, receiptFixture(), receipt.Execution)
			require.EqualValues(t, 1, pin.pin.releases.Load())
		})
	}
}

type secondErrPanic struct {
	context.Context
	calls int
}

func (c *secondErrPanic) Err() error {
	c.calls++
	if c.calls == 2 {
		panic(auxPanicSecret)
	}
	return c.Context.Err()
}

func healthyAuxRunner(context.Context, *aipapi.Call) (aipapi.EventStream, error) {
	return finishedStream(), nil
}

func testAuxCoalescingContextPanic(t *testing.T) {
	s := newBackground(context.Background(), t, func() auxreq.ExecutorRunner { return backgroundRunner(healthyAuxRunner) }, auxreq.SchedulerConfig{})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	opts := auxiliary.SubmitOptions{CoalesceKey: "existing"}
	first, err := s.SubmitCollect(ctx, backgroundRequest(), opts)
	require.NoError(t, err)
	_, err = s.Await(ctx, first)
	require.NoError(t, err)

	id, err := s.SubmitCollect(&secondErrPanic{Context: ctx}, backgroundRequest(), opts)
	require.Empty(t, id)
	require.ErrorIs(t, err, auxiliary.ErrSubmitFailed)
	requireAuxPanicError(t, err, "aux_background_submit")

	later := scope.WithScope(ctx, scope.PrincipalScopeView{PrincipalID: scope.Known("other-principal")})
	id, err = s.SubmitCollect(later, backgroundRequest(), auxiliary.SubmitOptions{CoalesceKey: "another-principal"})
	require.NoError(t, err)
	_, err = s.Await(ctx, id)
	require.NoError(t, err)
}

func testAuxRollbackPanic(t *testing.T) {
	for _, mode := range []string{"saturation", "coalesce", "preparation panic"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started, release, ready := make(chan struct{}), make(chan struct{}), make(chan struct{})
				s := newBackground(context.Background(), t, nil, auxreq.SchedulerConfig{QueueCapacity: 1})
				healthy := s.BindRunner(backgroundRunner(healthyAuxRunner))
				blocker := s.BindRunner(backgroundRunner(func(ctx context.Context, _ *aipapi.Call) (aipapi.EventStream, error) {
					close(started)
					<-ctx.Done()
					return nil, ctx.Err()
				}))
				_, err := blocker.SubmitCollect(t.Context(), backgroundRequest(), auxiliary.SubmitOptions{CoalesceKey: "blocker"})
				require.NoError(t, err)
				<-started
				pin := &panicReleasePin{payload: auxPanicSecret}
				ret := &panicPinRetainer{pin: pin}
				ret.allow.Store(true)
				ctx := &preparationContext{
					Context: genpin.WithRetainer(t.Context(), ret), ready: ready, release: release,
					fail: mode == "preparation panic",
				}
				out := make(chan error, 1)
				var id auxiliary.JobID
				var notified bool
				go func() {
					var err error
					id, err = healthy.SubmitCollect(ctx, backgroundRequest(), auxiliary.SubmitOptions{
						CoalesceKey: "target", OnCoalesced: func(bool) { notified = true },
					})
					out <- err
				}()
				<-ready
				key := "occupy"
				if mode == "coalesce" {
					key = "target"
				}
				_, err = healthy.SubmitCollect(t.Context(), backgroundRequest(), auxiliary.SubmitOptions{CoalesceKey: key})
				require.NoError(t, err)
				close(release)
				err = <-out
				require.Empty(t, id)
				require.False(t, notified, "failed rollback is not a successful coalesce")
				if mode == "preparation panic" {
					requireAuxPanicError(t, err, "aux_background_submit")
					require.Contains(t, err.Error(), auxPinReleaseOperation)
				} else {
					requireAuxPanicError(t, err, auxPinReleaseOperation)
				}
				if mode == "saturation" {
					require.ErrorIs(t, err, auxiliary.ErrQueueSaturated)
				} else {
					require.ErrorIs(t, err, auxiliary.ErrSubmitFailed)
				}
				require.EqualValues(t, 1, pin.releases.Load())
			})
		})
	}
}

type preparationContext struct {
	context.Context
	ready, release chan struct{}
	calls          int
	fail           bool
}

func (c *preparationContext) Value(key any) any {
	c.calls++
	if c.calls == 2 {
		close(c.ready)
		<-c.release
		if c.fail {
			panic(auxPanicSecret)
		}
	}
	return c.Context.Value(key)
}

type gatedReleasePin struct {
	entered, resume chan struct{}
	attempts        atomic.Int32
}

func (*gatedReleasePin) Kind() genpin.Kind { return genpin.KindAsync }

func (p *gatedReleasePin) Release() {
	if p.attempts.Add(1) == 1 {
		close(p.entered)
	}
	<-p.resume
	panic(auxPanicSecret)
}

type fixedPinRetainer struct{ genpin.Pin }

func (fixedPinRetainer) RuntimeInstanceID() string               { return "test" }
func (fixedPinRetainer) RuntimeGenerationID() string             { return "test" }
func (r fixedPinRetainer) Retain(genpin.Kind) (genpin.Pin, bool) { return r.Pin, true }

func testAuxForgetAndCloseDuringExpiry(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	synctest.Test(t, func(t *testing.T) {
		blocker := make(chan struct{})
		s := newBackground(context.Background(), t, func() auxreq.ExecutorRunner {
			return backgroundRunner(func(ctx context.Context, _ *aipapi.Call) (aipapi.EventStream, error) {
				close(blocker)
				<-ctx.Done()
				return nil, ctx.Err()
			})
		}, auxreq.SchedulerConfig{QueueCapacity: 1})
		_, err := s.SubmitCollect(t.Context(), backgroundRequest(), auxiliary.SubmitOptions{CoalesceKey: "blocker"})
		require.NoError(t, err)
		<-blocker
		pin := &gatedReleasePin{entered: make(chan struct{}), resume: make(chan struct{})}
		id, err := s.SubmitCollect(genpin.WithRetainer(t.Context(), fixedPinRetainer{Pin: pin}), backgroundRequest(), auxiliary.SubmitOptions{
			CoalesceKey: "expiry", Deadline: time.Now().Add(time.Second),
		})
		require.NoError(t, err)
		waiter := make(chan error, 1)
		go func() { _, err := s.Await(t.Context(), id); waiter <- err }()
		<-pin.entered
		defer func() {
			select {
			case <-pin.resume:
			default:
				close(pin.resume)
			}
		}()
		s.Forget(id)
		closed := make(chan error, 1)
		go func() { closed <- s.Close() }()
		synctest.Wait()
		require.Empty(t, closed, "Close must wait for expiry-owned cleanup")
		close(pin.resume)
		require.NoError(t, <-closed)
		require.ErrorIs(t, <-waiter, auxreq.ErrJobNotFound)
		poll, err := s.Poll(t.Context(), id)
		require.NoError(t, err)
		require.Equal(t, auxiliary.PollNotFound, poll.State)
		require.EqualValues(t, 1, pin.attempts.Load())
	})
	require.Equal(t, 1, strings.Count(logs.String(), "generation pin ownership uncertain"))
	require.Contains(t, logs.String(), "operation=aux_background_pin_release")
	require.NotContains(t, logs.String(), auxPanicSecret)
}

func TestBackgroundScheduler_CanceledRootClosesAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root, cancel := context.WithCancel(t.Context())
		defer cancel()
		preparing, proceed := make(chan struct{}), make(chan struct{})
		s := newBackground(root, t, func() auxreq.ExecutorRunner {
			close(preparing)
			<-proceed
			return backgroundRunner(healthyAuxRunner)
		}, auxreq.SchedulerConfig{})
		result := make(chan error, 1)
		go func() {
			_, err := s.SubmitCollect(context.Background(), backgroundRequest(), auxiliary.SubmitOptions{CoalesceKey: "preparing"})
			result <- err
		}()
		<-preparing
		cancel()
		synctest.Wait()
		close(proceed)
		require.ErrorIs(t, <-result, auxreq.ErrSchedulerClosed)

		id, err := s.BindRunner(backgroundRunner(healthyAuxRunner)).SubmitCollect(context.Background(), backgroundRequest(), auxiliary.SubmitOptions{CoalesceKey: "late"})
		require.Empty(t, id)
		require.ErrorIs(t, err, auxreq.ErrSchedulerClosed)
	})
}
