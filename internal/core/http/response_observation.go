package http

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/aiproxer/aiproxer/internal/core/safety"
)

type responseObservationKey struct{}

// ResponseObservation defers reporting until the outer recovery boundary knows
// the final outcome. Only middleware reached by the request registers observers.
type ResponseObservation struct {
	observers      []func(status int, aborted bool)
	ingressRefused bool
}

// MarkIngressRefusal records a refusal already observed by the admission owner.
// It is used only on the synchronous HTTP path before response commit.
func MarkIngressRefusal(ctx context.Context) {
	if o, ok := ctx.Value(responseObservationKey{}).(*ResponseObservation); ok {
		o.ingressRefused = true
	}
}

func IngressRefused(ctx context.Context) bool {
	o, ok := ctx.Value(responseObservationKey{}).(*ResponseObservation)
	return ok && o.ingressRefused
}

func (o *ResponseObservation) Attach(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), responseObservationKey{}, o))
}

func (o *ResponseObservation) Finish(ctx context.Context, rr *ResponseStatusRecorder, aborted bool, log *slog.Logger) {
	status := responseStatus(rr, aborted)
	for _, observe := range o.observers {
		err := callResponseObserver(observe, status, aborted)
		if err != nil && log != nil {
			_ = safety.Call(safety.BoundaryHTTP, "http_observation_diagnostic", func() error {
				log.ErrorContext(ctx, "isolated panic reporting HTTP outcome", "error", err)
				return nil
			})
		}
	}
}

// ObserveResponse registers with the enclosing recovery boundary when present.
// Standalone middleware can observe normal returns and explicit transport aborts.
func ObserveResponse(w http.ResponseWriter, r *http.Request, next http.Handler, observe func(status int, aborted bool)) {
	if o, ok := r.Context().Value(responseObservationKey{}).(*ResponseObservation); ok {
		o.observers = append(o.observers, observe)
		next.ServeHTTP(w, r)
		return
	}
	rr := &ResponseStatusRecorder{ResponseWriter: w}
	defer func() {
		if p := recover(); p != nil {
			if p == http.ErrAbortHandler {
				_ = callResponseObserver(observe, responseStatus(rr, true), true)
			}
			panic(p)
		}
	}()
	next.ServeHTTP(rr, r)
	observe(responseStatus(rr, false), false)
}

func callResponseObserver(observe func(int, bool), status int, aborted bool) error {
	return safety.Call(safety.BoundaryHTTP, "http_response_observation", func() error {
		observe(status, aborted)
		return nil
	})
}

func responseStatus(rr *ResponseStatusRecorder, aborted bool) int {
	if rr.Status == 0 && !aborted && !rr.Hijacked {
		return http.StatusOK
	}
	return rr.Status
}
