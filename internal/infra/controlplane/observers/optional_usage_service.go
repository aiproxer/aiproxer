package observers

import (
	"context"
	"log/slog"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/controlplane"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	cp "github.com/aiproxer/aiproxer/pkg/aipsdk/controlplane"
)

// OptionalUsageService is the process-owned optional usage queue and reporter.
type OptionalUsageService struct {
	queue *optionalUsageQueue
}

// StartOptionalUsageService starts the queue with the available process recorder.
// The caller owns draining it before closing that recorder's dependencies.
func StartOptionalUsageService(ctx context.Context, recorder *controlplane.RecorderService, status *controlplane.Status, log *slog.Logger, addLoss func(string, uint64)) *OptionalUsageService {
	q := newOptionalUsageQueue(recorder, status)
	q.enableOptionalUsageLossReporting(status, log, addLoss)
	if log != nil {
		err := safety.Call(safety.BoundaryWorker, "optional_usage_startup_notice", func() error {
			log.LogAttrs(ctx, slog.LevelInfo, "optional_usage_async_active",
				slog.Int("max_events", optionalUsageMaxEvents),
				slog.Int("max_event_bytes", optionalUsageMaxEventBytes),
				slog.Int("max_total_bytes", optionalUsageMaxEvents*optionalUsageMaxEventBytes),
				slog.Bool("reports_may_be_delayed_or_incomplete", true))
			return nil
		})
		if err != nil && status != nil {
			status.RecordFailure(cp.ReasonRecordingFailure, time.Now())
		}
	}
	return &OptionalUsageService{queue: q}
}

// Observer borrows the service's queue for a generation's usage observer.
func (s *OptionalUsageService) Observer(normalizer *controlplane.Normalizer) *UsageObserverAdapter {
	return &UsageObserverAdapter{normalizer: normalizer, queue: s.queue}
}

// Offer admits the paired normalization result, not a source request.
func (s *OptionalUsageService) Offer(ev cp.Event, normalizeErr error) bool {
	return s.queue.offer(ev, normalizeErr)
}

// BeginDrain closes admission and fixes the cutoff. The caller invokes the
// returned join after its producer fences have completed.
func (s *OptionalUsageService) BeginDrain(ctx context.Context) func() error {
	first := s.queue.beginDrain(ctx)
	return func() error {
		if err := s.queue.joinAppends(ctx, first); err != nil {
			return err
		}
		return s.queue.finishOptionalUsageDrain(ctx, !first)
	}
}

// Drain closes admission and joins both workers when the caller has no other
// producer fences to wait for.
func (s *OptionalUsageService) Drain(ctx context.Context) error {
	return s.BeginDrain(ctx)()
}
