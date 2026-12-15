package frontendpipe

import (
	"context"
	"net/http"
	"sync/atomic"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// maxFlushBatchEvents bounds one coalesced flush batch: at most this many
// already-buffered events are handled between underlying flushes, so a
// sustained backlog still flushes regularly and keepalive starvation stays
// impossible.
const maxFlushBatchEvents = 64

type flushBatchKey struct{}

// FlushBatch is an opt-in http.Flusher a dialect encoder writes through
// instead of the raw ResponseWriter flusher. While the pump handles a batch
// of already-buffered events it suppresses Flush calls; at batch end it
// flushes the underlying writer exactly once when the batch requested any
// flush. Outside a batch (and before the first batch) Flush passes straight
// through, so pre-pump framing and failure-frame writes keep today's
// immediate flush behavior.
//
// A FlushBatch is single-stream state: attach it to the request context
// with NewFlushBatch, hand the derived context to the pump, and use the
// batch as the Flusher for every per-event write in between. Dialects that
// never attach one keep the existing per-event loop untouched.
type FlushBatch struct {
	fl         http.Flusher
	suppressed atomic.Bool
	dirty      atomic.Bool
	eventDirty atomic.Bool
}

// NewFlushBatch wraps fl in a FlushBatch and returns the context carrying
// it for PumpSSEWithFailure.
func NewFlushBatch(ctx context.Context, fl http.Flusher) (*FlushBatch, context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	b := &FlushBatch{fl: fl}
	return b, context.WithValue(ctx, flushBatchKey{}, b)
}

// FlushBatchFromContext returns the batch attached by NewFlushBatch, or nil
// when the deployment did not opt this stream into flush batching.
func FlushBatchFromContext(ctx context.Context) *FlushBatch {
	if ctx == nil {
		return nil
	}
	b, _ := ctx.Value(flushBatchKey{}).(*FlushBatch)
	return b
}

// Flush implements http.Flusher. During a pump batch it only records that
// the batch wants a flush at its end; otherwise it delegates immediately.
func (b *FlushBatch) Flush() {
	if b == nil || b.fl == nil {
		return
	}
	if b.suppressed.Load() {
		b.dirty.Store(true)
		b.eventDirty.Store(true)
		return
	}
	b.fl.Flush()
}

func (b *FlushBatch) beginBatch() {
	if b == nil {
		return
	}
	b.dirty.Store(false)
	b.eventDirty.Store(false)
	b.suppressed.Store(true)
}

// beginEvent clears the per-event flush signal checked by eventWrote, so a
// zero-output event after an earlier writer cannot refresh keepalive activity.
func (b *FlushBatch) beginEvent() {
	if b == nil {
		return
	}
	b.eventDirty.Store(false)
}

// eventWrote reports whether the current event requested a flush through the
// batch (i.e. emitted downstream bytes).
func (b *FlushBatch) eventWrote() bool {
	return b != nil && b.eventDirty.Load()
}

// endBatch leaves suppression and reports whether it flushed underlying bytes.
// The caller stamps keepalive activity from this result after the flush
// completes, never before a potentially slow underlying flush.
func (b *FlushBatch) endBatch() bool {
	if b == nil {
		return false
	}
	b.suppressed.Store(false)
	b.eventDirty.Store(false)
	if b.dirty.Swap(false) && b.fl != nil {
		b.fl.Flush()
		return true
	}
	return false
}

// eventReadyStream is the optional readiness peek a stream may implement:
// EventReady reports whether the next event is already buffered and the
// following Recv can return it without reading the underlying source again.
// It must never block, read, syscall, or consume an event; any doubt is
// false. The pump uses it only to coalesce flushes over events that are
// already here — Recv remains the sole dispatch path for every event.
type eventReadyStream interface {
	EventReady(ctx context.Context) bool
}

// StreamEventReady reports whether s can produce its next event without
// reading its underlying source again. Streams that do not implement the
// peek, and peeks that panic, report false (per-event behavior). This is
// the single panic-recovery boundary for peeks: forwarding wrappers
// assert directly and let this call contain any panic in the chain.
func StreamEventReady(ctx context.Context, s aipapi.EventStream) (ready bool) {
	if s == nil || ctx == nil || ctx.Err() != nil {
		return false
	}
	peeker, ok := s.(eventReadyStream)
	if !ok {
		return false
	}
	if err := safety.Call(safety.BoundaryWorker, "frontendpipe_event_ready", func() error {
		ready = peeker.EventReady(ctx)
		return nil
	}); err != nil {
		return false
	}
	return ready
}
