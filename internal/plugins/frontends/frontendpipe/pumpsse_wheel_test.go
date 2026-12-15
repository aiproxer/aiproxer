package frontendpipe_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/stream"
	"github.com/aiproxer/aiproxer/internal/core/usagelimit"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func wheelCtx(ctx context.Context, tick, interval time.Duration, workers int) context.Context {
	w := stream.NewTimerWheel(stream.TimerWheelConfig{Tick: tick, Workers: workers})
	ctx = stream.ContextWithTimerWheel(ctx, w)
	return stream.ContextWithKeepaliveInterval(ctx, interval)
}

// ctxIgnoringStream blocks in Recv until Close, ignoring ctx entirely: the
// shape that forced the legacy detached-context reader goroutine.
type ctxIgnoringStream struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	mu      sync.Mutex
	closes  int
}

func newCtxIgnoringStream() *ctxIgnoringStream {
	return &ctxIgnoringStream{entered: make(chan struct{}), release: make(chan struct{})}
}

func (s *ctxIgnoringStream) Recv(context.Context) (aipapi.Event, error) {
	s.once.Do(func() { close(s.entered) })
	<-s.release
	return aipapi.Event{}, errors.New("stream closed")
}

func (s *ctxIgnoringStream) Close() error {
	s.mu.Lock()
	s.closes++
	s.mu.Unlock()
	select {
	case <-s.release:
	default:
		close(s.release)
	}
	return nil
}

func (s *ctxIgnoringStream) closeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closes
}

type panickingStream struct{ closes int }

func (s *panickingStream) Recv(context.Context) (aipapi.Event, error) { panic("recv boom") }
func (s *panickingStream) Close() error                               { s.closes++; return nil }

// pacedStream emits one event per delay, then EOF.
type pacedStream struct {
	delay time.Duration
	left  int
}

func (s *pacedStream) Recv(ctx context.Context) (aipapi.Event, error) {
	if s.left <= 0 {
		return aipapi.Event{}, io.EOF
	}
	select {
	case <-ctx.Done():
		return aipapi.Event{}, ctx.Err()
	case <-time.After(s.delay):
	}
	s.left--
	return aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "x"}, nil
}
func (s *pacedStream) Close() error { return nil }

// dripWriter writes one byte per Write call site slice and records all bytes.
// handle writes EVENT in three Writes; interleaving would corrupt frames.
type dripWriter struct {
	mu  sync.Mutex
	buf bytes.Buffer
	hdr http.Header
}

func newDripWriter() *dripWriter { return &dripWriter{hdr: http.Header{}} }
func (w *dripWriter) Header() http.Header {
	return w.hdr
}
func (w *dripWriter) WriteHeader(int) {}
func (w *dripWriter) Flush()          { runtime.Gosched() }
func (w *dripWriter) Write(p []byte) (int, error) {
	for _, b := range p {
		w.mu.Lock()
		w.buf.WriteByte(b)
		w.mu.Unlock()
		runtime.Gosched()
	}
	return len(p), nil
}

func (w *dripWriter) body() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// blockingWriter blocks every Write until released.
type blockingWriter struct {
	release chan struct{}
	once    sync.Once
	mu      sync.Mutex
	buf     bytes.Buffer
	hdr     http.Header
}

func newBlockingWriter() *blockingWriter {
	return &blockingWriter{release: make(chan struct{}), hdr: http.Header{}}
}
func (w *blockingWriter) Header() http.Header { return w.hdr }
func (w *blockingWriter) WriteHeader(int)     {}
func (w *blockingWriter) Flush()              {}
func (w *blockingWriter) Unblock()            { w.once.Do(func() { close(w.release) }) }
func (w *blockingWriter) Write(p []byte) (int, error) {
	<-w.release
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func TestPumpSSEWheel_silentStreamReceivesKeepaliveComments(t *testing.T) {
	t.Parallel()
	es := newGatedStream()
	w := newFlushSpy()
	wantEOF := errors.New("ended without terminal event")
	ctx := wheelCtx(context.Background(), 5*time.Millisecond, 30*time.Millisecond, 2)
	defer func() { _ = stream.TimerWheelFromContext(ctx).Close() }()
	errCh := make(chan error, 1)
	go func() { errCh <- frontendpipe.PumpSSE(ctx, w, es, wantEOF, neverHandle(t)) }()

	for range 2 {
		select {
		case <-w.flushed:
		case <-time.After(5 * time.Second):
			t.Fatalf("no wheel keepalive flush; body=%q", w.body())
		}
	}
	require.GreaterOrEqual(t, assertOnlyKeepaliveComments(t, w.body()), 2)
	close(es.release)
	require.ErrorIs(t, <-errCh, wantEOF)
	require.Equal(t, 1, es.closeCount())
}

func TestPumpSSEWheel_activeStreamGetsNoKeepalive(t *testing.T) {
	t.Parallel()
	es := &scriptedStream{evs: []aipapi.Event{
		{Kind: aipapi.EventTextDelta, Delta: "a"},
		{Kind: aipapi.EventTextDelta, Delta: "b"},
		{Kind: aipapi.EventResponseFinished},
	}}
	w := newFlushSpy()
	ctx := wheelCtx(context.Background(), 5*time.Millisecond, 10*time.Second, 1)
	defer func() { _ = stream.TimerWheelFromContext(ctx).Close() }()
	err := frontendpipe.PumpSSE(ctx, w, es, errors.New("unused"), func(ev aipapi.Event) (bool, error) {
		_, werr := io.WriteString(w, "ev;")
		return ev.Kind == aipapi.EventResponseFinished, werr
	})
	require.NoError(t, err)
	require.Equal(t, "ev;ev;ev;", w.body())
	require.Equal(t, 1, es.closeCount())
}

func TestPumpSSEWheel_cancelUnblocksCtxIgnoringRecv(t *testing.T) {
	t.Parallel()
	es := newCtxIgnoringStream()
	ctx := wheelCtx(context.Background(), 5*time.Millisecond, time.Hour, 1)
	defer func() { _ = stream.TimerWheelFromContext(ctx).Close() }()
	ctx, cancel := context.WithCancel(ctx)
	errCh := make(chan error, 1)
	go func() { errCh <- frontendpipe.PumpSSE(ctx, newFlushSpy(), es, errors.New("unused"), neverHandle(t)) }()
	select {
	case <-es.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("pump never entered Recv")
	}
	cancel()
	select {
	case err := <-errCh:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("pump did not return after cancellation")
	}
	require.Equal(t, 1, es.closeCount(), "AfterFunc close must run exactly once")
}

func TestPumpSSEWheel_innerKeepaliveWarningWriteFailurePropagates(t *testing.T) {
	t.Parallel()
	writeErr := errors.New("broken pipe")
	w := newFlushSpy()
	w.writeErr = writeErr
	es := &scriptedStream{evs: []aipapi.Event{
		{Kind: aipapi.EventWarning, WarningCode: stream.KeepaliveEventCode},
	}}
	ctx := wheelCtx(context.Background(), 5*time.Millisecond, time.Hour, 1)
	defer func() { _ = stream.TimerWheelFromContext(ctx).Close() }()
	err := frontendpipe.PumpSSE(ctx, w, es, errors.New("unused"), neverHandle(t))
	require.Equal(t, writeErr, err)
	require.Equal(t, 0, w.flushCount())
	require.Equal(t, 1, es.closeCount())
}

func TestPumpSSEWheel_noKeepaliveAfterTerminal(t *testing.T) {
	t.Parallel()
	es := newGatedStream(aipapi.Event{Kind: aipapi.EventResponseFinished})
	w := newFlushSpy()
	ctx := wheelCtx(context.Background(), 5*time.Millisecond, 20*time.Millisecond, 1)
	defer func() { _ = stream.TimerWheelFromContext(ctx).Close() }()
	err := frontendpipe.PumpSSE(ctx, w, es, errors.New("unused"), func(aipapi.Event) (bool, error) { return true, nil })
	require.NoError(t, err)
	body, flushes := w.body(), w.flushCount()
	<-time.After(200 * time.Millisecond)
	require.Equal(t, body, w.body(), "keepalive written after terminal")
	require.Equal(t, flushes, w.flushCount())
	require.Equal(t, 1, es.closeCount())
}

func TestPumpSSEWheel_panicInRecvContained(t *testing.T) {
	t.Parallel()
	es := &panickingStream{}
	ctx := wheelCtx(context.Background(), 5*time.Millisecond, time.Hour, 1)
	defer func() { _ = stream.TimerWheelFromContext(ctx).Close() }()
	err := frontendpipe.PumpSSE(ctx, newFlushSpy(), es, errors.New("unused"), neverHandle(t))
	require.Error(t, err)
	require.Contains(t, err.Error(), "isolated panic")
	require.Equal(t, 1, es.closes)
}

func TestPumpSSEWheel_slowClientDoesNotStallOtherPump(t *testing.T) {
	t.Parallel()
	wheel := stream.NewTimerWheel(stream.TimerWheelConfig{Tick: 5 * time.Millisecond, Workers: 2})
	defer func() { _ = wheel.Close() }()
	base := stream.ContextWithKeepaliveInterval(stream.ContextWithTimerWheel(context.Background(), wheel), 25*time.Millisecond)

	slowW := newBlockingWriter()
	defer slowW.Unblock()
	slowCtx, slowCancel := context.WithCancel(base)
	defer slowCancel()
	slowErr := make(chan error, 1)
	go func() { slowErr <- frontendpipe.PumpSSE(slowCtx, slowW, newGatedStream(), io.EOF, neverHandle(t)) }()

	fastW := newFlushSpy()
	fastCtx, fastCancel := context.WithCancel(base)
	defer fastCancel()
	fastErr := make(chan error, 1)
	go func() { fastErr <- frontendpipe.PumpSSE(fastCtx, fastW, newGatedStream(), io.EOF, neverHandle(t)) }()

	select {
	case <-fastW.flushed:
	case <-time.After(5 * time.Second):
		t.Fatalf("second stream keepalive stalled by wedged client; body=%q", fastW.body())
	}
	fastCancel()
	slowCancel()
	slowW.Unblock()
	<-fastErr
	<-slowErr
}

func TestPumpSSEWheel_concurrentWritesNeverInterleave(t *testing.T) {
	t.Parallel()
	es := &pacedStream{delay: 12 * time.Millisecond, left: 40}
	w := newDripWriter()
	ctx := wheelCtx(context.Background(), 5*time.Millisecond, 20*time.Millisecond, 2)
	defer func() { _ = stream.TimerWheelFromContext(ctx).Close() }()
	eofErr := errors.New("unused")
	err := frontendpipe.PumpSSE(ctx, w, es, eofErr, func(aipapi.Event) (bool, error) {
		for _, part := range []string{"EV", "EN", "T\n"} {
			if _, err := io.WriteString(w, part); err != nil {
				return false, err
			}
		}
		return false, nil
	})
	require.ErrorIs(t, err, eofErr) // EOF -> eofWithoutDone
	body := w.body()
	events, comments := 0, 0
	for len(body) > 0 {
		switch {
		case strings.HasPrefix(body, "EVENT\n"):
			events++
			body = body[len("EVENT\n"):]
		case strings.HasPrefix(body, keepaliveComment):
			comments++
			body = body[len(keepaliveComment):]
		default:
			t.Fatalf("interleaved/corrupt frame at %q (events=%d comments=%d)", body, events, comments)
		}
	}
	require.Equal(t, 40, events)
}

func TestPumpSSEWheel_ingressAcceptanceAtConsumerBoundary(t *testing.T) {
	t.Parallel()
	es := &scriptedStream{evs: []aipapi.Event{
		{Kind: aipapi.EventWarning, WarningCode: stream.KeepaliveEventCode},
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventTextDelta, Delta: "x"},
		{Kind: aipapi.EventResponseFinished},
	}}
	var accepted int32
	ctx := wheelCtx(context.Background(), 5*time.Millisecond, time.Hour, 1)
	defer func() { _ = stream.TimerWheelFromContext(ctx).Close() }()
	ctx = httpcontract.WithIngressAcceptance(ctx, func(usagelimit.IngressAcceptance) { accepted++ })
	w := newFlushSpy()
	err := frontendpipe.PumpSSE(ctx, w, es, errors.New("unused"), func(ev aipapi.Event) (bool, error) {
		switch ev.Kind {
		case aipapi.EventResponseStarted:
			require.Zero(t, accepted, "keepalive warning must not register acceptance")
		case aipapi.EventTextDelta:
			require.EqualValues(t, 1, accepted, "acceptance must fire at the committed event")
		}
		return ev.Kind == aipapi.EventResponseFinished, nil
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, accepted)
	require.Equal(t, keepaliveComment, w.body())
	require.Equal(t, 1, es.closeCount())
}

func TestPumpSSEWheel_goroutinesReturnToBaseline(t *testing.T) {
	t.Parallel()
	wheel := stream.NewTimerWheel(stream.TimerWheelConfig{Tick: 5 * time.Millisecond, Workers: 2})
	defer func() { _ = wheel.Close() }()
	base := stream.ContextWithTimerWheel(context.Background(), wheel)
	runtime.GC()
	baseline := runtime.NumGoroutine()
	for range 20 {
		es := &scriptedStream{evs: []aipapi.Event{{Kind: aipapi.EventResponseFinished}}}
		err := frontendpipe.PumpSSE(base, newFlushSpy(), es, errors.New("unused"), func(aipapi.Event) (bool, error) { return true, nil })
		require.NoError(t, err)
	}
	for range 300 {
		runtime.GC()
		if runtime.NumGoroutine() <= baseline+1 {
			return
		}
		runtime.Gosched()
	}
	t.Fatalf("goroutine leak suspected after direct pumps: baseline=%d now=%d", baseline, runtime.NumGoroutine())
}

// TestPumpSSEWheel_noReaderGoroutineDuringPump is the distinguishing proof
// for the direct path: five pumps blocked in Recv add only their own handler
// goroutines. The legacy Keepalive adds one reader goroutine per pump on
// top, which would put the count at baseline+10 and fail the bound.
// Sequential on purpose: NumGoroutine is process-wide.
func TestPumpSSEWheel_noReaderGoroutineDuringPump(t *testing.T) {
	wheel := stream.NewTimerWheel(stream.TimerWheelConfig{Tick: 5 * time.Millisecond, Workers: 1})
	defer func() { _ = wheel.Close() }()
	base := stream.ContextWithTimerWheel(context.Background(), wheel)

	// Stable baseline: two equal readings across a GC.
	runtime.GC()
	baseline := runtime.NumGoroutine()
	deadline := time.Now().Add(2 * time.Second)
	for {
		<-time.After(20 * time.Millisecond)
		runtime.GC()
		if n := runtime.NumGoroutine(); n == baseline {
			break
		} else if time.Now().After(deadline) {
			baseline = n
			break
		} else {
			baseline = n
		}
	}

	const pumps = 5
	errCh := make(chan error, pumps)
	var streams []*gatedStream
	for range pumps {
		es := newGatedStream()
		streams = append(streams, es)
		go func() { errCh <- frontendpipe.PumpSSE(base, newFlushSpy(), es, io.EOF, neverHandle(t)) }()
	}
	for _, es := range streams {
		select {
		case <-es.blocked:
		case <-time.After(5 * time.Second):
			t.Fatal("pump never blocked in Recv")
		}
	}
	require.Eventually(t, func() bool {
		return runtime.NumGoroutine() <= baseline+pumps+1
	}, 3*time.Second, 10*time.Millisecond, "reader goroutine per pump suspected: baseline=%d now=%d", baseline, runtime.NumGoroutine())

	for _, es := range streams {
		close(es.release)
	}
	for range pumps {
		<-errCh
	}
}

// failingWriter fails every Write and counts attempts: a dead keepalive
// write must terminate the pump, not retry every tick.
type failingWriter struct {
	hdr      http.Header
	err      error
	attempts atomic.Int64
}

func (w *failingWriter) Header() http.Header       { return w.hdr }
func (w *failingWriter) WriteHeader(int)           {}
func (w *failingWriter) Flush()                    {}
func (w *failingWriter) Write([]byte) (int, error) { w.attempts.Add(1); return 0, w.err }

func TestPumpSSEWheel_keepaliveWriteFailureClosesStreamAndTerminatesPump(t *testing.T) {
	t.Parallel()
	es := newCtxIgnoringStream()
	w := &failingWriter{hdr: http.Header{}, err: errors.New("broken pipe")}
	ctx, cancel := context.WithCancel(wheelCtx(context.Background(), 5*time.Millisecond, 20*time.Millisecond, 1))
	defer cancel()
	defer func() { _ = stream.TimerWheelFromContext(ctx).Close() }()
	errCh := make(chan error, 1)
	go func() { errCh <- frontendpipe.PumpSSE(ctx, w, es, errors.New("unused"), neverHandle(t)) }()
	select {
	case err := <-errCh:
		require.ErrorContains(t, err, "stream closed")
	case <-time.After(5 * time.Second):
		cancel() // AfterFunc close unblocks the ctx-ignoring Recv so the pump can exit
		<-errCh
		t.Fatal("pump kept retrying a failing keepalive write instead of terminating")
	}
	require.LessOrEqual(t, w.attempts.Load(), int64(3), "keepalive write retry storm")
	require.Equal(t, 1, es.closeCount(), "owned stream must be closed exactly once")
}

func TestPumpSSEWheel_noImmediateKeepaliveAfterSlowHandle(t *testing.T) {
	t.Parallel()
	es := newGatedStream(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "x"})
	w := newFlushSpy()
	ctx, cancel := context.WithCancel(wheelCtx(context.Background(), 5*time.Millisecond, 30*time.Millisecond, 2))
	defer cancel()
	defer func() { _ = stream.TimerWheelFromContext(ctx).Close() }()

	entered := make(chan struct{})
	releaseHandle := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseHandle) }) }
	defer release()
	returned := make(chan struct{})
	errCh := make(chan error, 1)
	go func() {
		errCh <- frontendpipe.PumpSSE(ctx, w, es, errors.New("unused"), func(aipapi.Event) (bool, error) {
			close(entered)
			<-releaseHandle
			_, err := io.WriteString(w, "EV;")
			close(returned)
			return false, err
		})
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("handle never entered")
	}
	// handle blocks far longer than the keepalive interval, holding writeMu.
	<-time.After(150 * time.Millisecond)
	require.Empty(t, w.body(), "keepalive must not interleave during handle")
	release()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("handle never returned")
	}
	// Activity is stamped when handle completes, so the next keepalive is not
	// due until a full idle interval later (earliest interval-tick = 25ms).
	// Stamping at Recv return instead fired within one tick of handle returning.
	window := time.Now().Add(18 * time.Millisecond)
	for time.Now().Before(window) {
		require.Equal(t, "EV;", w.body(), "keepalive directly after slow event")
		<-time.After(2 * time.Millisecond)
	}
	// ...but a keepalive does arrive once the stream stays idle.
	select {
	case <-w.flushed:
	case <-time.After(5 * time.Second):
		t.Fatalf("no keepalive after idle interval; body=%q", w.body())
	}
	require.True(t, strings.HasPrefix(w.body(), "EV;"+keepaliveComment), "body=%q", w.body())
	cancel() // gatedStream Recv observes ctx and unblocks the pump
	select {
	case <-errCh:
	case <-time.After(5 * time.Second):
		t.Fatal("pump did not return after cancellation")
	}
	require.Equal(t, 1, es.closeCount())
}

func TestPumpSSEWheel_noKeepaliveAfterSlowTerminalHandle(t *testing.T) {
	t.Parallel()
	es := newGatedStream(aipapi.Event{Kind: aipapi.EventResponseFinished})
	w := newFlushSpy()
	ctx := wheelCtx(context.Background(), 5*time.Millisecond, 20*time.Millisecond, 2)
	defer func() { _ = stream.TimerWheelFromContext(ctx).Close() }()

	entered := make(chan struct{})
	releaseHandle := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseHandle) }) }
	defer release()
	returned := make(chan struct{})
	errCh := make(chan error, 1)
	go func() {
		errCh <- frontendpipe.PumpSSE(ctx, w, es, errors.New("unused"), func(aipapi.Event) (bool, error) {
			close(entered)
			<-releaseHandle
			_, err := io.WriteString(w, "DONE;")
			close(returned)
			return true, err
		})
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("handle never entered")
	}
	<-time.After(150 * time.Millisecond)
	require.Empty(t, w.body(), "keepalive must not interleave during terminal handle")
	release()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("handle never returned")
	}
	select {
	case err := <-errCh:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("pump did not return after terminal handle")
	}
	body, flushes := w.body(), w.flushCount()
	<-time.After(200 * time.Millisecond)
	require.Equal(t, body, w.body(), "keepalive written after terminal")
	require.Equal(t, flushes, w.flushCount())
	require.Equal(t, 1, es.closeCount())
}
