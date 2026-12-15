package openailegacy

import (
	"context"

	"github.com/aiproxer/aiproxer/internal/core/stream"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// Chat Completions carries reasoning and answer text as two channels of one
// message, so clients show all reasoning in one block ahead of all text.
// Reasoning that arrives after visible output, as from native agents that
// think between tool runs, would appear above output the user has already
// seen. It is omitted unless KeepLateReasoning restores the grouped view.
func (o EncodeOptions) orderReasoning(es aipapi.EventStream) aipapi.EventStream {
	if o.KeepLateReasoning || es == nil {
		return es
	}
	return &lateReasoningStream{inner: es, omit: lateReasoningOmission{report: o.OnLateReasoningOmitted}}
}

// streamingLateReasoning splits late-reasoning omission by pump path. On
// the timer-wheel path the omission runs inside the encoder handle
// (lateReasoningFilter): the stream chain stays transparent so the pump
// can peek buffered readiness and coalesce flushes, and the pump's
// keepalive slot only counts handle calls that emitted output. On the
// legacy keepalive path there is no batching to protect (the keepalive
// reader goroutine in between cannot report readiness), so the omission
// wraps the stream upstream of the keepalive reader exactly as before
// batching existed: dropped deltas never reset the keepalive idle timer.
func (o EncodeOptions) streamingLateReasoning(ctx context.Context, es aipapi.EventStream) (aipapi.EventStream, *lateReasoningFilter) {
	if o.KeepLateReasoning || es == nil {
		return es, nil
	}
	if stream.TimerWheelFromContext(ctx) == nil {
		return o.orderReasoning(es), nil
	}
	return es, newLateReasoningFilter(o)
}

// lateReasoningOmission is the single omission state machine shared by the
// stream wrapper and the encoder filter: visible-output tracking plus the
// dropped-delta accounting reported once at the terminal event.
type lateReasoningOmission struct {
	report        func(ctx context.Context, deltas, bytes int)
	visible       bool
	deltas, bytes int
}

// dropped reports whether ev is omitted, updating the visible/dropped
// bookkeeping as a side effect.
func (o *lateReasoningOmission) dropped(ctx context.Context, ev aipapi.Event) bool {
	switch ev.Kind {
	case aipapi.EventReasoningDelta:
		if o.visible {
			o.deltas++
			o.bytes += len(ev.Delta)
			return true
		}
	case aipapi.EventTextDelta:
		o.visible = o.visible || ev.Delta != ""
	case aipapi.EventToolCallStarted, aipapi.EventToolCallArgsDelta, aipapi.EventAssistantImageRef, aipapi.EventAssistantFileRef:
		o.visible = true
	case aipapi.EventResponseFinished:
		if o.deltas > 0 && o.report != nil {
			o.report(ctx, o.deltas, o.bytes)
		}
	}
	return false
}

type lateReasoningStream struct {
	inner aipapi.EventStream
	omit  lateReasoningOmission
}

func (s *lateReasoningStream) Recv(ctx context.Context) (aipapi.Event, error) {
	for {
		ev, err := s.inner.Recv(ctx)
		if err != nil {
			return ev, err
		}
		if s.omit.dropped(ctx, ev) {
			continue
		}
		return ev, nil
	}
}

func (s *lateReasoningStream) Close() error { return s.inner.Close() }

// lateReasoningFilter applies the same omission inside the streaming
// encoder instead of the stream chain: a filtering stream wrapper would
// swallow events inside Recv, which makes the pump's buffered-readiness
// peek unsafe to forward (the Recv after a true peek could swallow and
// block). Filtering in the encoder keeps the stream chain transparent so
// the pump can batch already-buffered events.
type lateReasoningFilter struct {
	omit lateReasoningOmission
}

func newLateReasoningFilter(opts EncodeOptions) *lateReasoningFilter {
	if opts.KeepLateReasoning {
		return nil
	}
	return &lateReasoningFilter{omit: lateReasoningOmission{report: opts.OnLateReasoningOmitted}}
}

// keep reports whether ev reaches the encoder.
func (f *lateReasoningFilter) keep(ctx context.Context, ev aipapi.Event) bool {
	return !f.omit.dropped(ctx, ev)
}
