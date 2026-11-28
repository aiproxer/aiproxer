package observers

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/controlplane"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	cp "github.com/aiproxer/aiproxer/pkg/aipsdk/controlplane"
)

const (
	optionalUsageMaxEvents     = 16
	optionalUsageMaxEventBytes = 64 << 10
	optionalUsageAppendTimeout = 5 * time.Second
	optionalUsageDrainTimeout  = 6 * time.Second
	optionalUsageRejoinTimeout = time.Second
)

var errOptionalUsageWorkerUnjoined = errors.New("optional usage queue: append worker has not joined")

type optionalUsageQueueStats struct {
	retainedEvents, retainedBytes              int
	invalid, oversize, full, closed, abandoned uint64
}

type optionalUsageEntry struct {
	event cp.Event
	bytes int
}

type optionalUsageQueue struct {
	recorder *controlplane.RecorderService
	status   *controlplane.Status
	done     chan struct{}

	mu            sync.Mutex
	ready         *sync.Cond
	entries       [optionalUsageMaxEvents]optionalUsageEntry
	head, pending int
	counts        optionalUsageQueueStats
	appendCancel  context.CancelFunc
	closed        bool
	drainCutoff   <-chan struct{}
	drainDeadline time.Time
	drainCancel   context.CancelFunc
	stopCutoff    func() bool
	loss          *optionalUsageLossReporter
}

func newOptionalUsageQueue(recorder *controlplane.RecorderService, status *controlplane.Status) *optionalUsageQueue {
	q := &optionalUsageQueue{recorder: recorder, status: status, done: make(chan struct{})}
	q.ready = sync.NewCond(&q.mu)
	go q.run()
	return q
}

// offer accepts the paired result of FromUsage, not a source event or request context.
func (q *optionalUsageQueue) offer(ev cp.Event, normalizeErr error) bool {
	detail, ok := ev.Detail.(*cp.UsageDetail)
	if normalizeErr != nil || ev.Category != cp.CategoryUsage || !ok || detail == nil {
		q.mu.Lock()
		q.counts.invalid++
		q.optionalUsageLossLocked()
		q.mu.Unlock()
		return false
	}
	q.mu.Lock()
	available := q.canPublishLocked()
	q.mu.Unlock()
	if !available {
		return false
	}
	entry, ok := ownOptionalUsageEvent(ev, *detail)
	q.mu.Lock()
	defer q.mu.Unlock()
	if !ok {
		q.counts.oversize++
		q.optionalUsageLossLocked()
		return false
	}
	if !q.canPublishLocked() {
		return false
	}
	q.entries[(q.head+q.pending)%len(q.entries)] = entry
	q.pending++
	q.counts.retainedEvents++
	q.counts.retainedBytes += entry.bytes
	q.ready.Signal()
	return true
}

func (q *optionalUsageQueue) canPublishLocked() bool {
	switch {
	case q.closed:
		q.counts.closed++
	case q.counts.retainedEvents == len(q.entries):
		q.counts.full++
	default:
		return true
	}
	q.optionalUsageLossLocked()
	return false
}

func (q *optionalUsageQueue) stats() optionalUsageQueueStats {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.counts
}

func (q *optionalUsageQueue) run() {
	for {
		q.mu.Lock()
		for q.pending == 0 && q.drainCutoff == nil {
			q.ready.Wait()
		}
		deadline := time.Now().Add(optionalUsageAppendTimeout)
		if q.drainCutoff != nil {
			select {
			case <-q.drainCutoff:
				q.cutoffLocked()
			default:
				if !time.Now().Before(q.drainDeadline) {
					q.cutoffLocked()
				}
			}
			if q.pending == 0 {
				if q.loss == nil {
					q.clearOptionalUsageDrainLocked()
				}
				close(q.done)
				if q.loss != nil && q.loss.finishing {
					close(q.loss.flush)
				}
				q.mu.Unlock()
				return
			}
			if q.drainDeadline.Before(deadline) {
				deadline = q.drainDeadline
			}
		}
		entry := q.popLocked()
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		q.appendCancel = cancel
		q.mu.Unlock()

		// Claim commits one attempt, even when cutoff wins before the call returns.
		err := safety.Call(safety.BoundaryWorker, "optional_usage_append", func() error {
			_, err := q.recorder.RecordBestEffort(ctx, entry.event)
			return err
		})
		cancel()
		if _, panicked := errors.AsType[*safety.PanicError](err); panicked && q.status != nil {
			q.status.RecordFailure(cp.ReasonRecordingFailure, time.Now())
		}
		ignoreBestEffortRecorderErr(err)

		q.mu.Lock()
		q.appendCancel = nil
		q.releaseLocked(entry)
		q.mu.Unlock()
	}
}

func (q *optionalUsageQueue) popLocked() optionalUsageEntry {
	entry := q.entries[q.head]
	q.entries[q.head] = optionalUsageEntry{}
	q.head = (q.head + 1) % len(q.entries)
	q.pending--
	return entry
}

func (q *optionalUsageQueue) releaseLocked(entry optionalUsageEntry) {
	q.counts.retainedEvents--
	q.counts.retainedBytes -= entry.bytes
}

func (q *optionalUsageQueue) cutoffLocked() {
	if q.appendCancel != nil {
		q.appendCancel()
	}
	if q.pending > 0 {
		q.counts.abandoned += uint64(q.pending)
		for q.pending > 0 {
			q.releaseLocked(q.popLocked())
		}
		q.optionalUsageLossLocked()
	}
}

func (q *optionalUsageQueue) clearOptionalUsageDrainLocked() {
	q.stopCutoff()
	q.drainCancel()
	q.drainCutoff, q.drainCancel, q.stopCutoff = nil, nil, nil
	q.drainDeadline = time.Time{}
}

func (q *optionalUsageQueue) beginDrain(ctx context.Context) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return false
	}
	q.closed = true
	drain, cancel := context.WithTimeout(ctx, optionalUsageDrainTimeout)
	q.drainCutoff = drain.Done()
	q.drainDeadline, _ = drain.Deadline()
	q.drainCancel = cancel
	q.stopCutoff = context.AfterFunc(drain, q.applyDrainCutoff)
	q.ready.Signal()
	return true
}

func (q *optionalUsageQueue) applyDrainCutoff() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.drainCutoff != nil {
		q.cutoffLocked()
	}
}

func (q *optionalUsageQueue) drain(ctx context.Context) error {
	return q.joinAppends(ctx, q.beginDrain(ctx))
}

// A later caller may stop waiting, but cannot change the first drain's deadline.
func (q *optionalUsageQueue) joinAppends(ctx context.Context, first bool) error {
	q.mu.Lock()
	select {
	case <-q.done:
		q.mu.Unlock()
		return nil
	default:
	}
	cutoff := q.drainCutoff
	q.mu.Unlock()

	var wait <-chan struct{}
	if !first {
		wait = ctx.Done()
	}
	select {
	case <-q.done:
		return nil
	case <-cutoff:
	case <-wait:
		return errors.Join(errOptionalUsageWorkerUnjoined, ctx.Err())
	}
	q.mu.Lock()
	q.cutoffLocked()
	q.mu.Unlock()

	if !first {
		// Retry can join a releasing worker but cannot claim any more work.
		join, cancel := context.WithTimeout(ctx, optionalUsageRejoinTimeout)
		defer cancel()
		select {
		case <-q.done:
		case <-join.Done():
		}
	}
	select {
	case <-q.done:
		return nil
	default:
		return errOptionalUsageWorkerUnjoined
	}
}
