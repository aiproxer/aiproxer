package openresponses

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/execerr"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	proto "github.com/aiproxer/aiproxer/internal/plugins/protocols/openresponses"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

const maxStreamingEvents = 100_000

// maxStreamingBatchEvents bounds one coalesced flush batch in the streaming
// handler: at most this many already-buffered canonical events are processed
// between held-seam flushes.
const maxStreamingBatchEvents = 64

type sseFlusher interface {
	Flush()
}

// sseResponseWriter is a response-writer seam for SSE streams. It sets the SSE
// headers exactly once, immediately before the first event bytes reach the
// underlying writer, and derives its committed state from the actual write
// result rather than from the success of the enclosing event. Once any bytes
// have been accepted (n > 0) or a write succeeded, the response is committed:
// callers must then only terminate/cleanup and must never attempt a JSON error
// response or header mutation. A failure with zero bytes accepted keeps the
// seam uncommitted so a normal JSON error is still possible.
type sseResponseWriter struct {
	w         http.ResponseWriter
	committed bool
	// held suppresses underlying flushes while the streaming drive
	// coalesces a batch of already-buffered events: both the protocol
	// writer's internal per-event flush and the handler's explicit flush
	// land here, and only a batch-boundary flushNow reaches the client.
	held bool
	// dirty records bytes written (or a flush requested) while held, so
	// flushNow flushes exactly the batches that produced transport work
	// and never spends a syscall on a zero-write batch.
	dirty bool
}

func (s *sseResponseWriter) Header() http.Header {
	return s.w.Header()
}

func (s *sseResponseWriter) Write(p []byte) (int, error) {
	var n int
	var err error
	if !s.committed {
		h := s.w.Header()
		h.Set("Content-Type", "text/event-stream")
		h.Set("Cache-Control", "no-cache")
		h.Set("Connection", "keep-alive")
		n, err = s.w.Write(p)
		if n > 0 || err == nil {
			s.committed = true
		}
	} else {
		n, err = s.w.Write(p)
	}
	if s.held && (n > 0 || err == nil) {
		s.dirty = true
	}
	return n, err
}

func (s *sseResponseWriter) Flush() {
	if s.held {
		// A held flush reaches no transport, so it must not mark the seam
		// committed: commitment stays a write-derived fact until the
		// batch-end flushNow actually flushes. It only records that this
		// batch wants its one flush at the batch boundary.
		s.dirty = true
		return
	}
	// net/http may commit the response when Flush is called even if no body
	// write reached the underlying writer. Keep the seam's state aligned with
	// that transport behavior so callers never attempt a JSON fallback after a
	// flush has committed headers.
	if !s.committed {
		s.committed = true
	}
	if f, ok := s.w.(sseFlusher); ok {
		f.Flush()
	}
}

// flushNow forces one underlying flush at a batch boundary while the seam
// stays held for the next batch. A batch that wrote nothing flushes
// nothing: an underlying flush would commit headers before the SSE
// content type is set.
func (s *sseResponseWriter) flushNow() {
	if !s.committed || !s.dirty {
		return
	}
	s.dirty = false
	if f, ok := s.w.(sseFlusher); ok {
		f.Flush()
	}
}

func (h *Handler) serveStreaming(ctx context.Context, w http.ResponseWriter, stream aipapi.EventStream, decoded *DecodedCreate, responseID string, custody *reservationCustody) {
	fallbackModel := ""
	if decoded != nil {
		fallbackModel = decoded.Model
	}
	h.serveStreamingWithModel(ctx, w, stream, decoded, fallbackModel, responseID, custody)
}

func (h *Handler) serveStreamingWithModel(ctx context.Context, w http.ResponseWriter, stream aipapi.EventStream, decoded *DecodedCreate, fallbackModel string, responseID string, custody *reservationCustody, extraOpts ...aipapi.GenerationOptions) {
	if stream == nil {
		custody.abandon()
		writeWireError(w, http.StatusBadGateway, "server_error", "backend_error", "Backend execution failed")
		return
	}
	var sm *proto.StateMachine
	terminalSuccess := false
	cleanupConsumed := false
	var owner continuationReservationOwner
	if custody != nil {
		owner = custody.owner
	}
	defer func() { _ = stream.Close() }()
	defer func() {
		if cleanupConsumed {
			return
		}
		if terminalSuccess {
			custody.settle()
			return
		}
		custody.abandon()
	}()

	if responseID == "" {
		ids := h.cfg.ResponseIDSource
		if ids == nil {
			ids = systemResponseIDSource{}
		}
		responseID = ids.NewResponseID()
	}
	clock := h.cfg.ResponseClock
	if clock == nil {
		clock = systemResponseClock{}
	}
	model := fallbackModel
	var storePtr *bool
	var callOpts aipapi.GenerationOptions
	var prevID string
	if decoded != nil {
		model = decoded.Model
		storePtr = &decoded.Store
		if decoded.Call != nil {
			callOpts = decoded.Call.Options
		}
		prevID = decoded.PreviousResponseID
	} else {
		storeVal := false
		storePtr = &storeVal
		if len(extraOpts) > 0 {
			callOpts = extraOpts[0]
		}
	}
	sm = proto.NewStateMachine(proto.EnvelopeMetadata{
		ResponseID:         responseID,
		PreviousResponseID: prevID,
		CreatedAt:          clock.Now(),
		Model:              model,
		Store:              storePtr,
	}, callOpts, effectiveProtocolLimits(h.cfg.ProtocolLimits))
	seam := &sseResponseWriter{w: w}
	sse := proto.NewSSEWriter(seam)
	committed := func() bool { return seam.committed }

	// While the drive runs, the seam holds flushes: the streaming callback
	// drains already-buffered events and flushes once per batch via flushNow.
	// Every post-drive path (DONE, failure frames) flushes directly once
	// the hold lifts below.
	seam.held = true
	flush := func() {
		seam.Flush()
	}
	writeEvents := func(events []proto.StreamEvent) error {
		for _, event := range events {
			if err := sse.WriteEvent(event); err != nil {
				if !committed() {
					w.Header().Del("Content-Type")
					w.Header().Del("Cache-Control")
					w.Header().Del("Connection")
				}
				return err
			}
			flush()
		}
		return nil
	}

	failUncommitted := func() {
		custody.abandon()
		writeWireError(w, http.StatusBadGateway, "server_error", "backend_error", "Backend execution failed")
	}

	batchEvents := 0
	last, err := driveStateMachine(ctx, stream, sm, driveOptions{
		limits:         streamingDriveLimits(),
		stopOnTerminal: true,
		sanitizeError:  true,
	}, func(ev aipapi.Event, events []proto.StreamEvent) error {
		if writeErr := writeEvents(events); writeErr != nil {
			if committed() {
				return errDriveCommittedWrite
			}
			return writeErr
		}
		if isCanonicalTerminal(ev) {
			// Leave the terminal wire events in the held batch: the success
			// path below adds DONE and flushes the batch once.
			return nil
		}
		batchEvents++
		// Flush only at a batch boundary: on the cap, or when the next event
		// is not already buffered (the driver's next Recv may block).
		if batchEvents >= maxStreamingBatchEvents || !frontendpipe.StreamEventReady(ctx, stream) {
			seam.flushNow()
			batchEvents = 0
		}
		return nil
	})
	if err == nil {
		terminalSuccess = last.Kind == aipapi.EventResponseFinished
		// DONE joins the terminal batch: its write rides the held seam and
		// the batch's single flushNow below sends everything. Flush even
		// when WriteDONE itself failed: earlier terminal-batch bytes must
		// still reach the transport before the handler returns.
		_ = sse.WriteDONE()
		seam.flushNow()
		seam.held = false
		return
	}
	// Flush any bytes already written in the held batch before unwinding or
	// emitting failure frames; every drive error exit lands here.
	seam.flushNow()
	seam.held = false
	if errors.Is(err, errDriveCommittedWrite) {
		return
	}
	if errors.Is(err, io.EOF) {
		if !committed() {
			failUncommitted()
		} else {
			_ = emitStreamFailure(sse, sm, flush, err)
		}
		return
	}
	if ctx.Err() != nil {
		if committed() && owner != nil {
			finalizeCtx, cancel := context.WithTimeout(context.Background(), time.Second)
			finalizeErr := safeFinalizeIncomplete(finalizeCtx, owner)
			cancel()
			if finalizeErr == nil {
				terminalSuccess = true
			} else {
				if !safeCleanupConsumed(owner) {
					custody.abandon()
				}
				cleanupConsumed = true
			}
		}
		return
	}
	if committed() {
		_ = emitStreamFailure(sse, sm, flush, err)
		return
	}
	if errors.Is(err, errDriveInvalidEnvelope) || errors.Is(err, errDriveTooManyEvents) {
		failUncommitted()
		return
	}
	custody.abandon()
	_ = writeExecutionError(w, err)
}

func classifyCanonicalEventError(ev aipapi.Event) (int, string, string, string) {
	code := ev.ErrorCode
	if code == "" {
		code = "backend_error"
	}
	message := safeCanonicalErrorMessage(ev.ErrorMessage)
	switch code {
	case "invalid_request", "invalid_request_error", "context_length_exceeded":
		return http.StatusBadRequest, "invalid_request_error", code, message
	case "rate_limit_exceeded", "rate_limit_error":
		return http.StatusTooManyRequests, "rate_limit_error", code, message
	case "authentication_error":
		return http.StatusUnauthorized, "authentication_error", code, message
	case "permission_error":
		return http.StatusForbidden, "permission_error", code, message
	default:
		return http.StatusBadGateway, "server_error", code, message
	}
}

func streamFailureEvents(sm *proto.StateMachine, cause error) ([]proto.StreamEvent, error) {
	if errors.Is(cause, leglifecycle.ErrOperatorTerminated) {
		return sm.EmitOperatorTerminalFailure()
	}
	if out := execerr.ClassifyExecute(cause); out.Kind == execerr.KindLimitDenied {
		return sm.EmitLimitTerminalFailure(out.LimitDenial, out.Message)
	}
	return sm.ProcessCanonicalEvent(aipapi.Event{Kind: aipapi.EventError, ErrorCode: "backend_error", ErrorMessage: "Backend execution failed"})
}

func emitStreamFailure(sse *proto.SSEWriter, sm *proto.StateMachine, flush func(), cause error) (err error) {
	operator := errors.Is(cause, leglifecycle.ErrOperatorTerminated)
	doneAttempted := operator
	defer func() {
		if doneAttempted {
			return
		}
		doneAttempted = true
		doneErr := sse.WriteDONE()
		if err == nil {
			err = doneErr
		}
		if doneErr == nil {
			flush()
		}
	}()

	if sm.State() == proto.StateTerminal {
		if operator {
			return nil
		}
		doneAttempted = true
		err = sse.WriteDONE()
		if err == nil {
			flush()
		}
		return err
	}
	events, err := streamFailureEvents(sm, cause)
	if err != nil {
		return err
	}
	for _, event := range events {
		if err := sse.WriteEvent(event); err != nil {
			return err
		}
		flush()
	}
	return nil
}
