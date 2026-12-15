package frontendpipe

import (
	"context"

	"github.com/aiproxer/aiproxer/internal/core/usagelimit"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// ObserveIngressAcceptance runs at the outer, consumed canonical stream only.
func ObserveIngressAcceptance(ctx context.Context, stream aipapi.EventStream) aipapi.EventStream {
	if accept := httpcontract.IngressAcceptanceFromContext(ctx); accept != nil && stream != nil {
		return &ingressAcceptedStream{EventStream: stream, accept: accept}
	}
	return stream
}

type ingressAcceptedStream struct {
	aipapi.EventStream
	accept func(usagelimit.IngressAcceptance)
}

// EventReady forwards the readiness peek without observing acceptance:
// acceptance is a delivered-event fact and a peek delivers nothing.
// Forwarding is a direct assertion; the caller's StreamEventReady owns
// the single panic-recovery boundary.
func (s *ingressAcceptedStream) EventReady(ctx context.Context) bool {
	if ctx == nil || ctx.Err() != nil {
		return false
	}
	peeker, ok := s.EventStream.(eventReadyStream)
	return ok && peeker.EventReady(ctx)
}

func (s *ingressAcceptedStream) Recv(ctx context.Context) (aipapi.Event, error) {
	ev, err := s.EventStream.Recv(ctx)
	if err == nil && s.accept != nil && acceptedIngressEvent(ev) {
		accept := s.accept
		s.accept = nil
		accept(usagelimit.IngressAcceptanceCanonical)
	}
	return ev, err
}

func acceptedIngressEvent(ev aipapi.Event) bool {
	if aipapi.OutputCommitted(ev) {
		return true
	}
	return ev.Kind == aipapi.EventResponseFinished && (ev.ResponseStatus == "" || ev.ResponseStatus == "completed" || ev.ResponseStatus == "incomplete")
}
