package frontendpipe_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/stream"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

// readyScriptedStream is a scriptedStream that reports whether its next event
// is already buffered, mirroring the backend ready-peek contract.
type readyScriptedStream struct {
	scriptedStream
	ready bool
}

func (s *readyScriptedStream) EventReady(context.Context) bool {
	if !s.ready {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.i < len(s.evs)
}

func textEvents(n int) []aipapi.Event {
	evs := make([]aipapi.Event, 0, n+1)
	for range n {
		evs = append(evs, aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "x"})
	}
	return append(evs, aipapi.Event{Kind: aipapi.EventResponseFinished})
}

// batchHandle mirrors a dialect encoder: one write per event through the
// batch flusher, done at the terminal event.
func batchHandle(w *flushSpy, batch *frontendpipe.FlushBatch, handled *int) func(aipapi.Event) (bool, error) {
	return func(ev aipapi.Event) (bool, error) {
		*handled++
		if _, err := io.WriteString(w, "EV;"); err != nil {
			return false, err
		}
		batch.Flush()
		return ev.Kind == aipapi.EventResponseFinished, nil
	}
}

// slowFlushSpy blocks its first Flush until unblockFlush is called, so tests can
// hold a batch-boundary flush past the keepalive interval.
type slowFlushSpy struct {
	*flushSpy
	flushStarted chan struct{}
	releaseFlush chan struct{}
	releaseOnce  sync.Once
}

func newSlowFlushSpy() *slowFlushSpy {
	return &slowFlushSpy{
		flushSpy:     newFlushSpy(),
		flushStarted: make(chan struct{}, 16),
		releaseFlush: make(chan struct{}),
	}
}

func (w *slowFlushSpy) Flush() {
	w.mu.Lock()
	w.flushes++
	w.mu.Unlock()
	select {
	case w.flushStarted <- struct{}{}:
	default:
	}
	<-w.releaseFlush
	select {
	case w.flushed <- struct{}{}:
	default:
	}
}

func (w *slowFlushSpy) unblockFlush() {
	w.releaseOnce.Do(func() { close(w.releaseFlush) })
}

// Claim: a batch's keepalive activity is stamped only after the underlying
// flush actually completes. Holding the flush past the interval must not leave
// the slot already overdue and emit a keepalive immediately on unblock.
// Mutant: slot.Touch runs before endBatch's flush -> the next tick after the
// delayed flush writes a keepalive inside the idle window -> FAIL.
func TestPumpSSEBatch_keepaliveActivityStampedAfterSlowFlush(t *testing.T) {
	t.Parallel()
	es := newGatedStream(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "x"})
	w := newSlowFlushSpy()
	ctx, cancel := context.WithCancel(wheelCtx(context.Background(), 5*time.Millisecond, 30*time.Millisecond, 2))
	defer cancel()
	defer func() { _ = stream.TimerWheelFromContext(ctx).Close() }()
	batch, ctx := frontendpipe.NewFlushBatch(ctx, w)
	errCh := make(chan error, 1)
	go func() {
		errCh <- frontendpipe.PumpSSE(ctx, w, es, errors.New("unused"), func(aipapi.Event) (bool, error) {
			if _, err := io.WriteString(w, "EV;"); err != nil {
				return false, err
			}
			batch.Flush()
			return false, nil
		})
	}()
	select {
	case <-w.flushStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("batch flush never started")
	}
	// Hold the underlying batch flush well past the keepalive interval.
	<-time.After(150 * time.Millisecond)
	w.unblockFlush()
	select {
	case <-w.flushed:
	case <-time.After(5 * time.Second):
		t.Fatal("batch flush never completed")
	}
	// Touch is stamped after the slow flush completes: the earliest keepalive is
	// interval-tick = 25ms away, so the next ticks must not write one.
	window := time.Now().Add(18 * time.Millisecond)
	for time.Now().Before(window) {
		require.Equal(t, "EV;", w.body(), "keepalive immediately after slow batch flush")
		<-time.After(2 * time.Millisecond)
	}
	// A keepalive still arrives once the stream stays idle.
	select {
	case <-w.flushed:
	case <-time.After(5 * time.Second):
		t.Fatalf("no keepalive after idle interval; body=%q", w.body())
	}
	require.True(t, strings.HasPrefix(w.body(), "EV;"+keepaliveComment), "body=%q", w.body())
	cancel()
	select {
	case <-errCh:
	case <-time.After(5 * time.Second):
		t.Fatal("pump did not return after cancellation")
	}
}

func TestPumpSSEBatch_readyBurstFlushesOncePerBatch(t *testing.T) {
	t.Parallel()
	es := &readyScriptedStream{scriptedStream: scriptedStream{evs: textEvents(5)}, ready: true}
	w := newFlushSpy()
	ctx := wheelCtx(context.Background(), 5*time.Millisecond, time.Hour, 1)
	defer func() { _ = stream.TimerWheelFromContext(ctx).Close() }()
	batch, ctx := frontendpipe.NewFlushBatch(ctx, w)
	handled := 0
	err := frontendpipe.PumpSSE(ctx, w, es, errors.New("unused"), batchHandle(w, batch, &handled))
	require.NoError(t, err)
	require.Equal(t, 6, handled)
	require.Equal(t, "EV;EV;EV;EV;EV;EV;", w.body())
	require.Equal(t, 1, w.flushCount(), "buffered burst must coalesce to one flush")
}

func TestPumpSSEBatch_singleReadyEventFlushesImmediately(t *testing.T) {
	t.Parallel()
	// One event, then the stream blocks: the batch must flush that single
	// event without waiting for a second event to arrive.
	es := newGatedStream(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "x"})
	w := newFlushSpy()
	ctx := wheelCtx(context.Background(), 5*time.Millisecond, time.Hour, 1)
	defer func() { _ = stream.TimerWheelFromContext(ctx).Close() }()
	batch, ctx := frontendpipe.NewFlushBatch(ctx, w)
	handled := 0
	wantEOF := errors.New("unused")
	errCh := make(chan error, 1)
	go func() {
		errCh <- frontendpipe.PumpSSE(ctx, w, es, wantEOF, batchHandle(w, batch, &handled))
	}()
	select {
	case <-w.flushed:
	case <-time.After(5 * time.Second):
		t.Fatalf("single ready event was not flushed immediately; body=%q handled=%d", w.body(), handled)
	}
	require.Equal(t, "EV;", w.body())
	require.Equal(t, 1, w.flushCount())
	close(es.release)
	require.ErrorIs(t, <-errCh, wantEOF)
}

func TestPumpSSEBatch_bytesIdenticalToPerEventDelivery(t *testing.T) {
	t.Parallel()
	script := textEvents(9)
	run := func(ready bool) (string, int) {
		es := &readyScriptedStream{scriptedStream: scriptedStream{evs: append([]aipapi.Event(nil), script...)}, ready: ready}
		w := newFlushSpy()
		ctx := wheelCtx(context.Background(), 5*time.Millisecond, time.Hour, 1)
		defer func() { _ = stream.TimerWheelFromContext(ctx).Close() }()
		batch, ctx := frontendpipe.NewFlushBatch(ctx, w)
		handled := 0
		err := frontendpipe.PumpSSE(ctx, w, es, errors.New("unused"), batchHandle(w, batch, &handled))
		require.NoError(t, err)
		return w.body(), w.flushCount()
	}
	readyBody, readyFlushes := run(true)
	plainBody, plainFlushes := run(false)
	require.Equal(t, plainBody, readyBody, "batched bytes must equal per-event bytes")
	require.Equal(t, 1, readyFlushes)
	require.Equal(t, len(script), plainFlushes, "non-ready stream keeps one flush per event")
}

func TestPumpSSEBatch_capBoundsBatchFlushes(t *testing.T) {
	t.Parallel()
	const total = 130 // 129 text deltas + terminal
	es := &readyScriptedStream{scriptedStream: scriptedStream{evs: textEvents(total - 1)}, ready: true}
	w := newFlushSpy()
	ctx := wheelCtx(context.Background(), 5*time.Millisecond, time.Hour, 1)
	defer func() { _ = stream.TimerWheelFromContext(ctx).Close() }()
	batch, ctx := frontendpipe.NewFlushBatch(ctx, w)
	handled := 0
	err := frontendpipe.PumpSSE(ctx, w, es, errors.New("unused"), batchHandle(w, batch, &handled))
	require.NoError(t, err)
	require.Equal(t, total, handled)
	// Batches of at most 64 events: ceil(130/64) = 3 flushes.
	require.Equal(t, 3, w.flushCount())
}

func TestPumpSSEBatch_midBatchTerminalStopsDrain(t *testing.T) {
	t.Parallel()
	es := &readyScriptedStream{scriptedStream: scriptedStream{evs: []aipapi.Event{
		{Kind: aipapi.EventTextDelta, Delta: "a"},
		{Kind: aipapi.EventResponseFinished},
		{Kind: aipapi.EventTextDelta, Delta: "after-terminal"},
	}}, ready: true}
	w := newFlushSpy()
	ctx := wheelCtx(context.Background(), 5*time.Millisecond, time.Hour, 1)
	defer func() { _ = stream.TimerWheelFromContext(ctx).Close() }()
	batch, ctx := frontendpipe.NewFlushBatch(ctx, w)
	handled := 0
	err := frontendpipe.PumpSSE(ctx, w, es, errors.New("unused"), batchHandle(w, batch, &handled))
	require.NoError(t, err)
	require.Equal(t, 2, handled, "no event past the terminal may be handled")
	require.Equal(t, "EV;EV;", w.body())
	require.Equal(t, 1, w.flushCount())
	es.mu.Lock()
	consumed := es.i
	es.mu.Unlock()
	require.Equal(t, 2, consumed)
}

func TestPumpSSEBatch_midBatchErrorEventFlushesBeforeFailure(t *testing.T) {
	t.Parallel()
	es := &readyScriptedStream{scriptedStream: scriptedStream{evs: []aipapi.Event{
		{Kind: aipapi.EventTextDelta, Delta: "a"},
		{Kind: aipapi.EventError, ErrorCode: "backend_error", ErrorMessage: "boom"},
		{Kind: aipapi.EventTextDelta, Delta: "unreached"},
	}}, ready: true}
	w := newFlushSpy()
	ctx := wheelCtx(context.Background(), 5*time.Millisecond, time.Hour, 1)
	defer func() { _ = stream.TimerWheelFromContext(ctx).Close() }()
	batch, ctx := frontendpipe.NewFlushBatch(ctx, w)
	handled := 0
	flushesAtFailure := -1
	err := frontendpipe.PumpSSEWithFailure(ctx, w, es, errors.New("unused"), batchHandle(w, batch, &handled), func(error) error {
		flushesAtFailure = w.flushCount()
		if _, werr := io.WriteString(w, "FAIL;"); werr != nil {
			return werr
		}
		batch.Flush()
		return nil
	})
	require.Error(t, err)
	require.Equal(t, 1, handled)
	require.Equal(t, 1, flushesAtFailure, "batched bytes must flush before the failure frame")
	require.Equal(t, "EV;FAIL;", w.body())
}

func TestPumpSSEBatch_handleErrorFlushesBatchBeforeReturn(t *testing.T) {
	t.Parallel()
	boom := errors.New("encode boom")
	es := &readyScriptedStream{scriptedStream: scriptedStream{evs: textEvents(3)}, ready: true}
	w := newFlushSpy()
	ctx := wheelCtx(context.Background(), 5*time.Millisecond, time.Hour, 1)
	defer func() { _ = stream.TimerWheelFromContext(ctx).Close() }()
	batch, ctx := frontendpipe.NewFlushBatch(ctx, w)
	calls := 0
	err := frontendpipe.PumpSSE(ctx, w, es, errors.New("unused"), func(aipapi.Event) (bool, error) {
		calls++
		if _, werr := io.WriteString(w, "EV;"); werr != nil {
			return false, werr
		}
		batch.Flush()
		if calls == 2 {
			return false, boom
		}
		return false, nil
	})
	require.ErrorIs(t, err, boom)
	require.Equal(t, "EV;EV;", w.body())
	require.Equal(t, 1, w.flushCount(), "bytes written before the handle error must be flushed")
}

func TestPumpSSEBatch_keepaliveDroppedDuringBatchNeverInterleaves(t *testing.T) {
	t.Parallel()
	es := &readyScriptedStream{scriptedStream: scriptedStream{evs: textEvents(3)}, ready: true}
	w := newFlushSpy()
	ctx := wheelCtx(context.Background(), 5*time.Millisecond, 20*time.Millisecond, 2)
	defer func() { _ = stream.TimerWheelFromContext(ctx).Close() }()
	batch, ctx := frontendpipe.NewFlushBatch(ctx, w)
	entered := make(chan struct{})
	releaseHandle := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(releaseHandle) }) }
	defer release()
	calls := 0
	handle := func(ev aipapi.Event) (bool, error) {
		calls++
		if calls == 1 {
			close(entered)
			<-releaseHandle // hold writeMu well past the keepalive interval
		}
		if _, err := io.WriteString(w, "EV;"); err != nil {
			return false, err
		}
		batch.Flush()
		return ev.Kind == aipapi.EventResponseFinished, nil
	}
	errCh := make(chan error, 1)
	go func() { errCh <- frontendpipe.PumpSSE(ctx, w, es, errors.New("unused"), handle) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("handle never entered")
	}
	// Several keepalive intervals pass while handle holds the write mutex:
	// every wheel dispatch must lose TryLock and drop, exactly as today.
	<-time.After(150 * time.Millisecond)
	require.Empty(t, w.body(), "keepalive bytes interleaved during batch handle")
	release()
	require.NoError(t, <-errCh)
	require.Equal(t, "EV;EV;EV;EV;", w.body())
	require.Equal(t, 1, w.flushCount())
}

func TestPumpSSEBatch_withoutBatchContextPumpBehaviorUnchanged(t *testing.T) {
	t.Parallel()
	// No FlushBatch in ctx: even a ready stream is pumped event-by-event
	// with the dialect's own per-event flush, byte-identical to before.
	es := &readyScriptedStream{scriptedStream: scriptedStream{evs: textEvents(3)}, ready: true}
	w := newFlushSpy()
	ctx := wheelCtx(context.Background(), 5*time.Millisecond, time.Hour, 1)
	defer func() { _ = stream.TimerWheelFromContext(ctx).Close() }()
	handled := 0
	err := frontendpipe.PumpSSE(ctx, w, es, errors.New("unused"), func(ev aipapi.Event) (bool, error) {
		handled++
		if _, err := io.WriteString(w, "EV;"); err != nil {
			return false, err
		}
		w.Flush()
		return ev.Kind == aipapi.EventResponseFinished, nil
	})
	require.NoError(t, err)
	require.Equal(t, 4, handled)
	require.Equal(t, 4, w.flushCount())
}

// pacedNoOutputStream emits no-output events one delay apart, then blocks
// until release or context end. It models a sustained upstream phase whose
// events the dialect drops without writing (post-visible late reasoning).
type pacedNoOutputStream struct {
	mu      sync.Mutex
	i       int
	total   int
	delay   time.Duration
	release chan struct{}
}

func (s *pacedNoOutputStream) Recv(ctx context.Context) (aipapi.Event, error) {
	s.mu.Lock()
	if s.i >= s.total {
		s.mu.Unlock()
		select {
		case <-s.release:
			return aipapi.Event{}, io.EOF
		case <-ctx.Done():
			return aipapi.Event{}, ctx.Err()
		}
	}
	s.i++
	s.mu.Unlock()
	select {
	case <-time.After(s.delay):
	case <-ctx.Done():
		return aipapi.Event{}, ctx.Err()
	}
	return aipapi.Event{Kind: aipapi.EventReasoningDelta, Delta: "dropped"}, nil
}

func (s *pacedNoOutputStream) Close() error { return nil }

func (s *pacedNoOutputStream) handledCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.i
}

// Claim: handle calls that emit no bytes do not count as client activity
// for the wheel keepalive slot: during a sustained dropped-event phase a
// keepalive comment still reaches the client inside the phase.
// Mutant: slot.Touch on every successful handle (even zero-output ones)
// starves keepalives for the whole phase and clients idle-timeout -> FAIL.
func TestPumpSSEBatch_droppedEventsDoNotSuppressWheelKeepalive(t *testing.T) {
	t.Parallel()
	const total = 60
	es := &pacedNoOutputStream{total: total, delay: 5 * time.Millisecond, release: make(chan struct{})}
	w := newFlushSpy()
	ctx := wheelCtx(context.Background(), 5*time.Millisecond, 40*time.Millisecond, 1)
	defer func() { _ = stream.TimerWheelFromContext(ctx).Close() }()
	_, ctx = frontendpipe.NewFlushBatch(ctx, w)
	errCh := make(chan error, 1)
	go func() {
		errCh <- frontendpipe.PumpSSE(ctx, w, es, errors.New("unused"), func(ev aipapi.Event) (bool, error) {
			// Dropped-event dialect behavior: no write, no flush.
			return false, nil
		})
	}()
	// Mid-phase (events still being dropped) the idle deadline must already
	// have produced a keepalive comment.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if es.handledCount() >= total {
			break
		}
		if strings.Contains(w.body(), keepaliveComment) {
			break
		}
		<-time.After(5 * time.Millisecond)
	}
	close(es.release)
	<-errCh
	require.True(t, strings.Contains(w.body(), keepaliveComment), "keepalive must be emitted during a sustained zero-output phase, body=%q handled=%d", w.body(), es.handledCount())
}

func TestPumpSSELegacyBatch_keepaliveWrappedPathStaysPerEvent(t *testing.T) {
	t.Parallel()
	// Without a timer wheel the pump wraps the stream in the legacy
	// keepalive reader, which cannot report readiness safely: batching
	// stays per-event there by design.
	es := &readyScriptedStream{scriptedStream: scriptedStream{evs: textEvents(3)}, ready: true}
	w := newFlushSpy()
	batch, ctx := frontendpipe.NewFlushBatch(context.Background(), w)
	handled := 0
	err := frontendpipe.PumpSSE(ctx, w, es, errors.New("unused"), batchHandle(w, batch, &handled))
	require.NoError(t, err, "terminal handle completes the pump in the legacy path too")
	require.Equal(t, 4, handled)
	require.Equal(t, "EV;EV;EV;EV;", w.body())
	require.Equal(t, 4, w.flushCount())
}
