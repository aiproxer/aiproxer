package keepwarm

import (
	"bytes"
	"container/heap"
	"context"
	"fmt"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/promptcache"
)

// RunDue dispatches all currently due work, bounded by concurrency and budgets.
// It is the deterministic fake-clock seam and uses the same bounded renewal
// execution path as the production scheduler workers.
func (m *Manager) RunDue(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		var job *renewJob
		if m.contain(metricSchedulerPanic, operationRunDue, func() { job = m.claimDue(ctx, true) }) != nil || job == nil {
			return
		}
		go func(j *renewJob) {
			defer m.renewWG.Done()
			m.runRenewalJob(ctx, j)
		}(job)
	}
}

// Start owns one scheduler loop and a bounded worker pool for this generation.
// It is lazy: a default-on manager with no eligible target owns no goroutines.
func (m *Manager) Start() {
	m.mu.Lock()
	m.autoStart = true
	if len(m.epochs) > 0 {
		m.ensureStartedLocked()
	}
	m.mu.Unlock()
}

func (m *Manager) ensureStartedLocked() {
	if m.started || m.state != lifecycleRunning {
		return
	}
	m.started = true
	m.runCtx, m.runCancel = context.WithCancel(context.Background())
	m.jobCh = make(chan *renewJob, m.cfg.MaxConcurrentRenewals)
	m.wakeCh = make(chan struct{}, 1)
	m.runWG.Add(1)
	go m.schedulerLoop()
	for i := 0; i < m.cfg.MaxConcurrentRenewals; i++ {
		m.runWG.Add(1)
		go m.workerLoop()
	}
}

func (m *Manager) signalWake() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.signalWakeLocked()
}

func (m *Manager) signalWakeLocked() {
	wake := m.wakeCh
	if wake == nil {
		return
	}
	select {
	case wake <- struct{}{}:
	default:
	}
}

// schedulerLoop owns the generation's dispatch cycle. Each cycle runs inside
// one panic boundary: the loop's state stays known-clean because every
// mutation releases m.mu with defer before any user-owned callback runs, so a
// contained failure only needs a bounded backoff before the next attempt.
// Without the retry the optional feature would stop renewing silently; without
// the bound a poison cycle would spin.
func (m *Manager) schedulerLoop() {
	defer m.runWG.Done()
	var backoff time.Duration
	for {
		ctx, wake, delay, hasDue, failure := m.schedulerCycle()
		if failure != nil {
			backoff = nextSchedulerBackoff(backoff)
			if !m.waitBeforeSchedulerRetry(backoff) {
				return
			}
			continue
		}
		backoff = 0
		if ctx == nil {
			return
		}
		if !waitForSchedulerWake(ctx, wake, delay, hasDue) {
			return
		}
	}
}

// waitForSchedulerWake waits for the next wake, due time or generation
// cancellation. The due delay is computed inside the contained cycle, so the
// injected clock is never read outside a recovery boundary.
func waitForSchedulerWake(ctx context.Context, wake <-chan struct{}, delay time.Duration, hasDue bool) bool {
	var timer *time.Timer
	var timerC <-chan time.Time
	if hasDue {
		timer = time.NewTimer(delay)
		defer timer.Stop()
		timerC = timer.C
	}
	select {
	case <-ctx.Done():
	case <-wake:
	case <-timerC:
	}
	return ctx.Err() == nil
}

// schedulerCycle runs one dispatch-and-plan step inside a single panic
// boundary and reports what the loop should wait for. claimDue reads the
// operator clock before it mutates any claim, so the section after admission
// holds no user-supplied code: a contained panic cannot leave an admitted slot
// without a job to complete it.
func (m *Manager) schedulerCycle() (ctx context.Context, wake <-chan struct{}, delay time.Duration, hasDue bool, failure *panicFailure) {
	failure = m.contain(metricSchedulerPanic, operationSchedulerLoop, func() {
		m.dispatchToWorkers()
		m.mu.Lock()
		defer m.mu.Unlock()
		ctx = m.runCtx
		wake = m.wakeCh
		due, ok := m.nextWakeLocked()
		if !ok {
			return
		}
		hasDue = true
		delay = max(due.Sub(m.clock.Now()), 0)
	})
	return ctx, wake, delay, hasDue, failure
}

func nextSchedulerBackoff(current time.Duration) time.Duration {
	if current <= 0 {
		return schedulerBackoffFloor
	}
	return min(current*2, schedulerBackoffCeiling)
}

// waitBeforeSchedulerRetry waits out the bounded backoff or the generation's
// cancellation, whichever comes first.
func (m *Manager) waitBeforeSchedulerRetry(d time.Duration) bool {
	m.mu.Lock()
	ctx := m.runCtx
	m.mu.Unlock()
	if ctx == nil {
		return false
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (m *Manager) dispatchToWorkers() {
	for {
		m.mu.Lock()
		ctx := m.runCtx
		jobCh := m.jobCh
		m.mu.Unlock()
		if ctx == nil || jobCh == nil {
			return
		}
		job := m.claimDue(ctx, false)
		if job == nil {
			return
		}
		select {
		case jobCh <- job:
		case <-ctx.Done():
			m.finishJob()
			return
		}
	}
}

func (m *Manager) workerLoop() {
	defer m.runWG.Done()
	for {
		m.mu.Lock()
		ctx := m.runCtx
		jobCh := m.jobCh
		m.mu.Unlock()
		if ctx == nil || jobCh == nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case job := <-jobCh:
			if job == nil {
				return
			}
			m.runRenewalJob(ctx, job)
		}
	}
}

// schedulerBackoffFloor and schedulerBackoffCeiling bound the scheduler's
// retry after a contained cycle failure. The floor keeps a poison cycle from
// spinning; the ceiling keeps the optional feature from stalling indefinitely.
const (
	schedulerBackoffFloor   = 500 * time.Millisecond
	schedulerBackoffCeiling = 30 * time.Second
)

func (m *Manager) finishJob() {
	m.mu.Lock()
	if m.running > 0 {
		m.running--
	}
	m.mu.Unlock()
	m.signalWake()
}

func (m *Manager) nextWakeLocked() (time.Time, bool) {
	var next time.Time
	ok := false
	for _, epoch := range m.epochs {
		if !ok || epoch.stopAt.Before(next) {
			next, ok = epoch.stopAt, true
		}
	}
	m.discardStaleHeapEntriesLocked()
	if len(m.dueHeap) > 0 && (!ok || m.dueHeap[0].due.Before(next)) {
		return m.dueHeap[0].due, true
	}
	return next, ok
}

func (m *Manager) discardStaleHeapEntriesLocked() {
	for len(m.dueHeap) > 0 {
		entry := m.dueHeap[0]
		epoch := m.epochs[entry.aLegID]
		if epoch != nil && epoch.revision == entry.epoch {
			target := epoch.targets[entry.targetKey]
			if target != nil && target.revision == entry.targetRev && !target.inFlight && target.dueAt.Equal(entry.due) {
				return
			}
		}
		heap.Pop(&m.dueHeap)
	}
}

type renewJob struct {
	aLeg      string
	epoch     EpochRevision
	key       string
	targetRev TargetRevision
	target    *targetState
	handle    promptcache.Handle
	operation string
	ctx       context.Context
}

func (m *Manager) claimDue(ctx context.Context, trackRenewWait bool) *renewJob {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.state != lifecycleRunning {
		return nil
	}
	// The operator clock is read before any claim mutation: a contained panic
	// in this function therefore cannot leave an admitted slot or an in-flight
	// target without a job to compensate.
	now := m.clock.Now()
	for aLeg, epoch := range m.epochs {
		// A refresh-cap hit only retires the epoch once no refresh is in flight:
		// the cap bounds new work, it must never cancel the last allowed renewal.
		if !now.Before(epoch.stopAt) || (epoch.refreshes >= m.cfg.MaxRefreshesPerIdleEpoch && !epochHasInFlight(epoch)) {
			m.invalidateLocked(aLeg, "exhausted")
		}
	}
	if m.running >= m.cfg.MaxConcurrentRenewals {
		return nil
	}
	for {
		m.discardStaleHeapEntriesLocked()
		if len(m.dueHeap) == 0 || now.Before(m.dueHeap[0].due) {
			return nil
		}
		entry := m.dueHeap[0]
		epoch := m.epochs[entry.aLegID]
		target := epoch.targets[entry.targetKey]
		// Recheck hard and soft budgets immediately before each dispatch, not
		// only at claimDue entry: a burst of due targets must not exceed the
		// refresh cap, and the provider-token budget must fit the next call.
		var skip bool
		switch {
		case epoch.refreshes >= m.cfg.MaxRefreshesPerIdleEpoch:
			skip = true
		case !m.epochsWithinBudgetLocked(epoch, target.estimatedTokens):
			m.metricLocked("budget_exhausted")
			skip = true
		case target.observation.Timing.ExpiresAt != nil && !now.Before(*target.observation.Timing.ExpiresAt):
			m.metricLocked("expired")
			skip = true
		}
		if skip {
			heap.Pop(&m.dueHeap)
			m.removeTargetLocked(epoch, entry.targetKey)
			m.enqueueReleaseLocked(target.controller, target.backend, target.observation.Handle)
			m.deleteEmptyEpochLocked(entry.aLegID, epoch)
			continue
		}
		// A custom parent may panic during cancellation setup. Leave this entry
		// in the heap until the claim can be committed.
		ctx2, cancel := context.WithCancel(ctx)
		heap.Pop(&m.dueHeap)
		target.cancel = cancel
		target.inFlight = true
		m.running++
		if trackRenewWait {
			// RunDue has no worker-pool WaitGroup. Register its job while
			// holding m.mu so Quiesce cannot begin Wait before this Add.
			m.renewWG.Add(1)
		}
		epoch.refreshes++
		if m.cfg.MaxProviderTokensPerIdleEpoch != nil {
			// Reserve only while the provider call is in flight. Committed spend
			// is monotonic and is never refunded when the target is retired.
			target.reservedTokens = target.estimatedTokens
			epoch.providerReserved += target.reservedTokens
		}
		op := m.nextOperationLocked(epoch.revision, target.sequence)
		target.operationID = op
		return &renewJob{
			aLeg: entry.aLegID, epoch: epoch.revision, key: entry.targetKey, targetRev: target.revision,
			target: target, handle: target.observation.Handle, operation: op, ctx: ctx2,
		}
	}
}

func epochHasInFlight(epoch *idleEpoch) bool {
	if epoch == nil {
		return false
	}
	for _, target := range epoch.targets {
		if target.inFlight {
			return true
		}
	}
	return false
}

func (m *Manager) epochsWithinBudgetLocked(epoch *idleEpoch, estimate int64) bool {
	if m.cfg.MaxProviderTokensPerIdleEpoch == nil {
		return true
	}
	return estimate >= 0 && epoch.providerSpent+epoch.providerReserved <= *m.cfg.MaxProviderTokensPerIdleEpoch-estimate
}

func (m *Manager) nextOperationLocked(epoch EpochRevision, seq uint64) string {
	n := m.operationSeq.Add(1)
	return fmt.Sprintf("keepwarm:%s:%d:%d:%d", m.namespace, epoch, seq, n)
}

// runRenewalJob is the one renewal-job chokepoint shared by RunDue and the
// worker pool. It owns the admission slot, and it contains a panic that escapes
// the per-callback boundaries: one poison job may therefore neither terminate
// the process nor leave its claim admitted forever.
func (m *Manager) runRenewalJob(parent context.Context, job *renewJob) {
	defer m.finishJob()
	if failure := m.contain(metricRenewalJobPanic, operationRenewalJob, func() { m.execute(parent, job) }); failure != nil {
		_ = m.contain(metricRenewalJobPanic, operationRenewalJob, func() { m.abandonRenewalJob(job) })
	}
}

// abandonRenewalJob compensates a claim whose completion never ran. It retires
// the target and releases its in-flight slot and reserved budget exactly once:
// removeTargetLocked deletes the entry and zeroes the reservation, so a late
// completion of the same job finds no live target and is classified stale.
// Committed spend is never refunded, and no provider call is retried.
//
// A claim owns a target only while the epoch and the target identity are the
// ones it was admitted for: a re-armed epoch, a retired target or a completion
// that already published a newer revision is never disturbed by the abandoning
// job, so its live handle is not released twice.
func (m *Manager) abandonRenewalJob(job *renewJob) {
	if job == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	epoch := m.epochs[job.aLeg]
	if epoch == nil || epoch.revision != job.epoch {
		// A foreground turn, session end or quiesce already withdrew the epoch
		// and released every handle it retained.
		return
	}
	target := epoch.targets[job.key]
	if target == nil || target != job.target || target.revision != job.targetRev {
		// The completion already retired the target or published a newer
		// revision from its response; nothing of this job is outstanding.
		return
	}
	if target.cancel != nil {
		target.cancel()
		target.cancel = nil
	}
	handle := target.observation.Handle
	m.removeTargetLocked(epoch, job.key)
	m.enqueueReleaseLocked(target.controller, target.backend, handle)
	m.metricLocked("control_error")
	m.deleteEmptyEpochLocked(job.aLeg, epoch)
}

func (m *Manager) execute(parent context.Context, job *renewJob) {
	timeout := m.cfg.RenewTimeout
	target := job.target
	callContext := job.ctx
	if callContext == nil {
		callContext = parent
	}
	ctx, cancel := context.WithTimeout(callContext, timeout)
	defer cancel()
	request := promptcache.RenewRequest{Handle: bytes.Clone(job.handle), OperationID: job.operation}
	record := RenewalRecord{OperationID: job.operation, ALegID: job.aLeg, TargetID: target.observation.TargetID, BackendID: target.backend, ModelID: target.model}
	if m.hooks.Accounting != nil {
		reconciliation := m.reconciliation.Load()
		if reconciliation != nil && !reconciliation.reserve() {
			m.abandonRenewalJob(job)
			m.metric("accounting_capacity")
			return
		}
		defer func() { m.accountRenewal(parent, timeout, record, reconciliation) }()
	}
	// Keep the response even if validation panics: it may already own a
	// replacement handle and carry incurred usage.
	var resp promptcache.RenewResponse
	err := guardedCall(operationRenew, func() error {
		var err error
		resp, err = target.controller.Renew(ctx, request)
		if err != nil {
			return err
		}
		return resp.Result.Validate()
	})
	record.Status, record.Accounting = resp.Result.Status, resp.Accounting
	if evidence := record.Accounting; evidence != nil {
		if invalid := evidence.Validate(); invalid != nil {
			record.Accounting = nil
			record.UsageUnknown = true
			if err == nil {
				err = invalid
			}
		}
	}
	record.Err = err
	if isPanicFailure(err) {
		record.UsageUnknown = record.Accounting == nil
		m.metric(metricRenewPanic)
	}
	if record.UsageUnknown {
		m.metric("accounting_usage_unknown")
	}
	if failure := m.contain(metricCompletionPanic, operationRenewalCompletion, func() { m.apply(job, resp, err, &record) }); failure != nil {
		_ = m.contain(metricRenewalJobPanic, operationRenewalJob, func() { m.abandonRenewalJob(job) })
	}
}

func (m *Manager) apply(job *renewJob, response promptcache.RenewResponse, err error, record *RenewalRecord) {
	m.mu.Lock()
	defer m.mu.Unlock()

	// The renewal owns a distinct, returned handle until it publishes the
	// replacement. The original remains owned by the claim (or was already
	// withdrawn). Dispose of an unadopted replacement while still fenced.
	var replacement promptcache.Handle
	if next := response.Result.Observation; next != nil && next.BackendInstanceID == job.target.backend &&
		next.Handle.Validate(true) == nil && !bytes.Equal(next.Handle, job.handle) {
		replacement = next.Handle
		defer func() {
			if replacement != nil && !m.handleOwnedLocked(handleKey{job.target.backend, string(replacement)}) {
				m.enqueueReleaseLocked(job.target.controller, job.target.backend, replacement)
			}
		}()
	}
	epoch := m.epochs[job.aLeg]
	target := (*targetState)(nil)
	if epoch != nil {
		target = epoch.targets[job.key]
	}
	if epoch == nil || epoch.revision != job.epoch || target == nil || target != job.target || target.revision != job.targetRev || !target.inFlight {
		record.Stale = true
		m.metricLocked("stale_result")
		return
	}
	target.inFlight = false
	if target.cancel != nil {
		target.cancel()
		target.cancel = nil
	}
	if m.cfg.MaxProviderTokensPerIdleEpoch != nil {
		if target.reservedTokens > 0 {
			epoch.providerReserved -= target.reservedTokens
			if epoch.providerReserved < 0 {
				epoch.providerReserved = 0
			}
		}
		actual := target.estimatedTokens
		if record.Accounting != nil && record.Accounting.TotalTokens != nil {
			actual = *record.Accounting.TotalTokens
		}
		epoch.providerSpent += actual
		target.estimatedTokens = actual
		target.reservedTokens = 0
	}
	if err != nil {
		m.removeTargetLocked(epoch, job.key)
		m.enqueueReleaseLocked(target.controller, target.backend, target.observation.Handle)
		m.metricLocked("control_error")
		m.deleteEmptyEpochLocked(job.aLeg, epoch)
		return
	}
	switch response.Result.Status {
	case promptcache.Renewed, promptcache.StillResident, promptcache.ColdRecreated:
		if m.rescheduleLocked(job, epoch, target, response.Result) {
			replacement = nil
		}
	case promptcache.Stale, promptcache.Unsupported, promptcache.ControlFailed:
		m.removeTargetLocked(epoch, job.key)
		m.enqueueReleaseLocked(target.controller, target.backend, target.observation.Handle)
		m.metricLocked(string(response.Result.Status))
	default:
		m.removeTargetLocked(epoch, job.key)
		m.enqueueReleaseLocked(target.controller, target.backend, target.observation.Handle)
		m.metricLocked("control_error")
	}
	// A refresh-cap hit retires the epoch only once every already-admitted
	// refresh has completed: completing one target must never cancel a sibling
	// that is still in flight. The dispatch side enforces the same rule.
	if len(epoch.targets) == 0 || (epoch.refreshes >= m.cfg.MaxRefreshesPerIdleEpoch && !epochHasInFlight(epoch)) {
		m.invalidateLocked(job.aLeg, "exhausted")
	}
}

func (m *Manager) rescheduleLocked(job *renewJob, epoch *idleEpoch, target *targetState, result promptcache.RenewResult) bool {
	cold := result.Status == promptcache.ColdRecreated
	if cold {
		epoch.coldRecreates++
	}
	next := result.Observation
	var reason string
	switch {
	case cold && (!m.cfg.ContinueAfterColdRecreate || epoch.coldRecreates > m.cfg.MaxColdRecreatesPerIdleEpoch || next == nil):
		reason = "cold_recreated"
	case next == nil || next.BackendInstanceID != target.backend:
		reason = "no_schedule"
	case m.releasing.matches(target.backend, next.Handle):
		reason = "handle_releasing"
	default:
		due, ok, skip := m.scheduleLocked(*next, target.backend, target.model, m.clock.Now(), epoch.revision)
		if ok {
			oldHandle := target.observation.Handle
			target.observation = *next
			target.revision++
			target.dueAt = due
			heap.Push(&m.dueHeap, scheduleEntry{due: due, sequence: target.sequence, aLegID: job.aLeg, epoch: epoch.revision, targetKey: job.key, targetRev: target.revision})
			if !bytes.Equal(oldHandle, next.Handle) {
				m.enqueueReleaseLocked(target.controller, target.backend, oldHandle)
			}
			if !cold {
				m.metricLocked(string(result.Status))
			}
			return true
		}
		reason = skip
	}
	m.removeTargetLocked(epoch, job.key)
	m.enqueueReleaseLocked(target.controller, target.backend, target.observation.Handle)
	m.metricLocked(reason)
	m.deleteEmptyEpochLocked(job.aLeg, epoch)
	return false
}

func (m *Manager) deleteEmptyEpochLocked(aLegID string, epoch *idleEpoch) {
	if epoch != nil && len(epoch.targets) == 0 && m.epochs[aLegID] == epoch {
		delete(m.epochs, aLegID)
	}
}

func (m *Manager) removeTargetLocked(epoch *idleEpoch, key string) *targetState {
	target := epoch.targets[key]
	if target == nil {
		return nil
	}
	delete(epoch.targets, key)
	if m.cfg.MaxProviderTokensPerIdleEpoch != nil && target.reservedTokens > 0 {
		epoch.providerReserved -= target.reservedTokens
		if epoch.providerReserved < 0 {
			epoch.providerReserved = 0
		}
		target.reservedTokens = 0
	}
	return target
}
