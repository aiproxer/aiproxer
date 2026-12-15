package openailegacy

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/stream"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// benchTokenStream yields n text deltas then one response_finished (no further events).
type benchTokenStream struct {
	n    int
	i    int
	text string
}

func (s *benchTokenStream) Recv(ctx context.Context) (aipapi.Event, error) {
	if ctx == nil {
		return aipapi.Event{}, aipapi.ErrNilContext
	}
	if s.i < s.n {
		s.i++
		text := s.text
		if text == "" {
			text = "x"
		}
		return aipapi.Event{Kind: aipapi.EventTextDelta, Delta: text}, nil
	}
	if s.i == s.n {
		s.i++
		return aipapi.Event{Kind: aipapi.EventResponseFinished}, nil
	}
	return aipapi.Event{}, io.EOF
}

func (s *benchTokenStream) Close() error { return nil }

func BenchmarkWriteStreamSSE_textDeltas(b *testing.B) {
	const n = 256
	ctx := context.Background()
	call := &aipapi.Call{}
	opts := EncodeOptions{CompletionID: "chatcmpl_bench", CreatedAt: 1}
	b.ReportAllocs()
	for b.Loop() {
		rec := httptest.NewRecorder()
		es := &benchTokenStream{n: n}
		if err := WriteStreamSSE(ctx, rec, call, es, opts); err != nil {
			b.Fatal(err)
		}
	}
}

// benchReadyTokenStream is the bench script stream plus buffered readiness:
// every remaining event reports ready, as under DELTA overload.
type benchReadyTokenStream struct{ benchTokenStream }

func (s *benchReadyTokenStream) EventReady(context.Context) bool { return s.i <= s.n }

type benchFlushWriter struct {
	hdr     http.Header
	buf     bytes.Buffer
	flushes int
}

func (w *benchFlushWriter) Header() http.Header { return w.hdr }
func (w *benchFlushWriter) WriteHeader(int)     {}
func (w *benchFlushWriter) Flush()              { w.flushes++ }
func (w *benchFlushWriter) Write(p []byte) (int, error) {
	return w.buf.Write(p)
}

// benchWriteStream40Wheel runs the #2555 40-byte-delta shape through the
// wheel pump and a flush-counting writer, returning the last iteration's
// underlying flush count. ready selects a stream whose events all report
// buffered readiness (burst) versus the plain script stream (per-event).
// The pair shares wheel, writer, and payload setup so flushes/op isolates
// coalescing; wall time stays directional only (shared host).
func benchWriteStream40Wheel(b *testing.B, ready bool) int {
	b.Helper()
	const n = 256
	wheel := stream.NewTimerWheel(stream.TimerWheelConfig{Tick: 5 * time.Millisecond, Workers: 1})
	b.Cleanup(func() { _ = wheel.Close() })
	ctx := stream.ContextWithKeepaliveInterval(stream.ContextWithTimerWheel(context.Background(), wheel), time.Hour)
	call := &aipapi.Call{}
	opts := EncodeOptions{CompletionID: "chatcmpl_benchburst", CreatedAt: 1}
	text := "0123456789abcdefghijklmnopqrstuvwxyzABCD" // exactly 40 bytes
	b.ReportAllocs()
	var w *benchFlushWriter
	for b.Loop() {
		w = &benchFlushWriter{hdr: http.Header{}}
		es := benchTokenStream{n: n, text: text}
		if ready {
			if err := WriteStreamSSE(ctx, w, call, &benchReadyTokenStream{es}, opts); err != nil {
				b.Fatal(err)
			}
		} else if err := WriteStreamSSE(ctx, w, call, &es, opts); err != nil {
			b.Fatal(err)
		}
	}
	if w == nil {
		return 0
	}
	return w.flushes
}

// BenchmarkWriteStreamSSE_textDeltas40Burst measures the same #2555 delta
// shape with every event already buffered: the pump coalesces the burst
// into batches of at most 64 events per flush. Compare flushes/op against
// BenchmarkWriteStreamSSE_textDeltas40WheelPerEvent (identical setup, no
// readiness) — that ratio, not wall time against the legacy-path bench,
// is the coalescing signal.
func BenchmarkWriteStreamSSE_textDeltas40Burst(b *testing.B) {
	b.ReportMetric(float64(benchWriteStream40Wheel(b, true)), "flushes/op")
}

// BenchmarkWriteStreamSSE_textDeltas40WheelPerEvent is the burst bench's
// control: identical wheel pump, writer, and payload, but the stream
// never reports buffered readiness, so every event flushes individually.
func BenchmarkWriteStreamSSE_textDeltas40WheelPerEvent(b *testing.B) {
	b.ReportMetric(float64(benchWriteStream40Wheel(b, false)), "flushes/op")
}

// BenchmarkWriteStreamSSE_textDeltas40B measures the #2555 typical delta:
// ~40 bytes of text per event through the real SSE write+flush path.
func BenchmarkWriteStreamSSE_textDeltas40B(b *testing.B) {
	const n = 256
	ctx := context.Background()
	call := &aipapi.Call{}
	opts := EncodeOptions{CompletionID: "chatcmpl_bench40", CreatedAt: 1}
	text := "0123456789abcdefghijklmnopqrstuvwxyzABCD" // exactly 40 bytes
	b.ReportAllocs()
	for b.Loop() {
		rec := httptest.NewRecorder()
		es := &benchTokenStream{n: n, text: text}
		if err := WriteStreamSSE(ctx, rec, call, es, opts); err != nil {
			b.Fatal(err)
		}
	}
}
