package stream_test

import (
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/stream"
)

// BenchmarkTimerWheel_Touch measures the per-event hot path: one atomic
// load of the wheel tick plus one atomic store into the slot. No clock
// read, no lock, no wheel mutation.
func BenchmarkTimerWheel_Touch(b *testing.B) {
	w := stream.NewTimerWheel(stream.TimerWheelConfig{Tick: time.Hour, Workers: 1})
	defer func() { _ = w.Close() }()
	slot := w.NewSlot(time.Minute, func() {})
	defer slot.Release()
	b.ReportAllocs()
	for b.Loop() {
		slot.Touch()
	}
}

// BenchmarkKeepaliveWheel_recvReadyEvent is the wheel-backed counterpart of
// BenchmarkKeepalive_recvReadyEvent: same immediately-ready inner stream,
// idle arming via one slot Touch per Recv instead of a timer Reset.
func BenchmarkKeepaliveWheel_recvReadyEvent(b *testing.B) {
	wheel := stream.NewTimerWheel(stream.TimerWheelConfig{Workers: 1})
	defer func() { _ = wheel.Close() }()
	ka, err := stream.NewKeepalive(&immediateStream{}, stream.KeepaliveConfig{Interval: time.Minute, Wheel: wheel})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = ka.Close() }()

	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := ka.Recv(ctx); err != nil {
			b.Fatal(err)
		}
	}
}
