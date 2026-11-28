package observers

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/controlplane"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	cp "github.com/aiproxer/aiproxer/pkg/aipsdk/controlplane"
)

const optionalUsageReportInterval = time.Second

var (
	errOptionalUsageDrainNotStarted  = errors.New("optional usage queue: drain has not started")
	errOptionalUsageReporterUnjoined = errors.New("optional usage queue: loss reporter has not joined")
)

type optionalUsageLossReporter struct {
	status    *controlplane.Status
	logger    *slog.Logger
	add       func(string, uint64)
	wake      chan struct{}
	flush     chan struct{}
	done      chan struct{}
	finishing bool // protected by the queue mutex
}

// enableOptionalUsageLossReporting attaches one reporter before the queue is published.
func (q *optionalUsageQueue) enableOptionalUsageLossReporting(status *controlplane.Status, logger *slog.Logger, add func(string, uint64)) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.loss != nil || q.closed {
		return
	}
	r := &optionalUsageLossReporter{
		status: status,
		logger: logger,
		add:    add,
		wake:   make(chan struct{}, 1),
		flush:  make(chan struct{}),
		done:   make(chan struct{}),
	}
	q.loss = r
	go r.run(q)
}

func (q *optionalUsageQueue) optionalUsageLossLocked() {
	if r := q.loss; r != nil {
		if r.status != nil {
			r.status.RecordFailure(cp.ReasonRecordingFailure, time.Now())
		}
		select {
		case r.wake <- struct{}{}:
		default:
		}
	}
}

func (r *optionalUsageLossReporter) run(q *optionalUsageQueue) {
	var reported optionalUsageLossCounts
	var next time.Time
	for r.wait(next) {
		if r.emit(q.stats(), &reported) {
			next = time.Now().Add(optionalUsageReportInterval)
		}
	}
	r.emit(q.stats(), &reported)
	q.mu.Lock()
	q.clearOptionalUsageDrainLocked()
	close(r.done)
	q.mu.Unlock()
}

func (r *optionalUsageLossReporter) wait(next time.Time) bool {
	select {
	case <-r.flush:
		return false
	case <-r.wake:
	}
	if delay := time.Until(next); delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-r.flush:
			return false
		case <-timer.C:
		}
	}
	return true
}

const optionalUsageLossReasonCount = 5

type optionalUsageLossCounts [optionalUsageLossReasonCount]uint64

func (r *optionalUsageLossReporter) emit(s optionalUsageQueueStats, reported *optionalUsageLossCounts) bool {
	counts := optionalUsageLossCounts{s.closed, s.full, s.oversize, s.invalid, s.abandoned}
	if counts == *reported {
		return false
	}
	reasons := [optionalUsageLossReasonCount]string{"closed", "queue_full", "event_too_large", "invalid_evidence", "drain_cutoff"}
	previous := *reported
	// A metric callback can panic after updating the sink; never replay that delta.
	*reported = counts
	var attrs [optionalUsageLossReasonCount]slog.Attr
	var metricPanic *safety.PanicError
	for i, reason := range reasons {
		count := counts[i]
		if r.add != nil && count != previous[i] {
			err := safety.Call(safety.BoundaryWorker, "optional_usage_loss_metric", func() error {
				r.add(reason, count-previous[i])
				return nil
			})
			if err != nil && metricPanic == nil {
				metricPanic, _ = errors.AsType[*safety.PanicError](err)
			}
		}
		attrs[i] = slog.Uint64(reason, count)
	}
	var warningErr error
	if r.logger != nil {
		ctx := context.Background()
		warningErr = safety.Call(safety.BoundaryWorker, "optional_usage_loss_warning", func() error {
			r.logger.LogAttrs(ctx, slog.LevelWarn, "optional_usage_unattempted_loss", attrs[:]...)
			return nil
		})
		if warningErr == nil {
			safety.LogPanic(ctx, r.logger, "optional usage loss metric callback panicked", metricPanic)
		}
	}
	if (metricPanic != nil || warningErr != nil) && r.status != nil {
		r.status.RecordFailure(cp.ReasonRecordingFailure, time.Now())
	}
	return true
}

// finishOptionalUsageDrain is the final fence, called after drain has been
// initiated and producers have quiesced. Flush only after the append worker
// has accounted for every claim and abandonment.
func (q *optionalUsageQueue) finishOptionalUsageDrain(ctx context.Context, retry bool) error {
	q.mu.Lock()
	if !q.closed {
		q.mu.Unlock()
		return errOptionalUsageDrainNotStarted
	}
	r := q.loss
	if r == nil {
		q.mu.Unlock()
		return q.drain(ctx)
	}
	select {
	case <-r.done:
		q.mu.Unlock()
		return nil
	default:
	}
	cutoff := q.drainCtx.Done()
	first := !r.finishing
	if first {
		r.finishing = true
		select {
		case <-q.done:
			close(r.flush)
		default:
		}
	}
	q.mu.Unlock()

	select {
	case <-r.done:
		return nil
	case <-ctx.Done():
	case <-cutoff:
		if !first || retry {
			join, cancel := context.WithTimeout(ctx, optionalUsageRejoinTimeout)
			defer cancel()
			select {
			case <-r.done:
				return nil
			case <-join.Done():
			}
		}
	}
	// The reporter clears the shared cutoff and closes done under this lock.
	q.mu.Lock()
	defer q.mu.Unlock()
	select {
	case <-r.done:
		return nil
	default:
		return errors.Join(errOptionalUsageReporterUnjoined, ctx.Err())
	}
}
