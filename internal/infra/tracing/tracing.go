// Package tracing wires OpenTelemetry tracers, propagators, and optional OTLP export.
package tracing

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/config"
	corehttp "github.com/aiproxer/aiproxer/internal/core/http"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
)

const defaultServiceName = "aipstd"

// Result carries shutdown and whether tracing is active (SDK registered).
type Result struct {
	Shutdown func(context.Context) error
	Active   bool
}

// Init configures global propagators and, when cfg.Tracing.Enabled, an OTLP HTTP exporter and tracer provider.
// Export uses standard OTEL environment variables (OTEL_EXPORTER_OTLP_ENDPOINT, OTEL_TRACES_EXPORTER, etc.).
func Init(ctx context.Context, cfg *config.Config) (Result, error) {
	if cfg == nil || !cfg.Observability.Tracing.Enabled {
		return Result{Shutdown: func(context.Context) error { return nil }, Active: false}, nil
	}

	serviceName := ServiceName(cfg)

	res, err := resource.New(
		ctx,
		resource.WithFromEnv(),
		resource.WithTelemetrySDK(),
		resource.WithHost(),
		resource.WithAttributes(semconv.ServiceName(serviceName)),
	)
	if err != nil {
		return Result{}, fmt.Errorf("tracing: resource: %w", err)
	}

	exp, err := otlptracehttp.New(ctx)
	if err != nil {
		return Result{}, fmt.Errorf("tracing: otlp http exporter: %w", err)
	}

	tpOpts := []sdktrace.TracerProviderOption{
		sdktrace.WithBatcher(exp),
		sdktrace.WithResource(res),
	}
	if sr := cfg.Observability.Tracing.SampleRatio; sr != nil {
		r := *sr
		if r > 0 && r < 1 {
			tpOpts = append(tpOpts, sdktrace.WithSampler(
				sdktrace.ParentBased(sdktrace.TraceIDRatioBased(r)),
			))
		}
	}
	tp := sdktrace.NewTracerProvider(tpOpts...)

	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))

	shutdown := func(shutdownCtx context.Context) error {
		ctxTO, cancel := context.WithTimeout(shutdownCtx, 10*time.Second)
		defer cancel()
		if err := tp.Shutdown(ctxTO); err != nil {
			return fmt.Errorf("tracing: shutdown tracer provider: %w", err)
		}
		return nil
	}

	return Result{Shutdown: shutdown, Active: true}, nil
}

// ServiceName resolves the tracing service name: the configured
// observability.tracing.service_name, then OTEL_SERVICE_NAME, then the
// default. It also serves as otelhttp's virtual server name.
func ServiceName(cfg *config.Config) string {
	if cfg != nil {
		if name := strings.TrimSpace(cfg.Observability.Tracing.ServiceName); name != "" {
			return name
		}
	}
	if name := strings.TrimSpace(os.Getenv("OTEL_SERVICE_NAME")); name != "" {
		return name
	}
	return defaultServiceName
}

// rawQueryContextKey carries the original query string on the stripped
// request clone so the restore step inside the otelhttp span can put it
// back before downstream code (or the real RoundTripper) sees the request.
type rawQueryContextKey struct{}

func strippedQueryRequest(r *http.Request) *http.Request {
	stripped := r.Clone(context.WithValue(r.Context(), rawQueryContextKey{}, r.URL.RawQuery))
	stripped.URL.RawQuery = ""
	return stripped
}

func restoreRawQuery(r *http.Request) {
	if r == nil || r.URL == nil {
		return
	}
	if raw, ok := r.Context().Value(rawQueryContextKey{}).(string); ok {
		r.URL.RawQuery = raw
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// HTTPMiddleware wraps the handler with otelhttp when tracing is active; otherwise returns next unchanged.
// The request query is stripped before otelhttp creates the server span and
// restored before next runs: otelhttp 0.73 records url.query by default,
// redacting only a fixed parameter set, so a value such as a Gemini-style
// ?key= credential would otherwise reach the sampler and the collector.
// serverName is otelhttp's virtual server name, keeping the server.address
// and server.port metric attributes that 0.73 otherwise omits.
func HTTPMiddleware(active bool, serverName string, next http.Handler) http.Handler {
	if !active || next == nil {
		return next
	}
	restore := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		restoreRawQuery(r)
		next.ServeHTTP(w, r)
	})
	handler := otelhttp.NewHandler(
		restore, "",
		otelhttp.WithServerName(serverName),
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
			return spanName(r)
		}),
	)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r == nil || r.URL == nil || r.URL.RawQuery == "" {
			handler.ServeHTTP(w, r)
			return
		}
		handler.ServeHTTP(w, strippedQueryRequest(r))
	})
}

func spanName(r *http.Request) string {
	if r == nil {
		return "HTTP"
	}
	p := corehttp.CoarsePathGroup(r.URL.Path)
	if len(p) > 64 {
		p = p[:64]
	}
	return r.Method + " " + p
}

// WrapTransport wraps the round tripper with otelhttp.NewTransport when active.
// The request query is stripped before otelhttp creates the client span and
// restored before rt runs, for the same reason as HTTPMiddleware: otelhttp
// 0.73 records url.full including the query, redacting only a fixed
// parameter set. Client span names use the otelhttp 0.73 default (the bare
// HTTP method). The caller's request is never modified; stripping and
// restoring happen on a clone.
func WrapTransport(active bool, rt http.RoundTripper) http.RoundTripper {
	if !active || rt == nil {
		return rt
	}
	restore := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		restoreRawQuery(r)
		return rt.RoundTrip(r)
	})
	transport := otelhttp.NewTransport(restore)
	return roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if r == nil || r.URL == nil || r.URL.RawQuery == "" {
			return transport.RoundTrip(r)
		}
		return transport.RoundTrip(strippedQueryRequest(r))
	})
}
