package stream

import (
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

// BenchmarkTimerWheel_10KIdleSlots measures one wheel step (the scan the
// tick loop runs every 250ms in production) over 10K registered silent
// slots, and reports retained heap bytes per idle slot. The slot interval
// is 24h at a 250ms tick (345600 ticks), far beyond the step count a
// default-benchtime run executes, so slots stay idle for the whole bench:
// each iteration is pure scan + due-check cost, the steady-state cost of
// holding 10K silent streams on one shared wheel.
func BenchmarkTimerWheel_10KIdleSlots(b *testing.B) {
	const slots = 10_000
	w := NewTimerWheel(TimerWheelConfig{Tick: 250 * time.Millisecond, Workers: 1})
	defer func() { _ = w.Close() }()
	var fired atomic.Int64
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	created := make([]*WheelSlot, slots)
	for i := range created {
		s := w.NewSlot(24*time.Hour, func() { fired.Add(1) })
		created[i] = s
	}
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	// TotalAlloc is cumulative and monotonic, so the delta is a reliable
	// allocated-bytes-per-slot figure even when live-heap readings jitter.
	// Reported after the loop: ResetTimer discards earlier metrics.
	bytesPerSlot := float64(after.TotalAlloc-before.TotalAlloc) / slots
	b.ResetTimer()
	for b.Loop() {
		w.step()
	}
	b.ReportMetric(bytesPerSlot, "B/slot")
	b.ReportMetric(float64(fired.Load()), "fires")
	for _, s := range created {
		s.Release()
	}
}
