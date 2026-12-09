package stdhttp

import (
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/diag"
	corehttp "github.com/aiproxer/aiproxer/internal/core/http"
)

// accessLogMiddleware logs one structured line per request after Trace + RequestID
// middleware have run, so trace_id is available on r.Context().
func accessLogMiddleware(cfg *config.Config, log *slog.Logger, next http.Handler) http.Handler {
	if cfg == nil || log == nil || !cfg.Logging.AccessLog {
		return next
	}
	skips := cfg.Logging.AccessLogSkipPaths
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		for _, p := range skips {
			if p != "" && strings.HasPrefix(path, p) {
				next.ServeHTTP(w, r)
				return
			}
		}
		start := time.Now()
		corehttp.ObserveResponse(w, r, next, func(status int, aborted bool) {
			if !aborted && (status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable) && corehttp.IngressRefused(r.Context()) {
				return
			}
			attrs := []slog.Attr{
				slog.String("method", r.Method),
				slog.String("route_group", corehttp.CoarsePathGroup(path)),
				slog.Int("status", status),
				slog.Int64("duration_ms", time.Since(start).Milliseconds()),
			}
			if aborted {
				attrs = append(attrs, slog.Bool("aborted", true))
			}
			if cfg.Logging.AccessLogIncludeRawPath {
				attrs = append(attrs, slog.String("path", path))
			}
			if tid := diag.TraceID(r.Context()); tid != "" {
				attrs = append(attrs, slog.String("trace_id", tid))
			}
			log.LogAttrs(r.Context(), slog.LevelInfo, "http.access", attrs...)
		})
	})
}
