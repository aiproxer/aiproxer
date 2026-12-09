package stdhttp

import (
	"log/slog"
	"net/http"

	"github.com/aiproxer/aiproxer/internal/core/diag"
	corehttp "github.com/aiproxer/aiproxer/internal/core/http"
	"github.com/aiproxer/aiproxer/internal/core/safety"
)

const internalErrorMessage = "internal error"

// RecoveryMiddleware returns a safe 500 before commitment and uses [http.ErrAbortHandler]
// after it. Client-visible errors depend on framing and how much was transmitted.
// Hijacked connections remain handler-owned; deliberate aborts are not logged as crashes.
func RecoveryMiddleware(log *slog.Logger, next http.Handler) http.Handler {
	return recoveryMiddleware(log, "http_handler", "stdhttp: isolated panic in request handler", next, false)
}

func outerRecoveryMiddleware(log *slog.Logger, next http.Handler, observe bool) http.Handler {
	return recoveryMiddleware(log, "http_outer_handler", "stdhttp: isolated panic in outer HTTP handler", next, observe)
}

func recoveryMiddleware(log *slog.Logger, operation string, isolatedLogMsg string, next http.Handler, observe bool) http.Handler {
	if next == nil {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, internalErrorMessage, http.StatusInternalServerError)
		})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rr := &corehttp.ResponseStatusRecorder{ResponseWriter: w}
		var observation *corehttp.ResponseObservation
		if observe {
			observation = new(corehttp.ResponseObservation)
			r = observation.Attach(r)
		}
		defer func() {
			p := recover()
			aborted := p == http.ErrAbortHandler
			if p != nil && !aborted {
				aborted = rr.Hijacked || rr.Status != 0
				if !aborted {
					http.Error(rr, internalErrorMessage, http.StatusInternalServerError)
				}
				if log != nil {
					_ = safety.Call(safety.BoundaryHTTP, "http_recovery_diagnostics", func() error {
						pe := safety.Capture(safety.BoundaryHTTP, operation, p)
						attrs := diag.IsolatedCrashAttrs(r.Context(), pe, diag.CrashAttrOpts{})
						log.LogAttrs(r.Context(), slog.LevelError, isolatedLogMsg, diag.AppendIsolatedCrashStack(attrs, pe)...)
						return nil
					})
				}
			}
			if observation != nil {
				observation.Finish(r.Context(), rr, aborted, log)
			}
			if aborted {
				panic(http.ErrAbortHandler)
			}
		}()
		next.ServeHTTP(rr, r)
	})
}
