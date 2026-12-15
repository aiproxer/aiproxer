package openailegacy

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/stream"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

// batchCountWriter counts Flush calls: the drain-batching claim is about how
// many times the underlying writer is flushed for a buffered burst.
type batchCountWriter struct {
	mu      sync.Mutex
	hdr     http.Header
	buf     bytes.Buffer
	flushes int
}

func newBatchCountWriter() *batchCountWriter { return &batchCountWriter{hdr: http.Header{}} }
func (w *batchCountWriter) Header() http.Header {
	return w.hdr
}
func (w *batchCountWriter) WriteHeader(int) {}
func (w *batchCountWriter) Flush() {
	w.mu.Lock()
	w.flushes++
	w.mu.Unlock()
}

func (w *batchCountWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *batchCountWriter) body() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func (w *batchCountWriter) flushCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.flushes
}

// readyBatchStream replays a fixed script and reports buffered readiness.
type readyBatchStream struct {
	mu     sync.Mutex
	evs    []aipapi.Event
	i      int
	ready  bool
	closes int
}

func (s *readyBatchStream) Recv(context.Context) (aipapi.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.i >= len(s.evs) {
		return aipapi.Event{}, io.EOF
	}
	ev := s.evs[s.i]
	s.i++
	return ev, nil
}

func (s *readyBatchStream) Close() error {
	s.mu.Lock()
	s.closes++
	s.mu.Unlock()
	return nil
}

func (s *readyBatchStream) EventReady(context.Context) bool {
	if !s.ready {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.i < len(s.evs)
}

func batchBurstEvents() []aipapi.Event {
	return []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: strings.Repeat("a", 40)},
		{Kind: aipapi.EventTextDelta, Delta: strings.Repeat("b", 40)},
		{Kind: aipapi.EventReasoningDelta, Delta: "late-thinking"}, // dropped in omit mode
		{Kind: aipapi.EventTextDelta, Delta: strings.Repeat("c", 40)},
		{Kind: aipapi.EventResponseFinished},
	}
}

func runBatchBurst(t *testing.T, ready bool) (string, int) {
	t.Helper()
	wheel := stream.NewTimerWheel(stream.TimerWheelConfig{Tick: 5 * time.Millisecond, Workers: 1})
	defer func() { _ = wheel.Close() }()
	ctx := stream.ContextWithKeepaliveInterval(stream.ContextWithTimerWheel(context.Background(), wheel), time.Hour)
	w := newBatchCountWriter()
	call := &aipapi.Call{}
	es := &readyBatchStream{evs: batchBurstEvents(), ready: ready}
	err := WriteStreamSSE(ctx, w, call, es, EncodeOptions{CompletionID: "cc_batch", CreatedAt: 1715620000})
	require.NoError(t, err)
	return w.body(), w.flushCount()
}

// Claim: a buffered burst of chat chunks is written with the same client
// bytes as per-event delivery, with one flush for the whole batch (plus the
// pre-pump initial chunk flush) instead of one flush per event.
// Mutant: batching changes chunk bytes, drops the late-reasoning omission,
// or flushes per event -> FAIL.
// pacedReasoningStream emits a visible text delta, then a sustained burst
// of post-visible reasoning deltas one delay apart (all omitted by the
// late-reasoning policy), then the terminal event. It never reports
// buffered readiness: each Recv paces like a live upstream.
type pacedReasoningStream struct {
	mu    sync.Mutex
	evs   []aipapi.Event
	i     int
	delay time.Duration
}

func (s *pacedReasoningStream) Recv(context.Context) (aipapi.Event, error) {
	s.mu.Lock()
	if s.i >= len(s.evs) {
		s.mu.Unlock()
		return aipapi.Event{}, io.EOF
	}
	ev := s.evs[s.i]
	s.i++
	s.mu.Unlock()
	<-time.After(s.delay)
	return ev, nil
}

func (s *pacedReasoningStream) Close() error { return nil }

func pacedReasoningEvents() []aipapi.Event {
	evs := []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: "hi"},
	}
	for range 30 {
		evs = append(evs, aipapi.Event{Kind: aipapi.EventReasoningDelta, Delta: "thinking"})
	}
	return append(evs, aipapi.Event{Kind: aipapi.EventResponseFinished})
}

func runPacedReasoningBurst(t *testing.T, wheel bool) string {
	t.Helper()
	var ctx context.Context
	if wheel {
		w := stream.NewTimerWheel(stream.TimerWheelConfig{Tick: 5 * time.Millisecond, Workers: 1})
		t.Cleanup(func() { _ = w.Close() })
		ctx = stream.ContextWithKeepaliveInterval(stream.ContextWithTimerWheel(context.Background(), w), 30*time.Millisecond)
	} else {
		ctx = stream.ContextWithKeepaliveInterval(context.Background(), 30*time.Millisecond)
	}
	writer := newBatchCountWriter()
	es := &pacedReasoningStream{evs: pacedReasoningEvents(), delay: 5 * time.Millisecond}
	err := WriteStreamSSE(ctx, writer, &aipapi.Call{}, es, EncodeOptions{CompletionID: "cc_paced", CreatedAt: 1715620000})
	require.NoError(t, err)
	return writer.body()
}

// Claim: during a sustained post-visible reasoning burst (every delta
// omitted, zero client bytes), keepalive comments still reach the client
// on both pump paths instead of being suppressed by dropped-event
// activity tracking until downstream idle timeouts fire.
// Mutant: omission inside handle counts dropped deltas as activity (wheel
// Touch / legacy keepalive reader) so no keepalive is emitted -> FAIL.
func TestWriteStreamSSE_droppedReasoningBurstStillEmitsKeepalives(t *testing.T) {
	t.Parallel()
	for _, wheel := range []bool{false, true} {
		body := runPacedReasoningBurst(t, wheel)
		require.Contains(t, body, ": keepalive\n\n", "wheel=%v: keepalive must survive a zero-output reasoning burst", wheel)
		require.NotContains(t, body, "thinking", "wheel=%v: late reasoning must stay omitted", wheel)
		require.Contains(t, body, "hi", "wheel=%v: visible text must be delivered", wheel)
	}
}

func TestWriteStreamSSE_readyBurstBatchesFlushByteIdentical(t *testing.T) {
	t.Parallel()
	readyBody, readyFlushes := runBatchBurst(t, true)
	plainBody, plainFlushes := runBatchBurst(t, false)
	require.Equal(t, plainBody, readyBody, "batched bytes must equal per-event bytes")
	require.NotContains(t, readyBody, "late-thinking", "late reasoning must stay omitted")
	require.Equal(t, 2, readyFlushes, "initial chunk flush + one batch flush")
	require.Equal(t, 5, plainFlushes, "initial + 3 text + terminal flushes without readiness")
}
