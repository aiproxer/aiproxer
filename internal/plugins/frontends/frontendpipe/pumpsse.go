package frontendpipe

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/core/stream"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// PumpSSE wraps es with recovery keepalive, pumps canonical events through handle until
// it returns done or an error, and closes es on exit (joining close errors).
func PumpSSE(ctx context.Context, w http.ResponseWriter, es aipapi.EventStream, eofWithoutDone error, handle func(aipapi.Event) (done bool, err error)) (err error) {
	return PumpSSEWithFailure(ctx, w, es, eofWithoutDone, handle, nil)
}

// PumpSSEWithFailure reports receive and encoding failures through the wire
// adapter before returning the original error for operator diagnostics. It never
// emits a second terminal for a Close failure after successful completion.
//
// When ctx carries a composition-owned [stream.TimerWheel], the pump takes
// the goroutine-free path: it reads es directly on this handler goroutine
// and a wheel worker writes keepalive comments under the same write mutex
// that guards handle, so concurrent writes can never interleave bytes.
// Without a wheel it keeps the legacy Keepalive-wrapped path.
func PumpSSEWithFailure(ctx context.Context, w http.ResponseWriter, es aipapi.EventStream, eofWithoutDone error, handle func(aipapi.Event) (done bool, err error), failure func(error) error) (err error) {
	completed := false
	terminalStatus := ""
	terminalSuccess := false
	var owned aipapi.EventStream
	// Register cleanup first so failure delivery runs before this potentially
	// blocking Close. Cleanup stays synchronous and has exactly one owner.
	defer func() {
		if owned != nil {
			if cerr := owned.Close(); cerr != nil {
				err = errors.Join(err, fmt.Errorf("stream: close event stream: %w", cerr))
			}
		}
		if err == nil && completed && terminalSuccess {
			NotePrefixConsumption(ctx, terminalStatus)
		}
	}()
	defer func() {
		if err != nil && !completed && failure != nil && ctx.Err() == nil {
			err = errors.Join(err, failure(err))
		}
	}()
	if es == nil {
		return aipapi.ErrNilEventStream
	}
	wheel := stream.TimerWheelFromContext(ctx)
	if wheel != nil {
		owned = &onceCloseStream{EventStream: ObserveIngressAcceptance(ctx, es)}
	} else {
		ka, kerr := stream.WrapRecoveryKeepaliveInterval(es, stream.KeepaliveIntervalFromContext(ctx))
		if kerr != nil {
			return kerr
		}
		owned = ObserveIngressAcceptance(ctx, ka)
	}

	fl, ok := w.(http.Flusher)
	if !ok {
		return fmt.Errorf("stream: ResponseWriter is not a Flusher")
	}
	if wheel != nil {
		return pumpSSEDirect(ctx, w, fl, wheel, owned, eofWithoutDone, handle, &delivered{completed: &completed, terminalStatus: &terminalStatus, terminalSuccess: &terminalSuccess})
	}
	es = owned
	// Legacy path: no flush batching. The keepalive reader goroutine wraps
	// es upstream of this loop and cannot report buffered readiness
	// safely (its Recv may already hold the next event in flight), so
	// StreamEventReady is always false here and a batch loop would be dead
	// code. The dialect's FlushBatch, when attached, never enters a batch
	// on this path, so its Flush passes straight through per event.
	for {
		var ev aipapi.Event
		ev, err = es.Recv(ctx)
		if errors.Is(err, io.EOF) {
			if eofWithoutDone != nil {
				return eofWithoutDone
			}
			return fmt.Errorf("stream: ended without terminal event")
		}
		if err != nil {
			return err
		}
		if ev.Kind == aipapi.EventWarning && ev.WarningCode == stream.KeepaliveEventCode {
			if _, err = io.WriteString(w, ": keepalive\n\n"); err != nil {
				return err
			}
			fl.Flush()
			continue
		}
		if ev.Kind == aipapi.EventError {
			return aipapi.NewStreamError(ev.ErrorCode, ev.ErrorMessage)
		}
		var done bool
		done, err = handle(ev)
		completed = done && err == nil
		terminalSuccess = completed && ev.Kind == aipapi.EventResponseFinished
		terminalStatus = ev.ResponseStatus
		if done || err != nil {
			return err
		}
	}
}

type delivered struct {
	completed       *bool
	terminalStatus  *string
	terminalSuccess *bool
}

// onceCloseStream makes the underlying Close run exactly once while every
// caller observes the same result. The direct pump closes the stream from
// the context-abort watcher and from its deferred cleanup.
type onceCloseStream struct {
	aipapi.EventStream
	once sync.Once
	err  error
}

func (s *onceCloseStream) Close() error {
	s.once.Do(func() {
		s.err = safety.Call(safety.BoundaryWorker, "frontendpipe_close_stream", func() error {
			return s.EventStream.Close()
		})
	})
	return s.err
}

// EventReady forwards the readiness peek to the wrapped stream without
// touching the once-close state: a peek consumes nothing. Forwarding is
// a direct assertion like every other wrapper; the pump's top-level
// StreamEventReady call owns the single panic-recovery boundary.
func (s *onceCloseStream) EventReady(ctx context.Context) bool {
	if ctx == nil || ctx.Err() != nil {
		return false
	}
	peeker, ok := s.EventStream.(eventReadyStream)
	return ok && peeker.EventReady(ctx)
}

// pumpSSEDirect is the goroutine-free pump used when a timer wheel is
// attached to ctx. This goroutine blocks in Recv; cancellation reaches a
// ctx-ignoring inner Recv through the single AfterFunc close (Close is the
// documented unblock for body reads), and the caller's ctx error wins over
// whatever the aborted read returns. A failed keepalive write closes the
// owned stream the same way, so a dead peer terminates the pump instead of
// retrying every tick while Recv stays blocked. Activity is stamped (Touch)
// under writeMu only after downstream bytes actually reach the flusher —
// after handle on the batchless path, after the inner-warning comment, or
// after endBatch's underlying flush — so a slow handle or slow batch flush
// cannot be followed by an immediate keepalive and none can slip between a
// terminal handle and Release. The wheel slot is released before return and
// Release waits out any in-flight keepalive write, so nothing writes after
// the terminal event or after deferred stream Close.
func pumpSSEDirect(ctx context.Context, w http.ResponseWriter, fl http.Flusher, wheel *stream.TimerWheel, owned aipapi.EventStream, eofWithoutDone error, handle func(aipapi.Event) (done bool, err error), out *delivered) error {
	if ctx == nil {
		return aipapi.ErrNilContext
	}
	var writeMu sync.Mutex
	// NewSlot registers the slot with the wheel before returning it, so a
	// callback dispatched in that window cannot yet see the assignment.
	// The callback loads the slot through this atomic cell and tolerates nil
	// (dropped dispatch; the slot stays due and retries next tick).
	var slotRef atomic.Pointer[stream.WheelSlot]
	slot := wheel.NewSlot(stream.KeepaliveIntervalFromContext(ctx), func() {
		s := slotRef.Load()
		if s == nil || ctx.Err() != nil || !writeMu.TryLock() {
			return
		}
		defer writeMu.Unlock()
		if !s.Due() {
			return
		}
		if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
			_ = owned.Close()
			return
		}
		fl.Flush()
		s.Touch()
	})
	slotRef.Store(slot)
	defer slot.Release()
	stopAbort := context.AfterFunc(ctx, func() { _ = owned.Close() })
	defer stopAbort()

	batch := FlushBatchFromContext(ctx)
	// recvErr maps a batch Recv failure exactly as the blocking-first-event
	// path does: caller cancellation wins, then the EOF-shaped endings.
	recvErr := func(err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, io.EOF) {
			if eofWithoutDone != nil {
				return eofWithoutDone
			}
			return fmt.Errorf("stream: ended without terminal event")
		}
		return err
	}
	endBatch := func() {
		if batch == nil {
			return
		}
		writeMu.Lock()
		if batch.endBatch() {
			slot.Touch()
		}
		writeMu.Unlock()
	}

	for {
		ev, err := pumpRecv(ctx, owned)
		if err != nil {
			return recvErr(err)
		}
		batch.beginBatch()
		var batchErr error
		stop := false
		for count := 1; ; {
			if ev.Kind == aipapi.EventWarning && ev.WarningCode == stream.KeepaliveEventCode {
				writeMu.Lock()
				_, werr := io.WriteString(w, ": keepalive\n\n")
				if werr == nil {
					if batch != nil {
						batch.Flush()
					} else {
						fl.Flush()
						slot.Touch()
					}
				}
				writeMu.Unlock()
				if werr != nil {
					batchErr = werr
				}
				break
			}
			if ev.Kind == aipapi.EventError {
				batchErr = aipapi.NewStreamError(ev.ErrorCode, ev.ErrorMessage)
				break
			}
			writeMu.Lock()
			if batch != nil {
				batch.beginEvent()
			}
			done, herr := handle(ev)
			// Activity is downstream output, not handler success: a handle
			// call that emitted nothing (e.g. an encoder-dropped late
			// reasoning delta) must not reset the keepalive deadline, or
			// a sustained zero-output phase starves keepalives entirely.
			// With a batch attached, only an event that requested a flush
			// counts here (endBatch additionally stamps after the underlying
			// flush completes); without one, handle success keeps the
			// pre-existing meaning for dialects that never filter.
			if herr == nil && (batch == nil || batch.eventWrote()) {
				slot.Touch()
			}
			*out.completed = done && herr == nil
			*out.terminalSuccess = *out.completed && ev.Kind == aipapi.EventResponseFinished
			*out.terminalStatus = ev.ResponseStatus
			writeMu.Unlock()
			if done || herr != nil {
				batchErr = herr
				stop = true
				break
			}
			if batch == nil || count >= maxFlushBatchEvents || !StreamEventReady(ctx, owned) {
				break
			}
			count++
			ev, err = pumpRecv(ctx, owned)
			if err != nil {
				batchErr = recvErr(err)
				break
			}
		}
		endBatch()
		if batchErr != nil {
			return batchErr
		}
		if stop {
			return nil
		}
	}
}

// pumpRecv contains a panic from the inner Recv on this goroutine with the
// same safety boundary the legacy reader goroutine used, surfacing it as
// the returned error instead of crashing the handler.
func pumpRecv(ctx context.Context, s aipapi.EventStream) (ev aipapi.Event, err error) {
	defer func() {
		if r := recover(); r != nil {
			ev = aipapi.Event{}
			err = safety.Capture(safety.BoundaryWorker, "frontendpipe_pump_recv", r)
		}
	}()
	return s.Recv(ctx)
}
