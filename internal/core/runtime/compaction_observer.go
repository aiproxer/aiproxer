package runtime

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/compaction"
	"go.opentelemetry.io/otel/trace"
)

// ObserverPanicReports admits a single best-effort log write across
// a host's generations. It keeps no queue and owns no generation resources.
type ObserverPanicReports struct {
	inFlight atomic.Bool
}

// CompactionConsumersBound matches the dispatch rule that literal nil observers
// are skipped. Preservers are validated as non-nil when their plane is frozen.
func CompactionConsumersBound(observers []compaction.Observer, preservers []compaction.Preserver) bool {
	if len(preservers) > 0 {
		return true
	}
	for _, observer := range observers {
		if observer != nil {
			return true
		}
	}
	return false
}

func dispatchCompactionObservers(ctx context.Context, log *slog.Logger, reports *ObserverPanicReports, observers []compaction.Observer, events []compaction.Event) {
	for _, ev := range events {
		for _, ob := range observers {
			if ob == nil {
				continue
			}
			func() {
				defer func() {
					if recover() != nil {
						reports.tryLog(ctx, log, "compaction_observer", "isolated panic in compaction observer")
					}
				}()
				_ = ob.OnCompaction(ctx, ev)
			}()
		}
	}
}

func (r *ObserverPanicReports) tryLog(ctx context.Context, log *slog.Logger, operation, message string) {
	if r == nil || log == nil || r.inFlight.Load() {
		return
	}
	defer func() { _ = recover() }()
	span := trace.SpanContextFromContext(ctx)
	if r.inFlight.CompareAndSwap(false, true) {
		go r.write(log, span.TraceID(), span.SpanID(), operation, message)
	}
}

func (r *ObserverPanicReports) write(log *slog.Logger, traceID trace.TraceID, spanID trace.SpanID, operation, message string) {
	defer r.inFlight.Store(false)
	_ = safety.Call(safety.BoundaryExtension, "observer_panic_diagnostic", func() error {
		span := trace.NewSpanContext(trace.SpanContextConfig{TraceID: traceID, SpanID: spanID})
		ctx, cancel := context.WithTimeout(trace.ContextWithSpanContext(context.Background(), span), time.Second)
		defer cancel()
		log.LogAttrs(ctx, slog.LevelError, message,
			slog.String("panic_boundary", string(safety.BoundaryExtension)),
			slog.String("operation", operation),
		)
		return nil
	})
}
