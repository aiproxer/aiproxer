package holdalive

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/core/stream"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/genpin"
)

type Config struct {
	Enabled  bool
	Interval time.Duration
}

var errProducerPinUnavailable = errors.New("holdalive: producer generation pin unavailable")

type result[T any] struct {
	value T
	err   error
}

// holdaliveProducerDiscardPanicReason is the fixed reason for a contained
// abandoned-result disposal panic. The signal carries this plus a bounded
// kind, never the raw recovered value, which may carry request material.
const holdaliveProducerDiscardPanicReason = "holdalive_producer_discard_panic"

// producerDiscardPanicKind maps a recovered disposer panic to a bounded safe
// token without invoking methods on the recovered value.
func producerDiscardPanicKind(recovered any) string {
	switch recovered {
	case context.Canceled:
		return "context_canceled"
	case context.DeadlineExceeded:
		return "context_deadline"
	}
	if _, ok := recovered.(error); ok {
		return "disposal_error_panic"
	}
	return "disposal_panic"
}

// reportProducerDiscardPanic makes a contained disposer panic visible as
// sanitized process diagnostics instead of crashing the process. Wait carries
// no logger, so the process default logger is the reporting channel;
// disposers must not use the response writer.
func reportProducerDiscardPanic(recovered any) {
	slog.Default().LogAttrs(context.Background(), slog.LevelError,
		"holdalive producer discard panicked",
		slog.String("reason", holdaliveProducerDiscardPanicReason),
		slog.String("cleanup_error_kind", producerDiscardPanicKind(recovered)),
	)
}

// discardAbandoned disposes an untransferred result with panic containment. A
// panicking disposer runs in this independently spawned producer goroutine,
// where an unrecovered panic would terminate the entire process beyond the
// reach of per-handler recovery. Report a sanitized diagnostic; the worker's
// outer boundary also contains panics raised by the diagnostic handler.
func discardAbandoned[T any](value T, discard func(T)) {
	defer func() {
		if r := recover(); r != nil {
			reportProducerDiscardPanic(r)
		}
	}()
	discard(value)
}

// cancelDrainGrace bounds how long Wait waits for fn to finish after ctx is canceled.
// It is a var (not a const) only so in-package tests can shorten it; production code
// must not mutate it.
var cancelDrainGrace = 5 * time.Second

// Wait runs fn and, while it is pending, optionally emits HTTP 102 Processing informational
// responses. 1xx responses do not commit the final status, so normal JSON/SSE error contracts remain intact.
//
// Ownership is transfer-or-dispose: every value fn produces is either handed to the
// caller (including a value returned alongside an error) or passed to discard exactly
// once. A producer panic returns a zero value and a typed error, with nothing
// to discard. discard may be nil when T carries no owned resource.
//
// Enabled mode keeps the existing producer, an unbuffered result rendezvous, an
// abandonment channel, and a producer-done channel. A successful receive transfers
// ownership. Cancellation closes abandonment, does not receive the result, and waits
// only for producer completion or cancelDrainGrace. The producer selects between
// transfer and abandonment: a selected transfer cannot also be discarded, and a
// result that becomes ready while cancellation is selected is disposed by the
// producer. A result produced after cancellation is always disposed. Otherwise,
// simultaneous transfer and cancellation keep plain select semantics.
//
// An idempotent abandonment signal is deferred before any writer/timer callback, so
// every wait exit — including a WriteHeader/Flush panic — disposes the eventual
// untransferred result without the (possibly gone) caller and without touching the
// abandoned writer. A transferred result is unaffected by that later signal. Panics
// from the writer propagate unchanged; disposers must not use the response writer.
//
// Goroutine allowlist justification (audited exception to the "no per-request handler
// goroutines" rule): emitting 102 Processing keepalives requires the Execute call and
// the status write to proceed concurrently, and the caller's ctx must propagate into
// fn. After the grace Wait returns ctx.Err() and the producer disposes its late
// result inline, so no cleanup waiter goroutine or buffered resource-bearing orphan
// remains. A fn that ignores ctx still bounds caller waiting; only a permanently
// blocked fn/Close outlives the grace.
func Wait[T any](ctx context.Context, w http.ResponseWriter, cfg Config, fn func(context.Context) (T, error), discard func(T)) (T, error) {
	if !cfg.Enabled || cfg.Interval <= 0 || w == nil {
		return fn(ctx)
	}
	resultCh := make(chan result[T])
	abandoned := make(chan struct{})
	producerDone := make(chan struct{})
	var abandonOnce sync.Once
	signalAbandon := func() {
		abandonOnce.Do(func() { close(abandoned) })
	}
	// Installed before any writer/timer callback: covers every wait exit,
	// including a WriteHeader/Flush panic during unwinding.
	defer signalAbandon()

	// Cancellation grace may expire before the producer and its disposer finish.
	// The handler's request lease cannot protect work that outlives the handler.
	var pin genpin.Pin
	if retainer, ok := genpin.FromContext(ctx); ok {
		var retained bool
		pin, retained = retainer.Retain(genpin.KindAsync)
		if !retained {
			var zero T
			return zero, errProducerPinUnavailable
		}
	}

	go func() {
		defer close(producerDone)
		defer func() {
			if r := recover(); r != nil {
				err := safety.Capture(safety.BoundaryWorker, "holdalive_producer_teardown", r)
				// A diagnostic handler can itself panic. Never let reporting
				// escape the worker or interfere with completion signaling.
				_ = safety.Call(safety.BoundaryWorker, "holdalive_producer_diagnostic", func() error {
					slog.ErrorContext(ctx, "holdalive producer teardown panicked", "error", err)
					return nil
				})
			}
		}()
		if pin != nil {
			defer pin.Release()
		}
		r, panicErr := safety.CallValue(safety.BoundaryWorker, "holdalive_producer", func() (result[T], error) {
			v, err := fn(ctx)
			return result[T]{value: v, err: err}, nil
		})
		if panicErr != nil {
			r.err = panicErr
		}
		if ctx.Err() == nil {
			select {
			case resultCh <- r:
				return
			case <-abandoned:
			}
		}
		switch {
		case panicErr != nil:
			slog.ErrorContext(ctx, "abandoned holdalive producer panicked", "error", panicErr)
		case discard != nil:
			discardAbandoned(r.value, discard)
		}
	}()

	// Idle cadence: a wheel slot when composition attached one (no
	// per-request timer), else the legacy per-request timer. The producer
	// goroutine above stays either way: fn itself blocks and must race
	// against cancellation with transfer-or-dispose ownership.
	var timer *time.Timer
	var timerC <-chan time.Time
	var notifyC <-chan struct{}
	var slot *stream.WheelSlot
	if wheel := stream.TimerWheelFromContext(ctx); wheel != nil {
		notify := make(chan struct{}, 1)
		notifyC = notify
		slot = wheel.NewSlot(cfg.Interval, func() {
			select {
			case notify <- struct{}{}:
			default:
			}
		})
		defer slot.Release()
	} else {
		timer = time.NewTimer(cfg.Interval)
		defer timer.Stop()
		timerC = timer.C
	}
	for {
		select {
		case r := <-resultCh:
			return r.value, r.err
		case <-ctx.Done():
			// Do not receive the result: the producer owns disposal from here.
			signalAbandon()
			select {
			case <-producerDone:
			case <-time.After(cancelDrainGrace):
			}
			var zero T
			return zero, ctx.Err()
		case <-notifyC:
			w.WriteHeader(http.StatusProcessing)
			slot.Touch()
		case <-timerC:
			w.WriteHeader(http.StatusProcessing)
			// net/http sends informational headers immediately. Flush here
			// would implicitly commit a final 200 before Execute completes.
			timer.Reset(cfg.Interval)
		}
	}
}
