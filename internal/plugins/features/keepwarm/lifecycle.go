package keepwarm

import (
	"context"
	"maps"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/promptcache"
)

type lifecycleState uint8

const (
	lifecycleRunning lifecycleState = iota
	lifecycleQuiescing
	lifecycleQuiesced
)

func (s lifecycleState) String() string {
	switch s {
	case lifecycleRunning:
		return "running"
	case lifecycleQuiescing:
		return "quiescing"
	case lifecycleQuiesced:
		return "quiesced"
	default:
		return "unknown"
	}
}

func (m *Manager) releaseObservationsLocked(input ArmInput) {
	for _, o := range input.Observations {
		m.enqueueReleaseLocked(input.Controller, input.BackendInstanceID, o.Handle)
	}
}

func (m *Manager) enqueueReleaseLocked(controller promptcache.Controller, backend string, handle promptcache.Handle) {
	if controller == nil || len(handle) == 0 {
		return
	}
	key := handleKey{backend, string(handle)}
	if m.releasing == key {
		return
	}
	// Every release, including observations delivered after quiesce,
	// runs on the single releaseLoop worker. The loop is spawned on
	// demand and exits when the queue drains, so finishQuiesce and
	// repeat Quiesce calls join queued releases through
	// releaseDrained instead of racing a WaitGroup Add.
	job := releaseJob{key: key, controller: controller}
	m.releaseQueue = append(m.releaseQueue, job)
	if m.releaseDrained == nil {
		m.releaseDrained = make(chan struct{})
		go m.releaseLoop()
	}
}

func (m *Manager) releaseLoop() {
	m.mu.Lock()
	for len(m.releaseQueue) > 0 {
		job := m.releaseQueue[0]
		m.releaseQueue[0] = releaseJob{}
		m.releaseQueue = m.releaseQueue[1:]
		if m.handleOwnedLocked(job.key) {
			continue
		}
		// Admission under the same lock cannot adopt this handle until the
		// provider call returns. Queued jobs yield to a newer live owner.
		m.releasing = job.key
		m.mu.Unlock()
		m.releaseOne(job)
		m.mu.Lock()
		m.releasing = handleKey{}
	}
	m.releaseQueue = nil
	close(m.releaseDrained)
	m.releaseDrained = nil
	m.mu.Unlock()
}

func (m *Manager) handleOwnedLocked(key handleKey) bool {
	for _, epoch := range m.epochs {
		for _, target := range epoch.targets {
			if key.matches(target.backend, target.observation.Handle) {
				return true
			}
		}
	}
	return false
}

// waitReleases blocks until the release loop has drained every release
// queued so far, and any queued while waiting, and exited. Callers must
// not hold m.mu.
func (m *Manager) waitReleases(ctx context.Context) error {
	for {
		m.mu.Lock()
		if m.releaseDrained == nil {
			m.mu.Unlock()
			return nil
		}
		drained := m.releaseDrained
		m.mu.Unlock()
		select {
		case <-drained:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (m *Manager) releaseOne(job releaseJob) {
	ctx, cancel := context.WithTimeout(context.Background(), m.cfg.RenewTimeout)
	defer cancel()
	// The release queue owns the only retry-free cleanup path a handle has,
	// and it runs in its own goroutine where an unrecovered panic would end
	// the process. Contain the provider callback so the queue keeps draining
	// and Quiesce can still join it. A stale renewal can return a handle
	// already retired by another epoch; controllers must tolerate repeated
	// Release calls for that handle. This worker does not retry a release.
	err := guardedCall(operationRelease, func() error {
		return job.controller.Release(ctx, promptcache.ReleaseRequest{Handle: promptcache.Handle(job.key.handle)})
	})
	if isPanicFailure(err) {
		// The bounded event is the operator's only signal for a cleanup that
		// never reached the provider; the handle is already detached, so there
		// is nothing to retry.
		m.metric(metricReleasePanic)
	}
}

func (m *Manager) metric(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.metricLocked(name)
}

func (m *Manager) metricLocked(name string) {
	m.metrics[name]++
	if m.hooks.Metric == nil {
		return
	}
	// The observer is an operator-supplied sink that runs while m.mu is held.
	// Its panic is contained in place: re-entering metricLocked to report it
	// would deadlock, so the bounded event is counted directly.
	if guardedCall(operationMetricObserver, func() error { m.hooks.Metric(name); return nil }) != nil {
		m.metrics[metricObserverPanic]++
	}
}

type MetricsSnapshot struct {
	ActiveEpochs  int
	ActiveTargets int
	Events        map[string]uint64
}

func (m *Manager) Metrics() MetricsSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	events := maps.Clone(m.metrics)
	targets := 0
	for _, epoch := range m.epochs {
		targets += len(epoch.targets)
	}
	return MetricsSnapshot{ActiveEpochs: len(m.epochs), ActiveTargets: targets, Events: events}
}

func (m *Manager) Quiesce(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	switch m.state {
	case lifecycleQuiesced:
		m.mu.Unlock()
		// A release may have been queued after quiesce completed;
		// a repeat Quiesce still joins it.
		return m.waitReleases(ctx)
	case lifecycleQuiescing:
		done := m.quiesceDone
		m.mu.Unlock()
		return waitQuiesced(ctx, done)
	}
	m.state = lifecycleQuiescing
	m.quiesceDone = make(chan struct{})
	done := m.quiesceDone
	for a := range m.epochs {
		m.invalidateLocked(a, "quiesce")
	}
	if m.runCancel != nil {
		m.runCancel()
	}
	m.mu.Unlock()

	// Shutdown owns its own lifetime, not the first caller's request context.
	// This lets a timed-out caller return without leaving the generation in a
	// state where a later Close incorrectly observes an incomplete quiesce.
	go m.finishQuiesce(done)
	return waitQuiesced(ctx, done)
}

func waitQuiesced(ctx context.Context, done <-chan struct{}) error {
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Manager) finishQuiesce(done chan struct{}) {
	m.runWG.Wait()
	m.renewWG.Wait()

	m.mu.Lock()
	// Cancellation can leave admitted but unexecuted jobs in the queue.
	// Epoch invalidation has already disposed of their targets.
	m.running -= len(m.jobCh)
	m.jobCh = nil
	// Drain releases queued so far and any queued while waiting. The
	// empty check and the publish stay atomic under mu: an Arm landing
	// between the wait returning and the publish would otherwise leave
	// a queued release in flight when the first Quiesce returns nil.
	for m.releaseDrained != nil {
		drained := m.releaseDrained
		m.mu.Unlock()
		<-drained
		m.mu.Lock()
	}
	m.state = lifecycleQuiesced
	close(done)
	m.mu.Unlock()
}

func (m *Manager) ActiveTargetCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, e := range m.epochs {
		n += len(e.targets)
	}
	return n
}

func (m *Manager) ActiveEpochCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.epochs)
}

func (m *Manager) NextDue() (time.Time, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out time.Time
	ok := false
	for _, e := range m.epochs {
		for _, t := range e.targets {
			if !ok || t.dueAt.Before(out) {
				out = t.dueAt
				ok = true
			}
		}
	}
	return out, ok
}
