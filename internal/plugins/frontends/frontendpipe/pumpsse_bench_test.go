package frontendpipe_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/stream"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// endlessStream yields an unbounded sequence of ready events.
type endlessStream struct{}

func (s *endlessStream) Recv(ctx context.Context) (aipapi.Event, error) {
	if ctx == nil {
		return aipapi.Event{}, aipapi.ErrNilContext
	}
	return aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "x"}, nil
}
func (s *endlessStream) Close() error { return nil }

// benchWriter discards bytes with no locking: the pump under test is the
// only writer in these benches (interval is one hour, keepalive never fires).
type benchWriter struct{ n int }

func (w *benchWriter) Header() http.Header         { return http.Header{} }
func (w *benchWriter) WriteHeader(int)             {}
func (w *benchWriter) Flush()                      {}
func (w *benchWriter) Write(p []byte) (int, error) { w.n += len(p); return len(p), nil }

const pumpBenchEvents = 128

func pumpBenchHandle(w *benchWriter) func(aipapi.Event) (bool, error) {
	n := 0
	return func(aipapi.Event) (bool, error) {
		n++
		_, _ = w.Write([]byte("data: x\n\n"))
		return n >= pumpBenchEvents, nil
	}
}

// BenchmarkPumpSSE_readyEvent measures the legacy pump (Keepalive-wrapped
// stream, reader goroutine) at 128 ready events per iteration.
func BenchmarkPumpSSE_readyEvent(b *testing.B) {
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		w := &benchWriter{}
		if err := frontendpipe.PumpSSE(ctx, w, &endlessStream{}, nil, pumpBenchHandle(w)); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(pumpBenchEvents, "ev/op")
}

// BenchmarkPumpSSEWithWheel_readyEvent measures the direct wheel pump at
// the same 128 ready events per iteration.
func BenchmarkPumpSSEWithWheel_readyEvent(b *testing.B) {
	wheel := stream.NewTimerWheel(stream.TimerWheelConfig{Workers: 1})
	defer func() { _ = wheel.Close() }()
	ctx := stream.ContextWithKeepaliveInterval(stream.ContextWithTimerWheel(context.Background(), wheel), time.Hour)
	b.ReportAllocs()
	for b.Loop() {
		w := &benchWriter{}
		if err := frontendpipe.PumpSSE(ctx, w, &endlessStream{}, nil, pumpBenchHandle(w)); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(pumpBenchEvents, "ev/op")
}
