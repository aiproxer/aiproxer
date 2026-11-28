package openailegacy

import (
	"context"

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
	return &lateReasoningStream{inner: es, report: o.OnLateReasoningOmitted}
}

type lateReasoningStream struct {
	inner         aipapi.EventStream
	report        func(ctx context.Context, deltas, bytes int)
	visible       bool
	deltas, bytes int
}

func (s *lateReasoningStream) Recv(ctx context.Context) (aipapi.Event, error) {
	for {
		ev, err := s.inner.Recv(ctx)
		if err != nil {
			return ev, err
		}
		switch ev.Kind {
		case aipapi.EventReasoningDelta:
			if s.visible {
				s.deltas++
				s.bytes += len(ev.Delta)
				continue
			}
		case aipapi.EventTextDelta:
			s.visible = s.visible || ev.Delta != ""
		case aipapi.EventToolCallStarted, aipapi.EventToolCallArgsDelta, aipapi.EventAssistantImageRef, aipapi.EventAssistantFileRef:
			s.visible = true
		case aipapi.EventResponseFinished:
			if s.deltas > 0 && s.report != nil {
				s.report(ctx, s.deltas, s.bytes)
			}
		}
		return ev, nil
	}
}

func (s *lateReasoningStream) Close() error { return s.inner.Close() }
