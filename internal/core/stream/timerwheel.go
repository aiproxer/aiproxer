package stream

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
)

// DefaultTimerWheelTick is the production wheel resolution. Due() counts
// whole ticks (ticks = ceil(interval/tick), lastActive = the tick counter at
// Touch), so a slot fires after a counted idle in ((ticks-1)*tick,
// ticks*tick]: for an interval that is a multiple of the tick (the
// production 12s at 250ms) that is up to one tick EARLY, (interval-tick,
// interval]; in general approximately [interval-tick, interval+tick], far
// inside client idle tolerances.
const DefaultTimerWheelTick = 250 * time.Millisecond

const (
	defaultTimerWheelWorkers = 4
	defaultTimerWheelQueue   = 1024
)

// TimerWheelConfig sizes a [TimerWheel]. Zero fields select production
// defaults; tests pass a short Tick.
type TimerWheelConfig struct {
	Tick    time.Duration
	Workers int
	Queue   int
}

// TimerWheel is a shared, process-owned idle-timer wheel: one ticker
// goroutine plus a small bounded worker pool serve every registered slot,
// replacing one time.Timer (and its runtime registration) per stream.
//
// The wheel owns no per-slot goroutines. A slot's callback runs on a pool
// worker, so a callback blocked on a wedged client occupies one worker but
// can never stall the tick loop or dispatch to other slots; when the job
// queue is full the tick loop drops the dispatch and retries it next tick.
//
// Lifecycle is explicit: composition constructs the wheel, injects it (see
// [ContextWithTimerWheel]), and calls Close exactly through its owner
// deferred closes. There is no package-level wheel.
type TimerWheel struct {
	tickDur time.Duration
	now     atomic.Uint64

	mu    sync.Mutex
	slots map[*WheelSlot]struct{}

	jobs      chan *WheelSlot
	done      chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// NewTimerWheel starts the tick loop and worker pool immediately.
func NewTimerWheel(cfg TimerWheelConfig) *TimerWheel {
	tick := cfg.Tick
	if tick <= 0 {
		tick = DefaultTimerWheelTick
	}
	workers := cfg.Workers
	if workers <= 0 {
		workers = defaultTimerWheelWorkers
	}
	queue := cfg.Queue
	if queue <= 0 {
		queue = defaultTimerWheelQueue
	}
	w := &TimerWheel{
		tickDur: tick,
		slots:   make(map[*WheelSlot]struct{}),
		jobs:    make(chan *WheelSlot, queue),
		done:    make(chan struct{}),
	}
	w.wg.Go(w.loop)
	for range workers {
		w.wg.Go(w.worker)
	}
	return w
}

// Close stops the tick loop and drains the worker pool. It is idempotent.
// Slots registered afterwards never fire; releasing any slot stays safe.
func (w *TimerWheel) Close() error {
	if w == nil {
		return nil
	}
	w.closeOnce.Do(func() { close(w.done) })
	w.wg.Wait()
	return nil
}

func (w *TimerWheel) loop() {
	defer func() {
		if r := recover(); r != nil {
			_ = safety.Capture(safety.BoundaryWorker, "stream_timerwheel_loop", r)
		}
		if w.jobs != nil {
			close(w.jobs)
		}
	}()
	ticker := time.NewTicker(w.tickDur)
	defer ticker.Stop()
	for {
		select {
		case <-w.done:
			return
		case <-ticker.C:
			w.step()
		}
	}
}

// step advances the tick counter and dispatches every due slot. Dispatch is
// non-blocking: a full queue drops the slot until the next tick.
func (w *TimerWheel) step() {
	now := w.now.Add(1)
	w.mu.Lock()
	var due []*WheelSlot
	for s := range w.slots {
		if now-s.lastActive.Load() >= s.intervalTicks {
			due = append(due, s)
		}
	}
	w.mu.Unlock()
	for _, s := range due {
		select {
		case w.jobs <- s:
		default:
		}
	}
}

func (w *TimerWheel) worker() {
	for s := range w.jobs {
		s.run()
	}
}

func (w *TimerWheel) register(s *WheelSlot) {
	w.mu.Lock()
	w.slots[s] = struct{}{}
	w.mu.Unlock()
}

func (w *TimerWheel) unregister(s *WheelSlot) {
	w.mu.Lock()
	delete(w.slots, s)
	w.mu.Unlock()
}

// WheelSlot is one stream's idle registration on a [TimerWheel].
type WheelSlot struct {
	wheel         *TimerWheel
	intervalTicks uint64
	fn            func()

	lastActive atomic.Uint64
	closed     atomic.Bool

	// mu gates inflight.Add against Release's Wait so a callback can never
	// be admitted after Release starts waiting.
	mu       sync.Mutex
	inflight sync.WaitGroup

	// releaseDone closes once the first Release has waited out every
	// in-flight callback; concurrent later Release callers wait on it so no
	// Release caller can return while a callback is still running.
	releaseDone chan struct{}
}

// NewSlot registers fn to run on a wheel worker once the slot has been idle
// for at least interval (quantized to the tick counter; see
// DefaultTimerWheelTick). An interval <= 0 clamps to one tick — the minimum
// cadence — rather than converting to a huge tick count that never fires.
// The callback owns re-arming: it calls Touch when it wants the next fire
// one interval later (after a successful keepalive write); without a Touch
// the slot stays due and retries next tick.
func (w *TimerWheel) NewSlot(interval time.Duration, fn func()) *WheelSlot {
	ticks := uint64(1)
	if interval > 0 {
		ticks = uint64(interval / w.tickDur)
		if interval%w.tickDur != 0 {
			ticks++
		}
	}
	s := &WheelSlot{wheel: w, intervalTicks: ticks, fn: fn, releaseDone: make(chan struct{})}
	s.lastActive.Store(w.now.Load())
	w.register(s)
	return s
}

// Touch marks the slot active now. It is one atomic load of the wheel tick
// plus one atomic store: no clock read, no lock, no wheel mutation, so it
// stays safe on the per-event hot path.
func (s *WheelSlot) Touch() {
	s.lastActive.Store(s.wheel.now.Load())
}

// Due reports whether the slot has been idle at least its interval and has
// not been released. Callbacks recheck Due after acquiring their write lock
// so a keepalive that lost the race to a real event is dropped.
func (s *WheelSlot) Due() bool {
	if s.closed.Load() {
		return false
	}
	return s.wheel.now.Load()-s.lastActive.Load() >= s.intervalTicks
}

// Release deregisters the slot and waits for any in-flight callback to
// finish, so no callback can touch the caller's writer after Release
// returns. Every caller waits: a concurrent second Release blocks until the
// first has waited out the in-flight callbacks. Release is idempotent and
// safe concurrently with Touch.
//
// Release must NOT be called from the slot's own callback: the callback is
// itself in flight, so Release would wait for itself and deadlock the
// worker. Touch from a callback is fine (pure atomic).
func (s *WheelSlot) Release() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.closed.Load() {
		done := s.releaseDone
		s.mu.Unlock()
		<-done
		return
	}
	s.closed.Store(true)
	s.mu.Unlock()
	s.wheel.unregister(s)
	s.inflight.Wait()
	close(s.releaseDone)
}

func (s *WheelSlot) run() {
	s.mu.Lock()
	if s.closed.Load() {
		s.mu.Unlock()
		return
	}
	s.inflight.Add(1)
	s.mu.Unlock()
	defer s.inflight.Done()
	defer func() {
		if r := recover(); r != nil {
			_ = safety.Capture(safety.BoundaryWorker, "stream_timerwheel_slot", r)
		}
	}()
	if !s.Due() {
		return
	}
	s.fn()
}

type timerWheelKey struct{}

// ContextWithTimerWheel attaches the composition-owned wheel to a request
// context, mirroring ContextWithKeepaliveInterval. A nil wheel or context
// leaves the context unchanged.
func ContextWithTimerWheel(ctx context.Context, w *TimerWheel) context.Context {
	if ctx == nil || w == nil {
		return ctx
	}
	return context.WithValue(ctx, timerWheelKey{}, w)
}

// TimerWheelFromContext returns the attached wheel, or nil when composition
// supplied none (callers then keep their legacy timer path).
func TimerWheelFromContext(ctx context.Context) *TimerWheel {
	if ctx == nil {
		return nil
	}
	w, _ := ctx.Value(timerWheelKey{}).(*TimerWheel)
	return w
}
