package stream_test

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/stream"
	"github.com/stretchr/testify/require"
)

func newTestWheel(t *testing.T, tick time.Duration) *stream.TimerWheel {
	t.Helper()
	w := stream.NewTimerWheel(stream.TimerWheelConfig{Tick: tick, Workers: 2})
	t.Cleanup(func() { _ = w.Close() })
	return w
}

func TestTimerWheel_firesWithinToleranceOnSilentSlot(t *testing.T) {
	t.Parallel()
	w := newTestWheel(t, 5*time.Millisecond)
	var fires atomic.Int64
	start := time.Now()
	var slot *stream.WheelSlot
	slot = w.NewSlot(50*time.Millisecond, func() {
		fires.Add(1)
		slot.Touch()
	})
	require.Eventually(t, func() bool { return fires.Load() >= 1 }, 2*time.Second, 2*time.Millisecond)
	elapsed := time.Since(start)
	require.GreaterOrEqual(t, elapsed, 40*time.Millisecond, "fired before interval: %v", elapsed)
	require.Less(t, elapsed, 400*time.Millisecond, "fired late: %v", elapsed)
	slot.Release()
}

func TestTimerWheel_touchSuppressesFireUntilIdle(t *testing.T) {
	t.Parallel()
	w := newTestWheel(t, 5*time.Millisecond)
	var fires atomic.Int64
	slot := w.NewSlot(60*time.Millisecond, func() { fires.Add(1) })
	defer slot.Release()

	deadline := time.Now().Add(240 * time.Millisecond)
	for time.Now().Before(deadline) {
		slot.Touch()
		<-time.After(20 * time.Millisecond)
	}
	require.Equal(t, int64(0), fires.Load(), "active slot must not fire spuriously")
	require.Eventually(t, func() bool { return fires.Load() >= 1 }, 2*time.Second, 2*time.Millisecond,
		"idle slot must fire after touching stops")
}

func TestTimerWheel_releaseStopsCallbacks(t *testing.T) {
	t.Parallel()
	w := newTestWheel(t, 5*time.Millisecond)
	var fires atomic.Int64
	slot := w.NewSlot(20*time.Millisecond, func() { fires.Add(1) })
	slot.Release()
	slot.Release() // idempotent
	<-time.After(120 * time.Millisecond)
	require.Equal(t, int64(0), fires.Load())
}

func TestTimerWheel_closeStopsAndIsIdempotent(t *testing.T) {
	t.Parallel()
	w := stream.NewTimerWheel(stream.TimerWheelConfig{Tick: 5 * time.Millisecond, Workers: 1})
	var fires atomic.Int64
	slot := w.NewSlot(15*time.Millisecond, func() { fires.Add(1) })
	require.NoError(t, w.Close())
	require.NoError(t, w.Close())
	<-time.After(100 * time.Millisecond)
	require.Equal(t, int64(0), fires.Load())
	slot.Release() // safe after wheel close
}

func TestTimerWheel_callbackPanicContainedAndOthersStillFire(t *testing.T) {
	t.Parallel()
	w := newTestWheel(t, 5*time.Millisecond)
	bad := w.NewSlot(15*time.Millisecond, func() { panic("slot boom") })
	defer bad.Release()
	var fires atomic.Int64
	good := w.NewSlot(15*time.Millisecond, func() { fires.Add(1) })
	defer good.Release()
	require.Eventually(t, func() bool { return fires.Load() >= 1 }, 2*time.Second, 2*time.Millisecond)
}

func TestTimerWheel_goroutinesReturnToBaselineAfterClose(t *testing.T) {
	t.Parallel()
	runtime.GC()
	baseline := runtime.NumGoroutine()
	w := stream.NewTimerWheel(stream.TimerWheelConfig{Tick: 5 * time.Millisecond, Workers: 3})
	slot := w.NewSlot(time.Hour, func() {})
	require.NoError(t, w.Close())
	slot.Release()
	for range 300 {
		runtime.GC()
		if runtime.NumGoroutine() <= baseline+1 {
			return
		}
		runtime.Gosched()
	}
	t.Fatalf("goroutine leak suspected after wheel Close: baseline=%d now=%d", baseline, runtime.NumGoroutine())
}

func TestTimerWheel_contextRoundTrip(t *testing.T) {
	t.Parallel()
	require.Nil(t, stream.TimerWheelFromContext(context.Background()))
	w := newTestWheel(t, 5*time.Millisecond)
	ctx := stream.ContextWithTimerWheel(context.Background(), w)
	require.Same(t, w, stream.TimerWheelFromContext(ctx))
}

func TestTimerWheel_concurrentSecondReleaseWaitsForInflight(t *testing.T) {
	t.Parallel()
	w := newTestWheel(t, 5*time.Millisecond)
	entered := make(chan struct{}, 16)
	unblock := make(chan struct{})
	var unblockOnce sync.Once
	unblockAll := func() { unblockOnce.Do(func() { close(unblock) }) }
	defer unblockAll()
	var finished atomic.Bool
	slot := w.NewSlot(15*time.Millisecond, func() {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-unblock
		finished.Store(true)
	})
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("callback never entered")
	}
	firstDone := make(chan struct{})
	go func() { slot.Release(); close(firstDone) }()
	<-time.After(80 * time.Millisecond) // first Release is inside the in-flight wait
	secondDone := make(chan struct{})
	go func() { slot.Release(); close(secondDone) }()
	select {
	case <-secondDone:
		t.Fatal("concurrent second Release returned while a callback was still in flight")
	case <-time.After(150 * time.Millisecond):
	}
	unblockAll()
	for _, done := range []chan struct{}{firstDone, secondDone} {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("Release did not return after callback finished")
		}
	}
	require.True(t, finished.Load(), "Release returned before the in-flight callback finished")
}

func TestTimerWheel_nonPositiveIntervalClampedToOneTick(t *testing.T) {
	t.Parallel()
	w := newTestWheel(t, 5*time.Millisecond)
	var zeroFires, negFires atomic.Int64
	var zero, neg *stream.WheelSlot
	zero = w.NewSlot(0, func() { zeroFires.Add(1); zero.Touch() })
	defer zero.Release()
	neg = w.NewSlot(-time.Second, func() { negFires.Add(1); neg.Touch() })
	defer neg.Release()
	require.Eventually(t, func() bool { return zeroFires.Load() >= 1 }, 2*time.Second, 2*time.Millisecond,
		"zero interval must clamp to one tick and fire")
	require.Eventually(t, func() bool { return negFires.Load() >= 1 }, 2*time.Second, 2*time.Millisecond,
		"negative interval must clamp to one tick, not convert to a huge tick count")
}
