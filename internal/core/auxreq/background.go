package auxreq

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	coreauth "github.com/aiproxer/aiproxer/internal/core/auth"
	"github.com/aiproxer/aiproxer/internal/core/execctx"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/auxiliary"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/execview"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/genpin"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/submission"
)

var (
	// ErrQueueFull means the bounded scheduler cannot admit another distinct job.
	ErrQueueFull = errors.New("auxreq: background queue is full")
	// ErrSchedulerClosed means no new work is admitted after process shutdown starts.
	ErrSchedulerClosed = errors.New("auxreq: background scheduler is closed")
	// ErrInvalidCoalesceKey prevents uncommitted or otherwise unkeyed work from
	// entering the billable background scheduler.
	ErrInvalidCoalesceKey = errors.New("auxreq: empty coalescing key")
	// ErrInvalidJobID means Await was given an empty identifier.
	ErrInvalidJobID = errors.New("auxreq: empty job id")
	// ErrJobNotFound means a result was forgotten or evicted from bounded retention.
	ErrJobNotFound = errors.New("auxreq: job result not found")
	// ErrResultTooLarge means collection exceeded the scheduler's result byte bound.
	ErrResultTooLarge = errors.New("auxreq: collected result exceeds configured bound")
)

// Panic boundaries use static operation names so a recovered panic is
// classified without carrying the raw panic payload into a job result.
const (
	auxBackgroundExecutionOperation  = "aux_background_execution"
	auxBackgroundSubmitOperation     = "aux_background_submit"
	auxBackgroundPinReleaseOperation = "aux_background_pin_release"
	auxBackgroundFinishOperation     = "aux_background_finish"
)

const (
	defaultBackgroundWorkers     = 1
	defaultBackgroundQueue       = 32
	defaultBackgroundResults     = 128
	defaultBackgroundResultTTL   = 10 * time.Minute
	defaultBackgroundJobTimeout  = time.Minute
	defaultBackgroundResultBytes = 8 << 20
)

// SchedulerConfig bounds all process-local background state. Zero values use
// conservative defaults; negative values are rejected.
type SchedulerConfig struct {
	Workers        int
	QueueCapacity  int
	MaxResults     int
	ResultTTL      time.Duration
	JobTimeout     time.Duration
	MaxResultBytes int
	// Now supplies result-retention bookkeeping time. Absolute deadlines use
	// the same clock as context.WithDeadline.
	Now func() time.Time
}

// BackgroundSchedulerConfig is an additive name for callers that prefer the
// capability's full name.
type BackgroundSchedulerConfig = SchedulerConfig

type backgroundJob struct {
	id             auxiliary.JobID
	key            string
	req            auxiliary.Request
	runner         ExecutorRunner
	pin            genpin.Pin
	timeout        time.Duration
	deadline       time.Time
	maxOutputBytes int
	done           chan struct{}
	release        sync.Once
	notifyOnce     sync.Once
	// expiry ends the job when its absolute deadline passes while it still
	// waits in the queue. It is armed under the scheduler mutex when the job
	// is published and stopped when the job reaches a terminal state, so a
	// deadline is never decided by an early check alone.
	expiry *time.Timer

	// The fields below are protected by BackgroundScheduler.mu.
	queuePrev, queueNext *backgroundJob

	// terminal marks the single owner allowed to publish this job's terminal
	// state; finished marks the published snapshot observed by Await and Poll.
	terminal       bool
	finished       bool
	forgotten      bool
	result         *aipapi.Collected
	err            error
	completedAt    time.Time
	completedOrder uint64
	scope          scope.PrincipalScopeView
	hasScope       bool

	resultPosition, resultMirrorPosition int

	// receipt is the immutable host operation receipt the runtime executor
	// published for this job, retained with the result under the same
	// scheduler lock and bounded lifetime.
	receipt execctx.ExecutionReceipt

	// sponsorship is the operator-declared funding decision captured at
	// submission. The worker context is derived from the process root, so the
	// decision is carried explicitly instead of being inherited from the
	// submitting context.
	sponsorship    execctx.Sponsorship
	hasSponsorship bool

	// submission is a trusted, scope-reduced child identity captured at enqueue
	// time. It carries no parent BillingCallID, session, A-leg, store, or call.
	// The process-owned worker context cannot inherit request-local authority.
	submission    submission.Authority
	hasSubmission bool
}

// BackgroundScheduler owns a fixed worker pool and a bounded result registry
// for process-scoped auxiliary collection. It is intentionally not a generic
// task runner: jobs contain only a canonical auxiliary request and a captured
// ExecutorRunner.
type BackgroundScheduler struct {
	root   context.Context
	cancel context.CancelFunc
	runner func() ExecutorRunner
	cfg    SchedulerConfig
	ready  chan struct{}

	mu        sync.Mutex
	queue     backgroundQueue
	closed    bool
	jobs      map[auxiliary.JobID]*backgroundJob
	byKey     map[string]auxiliary.JobID
	retained  retainedResultIndex
	sequence  atomic.Uint64
	completed atomic.Uint64
	wg        sync.WaitGroup
	// expiryWG tracks queue-expiry callbacks that already took ownership of a
	// job, so Close joins them before draining the remaining queue.
	expiryWG  sync.WaitGroup
	closeOnce sync.Once
	closeErr  error
}

func (s *BackgroundScheduler) now() time.Time {
	if s != nil && s.cfg.Now != nil {
		return s.cfg.Now()
	}
	return time.Now()
}

// NewBackgroundScheduler creates a process-owned collector. The runner
// provider is consulted synchronously on each accepted direct submission;
// workers use the captured runner and never acquire a later generation. Use
// BindRunner when a generation snapshot needs an immutable client view.
func NewBackgroundScheduler(root context.Context, runner func() ExecutorRunner, cfg SchedulerConfig) (*BackgroundScheduler, error) {
	if cfg.Workers < 0 || cfg.QueueCapacity < 0 || cfg.MaxResults < 0 || cfg.MaxResultBytes < 0 || cfg.ResultTTL < 0 || cfg.JobTimeout < 0 {
		return nil, fmt.Errorf("auxreq: scheduler bounds must be non-negative")
	}
	if cfg.Workers == 0 {
		cfg.Workers = defaultBackgroundWorkers
	}
	if cfg.QueueCapacity == 0 {
		cfg.QueueCapacity = defaultBackgroundQueue
	}
	if cfg.MaxResults == 0 {
		cfg.MaxResults = defaultBackgroundResults
	}
	if cfg.ResultTTL == 0 {
		cfg.ResultTTL = defaultBackgroundResultTTL
	}
	if cfg.JobTimeout == 0 {
		cfg.JobTimeout = defaultBackgroundJobTimeout
	}
	if cfg.MaxResultBytes == 0 {
		cfg.MaxResultBytes = defaultBackgroundResultBytes
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if root == nil {
		root = context.Background()
	}
	ctx, cancel := context.WithCancel(root)
	s := &BackgroundScheduler{
		root:   ctx,
		cancel: cancel,
		runner: runner,
		cfg:    cfg,
		ready:  make(chan struct{}, 1),
		jobs:   make(map[auxiliary.JobID]*backgroundJob),
		byKey:  make(map[string]auxiliary.JobID),
	}
	s.wg.Add(cfg.Workers)
	for range cfg.Workers {
		go s.worker()
	}
	return s, nil
}

// NewBackgroundClient is a convenience constructor with the SDK capability's
// name. It preserves the concrete scheduler for callers that need Close.
func NewBackgroundClient(root context.Context, runner func() ExecutorRunner, cfg SchedulerConfig) (*BackgroundScheduler, error) {
	return NewBackgroundScheduler(root, runner, cfg)
}

// BindRunner returns a generation-bound view over the process-owned scheduler.
// The view contains no worker, queue, or result state of its own. Its runner is
// immutable for the lifetime of the view; Await and Forget continue to use the
// scheduler's process-owned result registry.
func (s *BackgroundScheduler) BindRunner(runner ExecutorRunner) auxiliary.BackgroundClient {
	return boundBackgroundClient{scheduler: s, runner: runner}
}

type boundBackgroundClient struct {
	scheduler *BackgroundScheduler
	runner    ExecutorRunner
}

func (c boundBackgroundClient) SubmitCollect(ctx context.Context, req auxiliary.Request, opts auxiliary.SubmitOptions) (auxiliary.JobID, error) {
	if c.runner == nil {
		return "", auxiliary.ErrNotConfigured
	}
	if c.scheduler == nil {
		return "", ErrSchedulerClosed
	}
	return c.scheduler.submitCollect(ctx, req, opts, c.runner, true)
}

func (c boundBackgroundClient) Await(ctx context.Context, id auxiliary.JobID) (aipapi.Collected, error) {
	if c.scheduler == nil {
		return aipapi.Collected{}, ErrSchedulerClosed
	}
	return c.scheduler.Await(ctx, id)
}

func (c boundBackgroundClient) Forget(id auxiliary.JobID) {
	if c.scheduler != nil {
		c.scheduler.Forget(id)
	}
}

func (c boundBackgroundClient) AwaitWithReceipt(ctx context.Context, id auxiliary.JobID) (aipapi.Collected, ExecutionReceipt, error) {
	if c.scheduler == nil {
		return aipapi.Collected{}, ExecutionReceipt{}, ErrSchedulerClosed
	}
	return c.scheduler.AwaitWithReceipt(ctx, id)
}

func (c boundBackgroundClient) Poll(ctx context.Context, id auxiliary.JobID) (auxiliary.PollResult, error) {
	if c.scheduler == nil {
		return auxiliary.PollResult{}, ErrSchedulerClosed
	}
	return c.scheduler.Poll(ctx, id)
}

func (s *BackgroundScheduler) worker() {
	defer s.wg.Done()
	for {
		select {
		case <-s.root.Done():
			s.drainCanceled()
			return
		case <-s.ready:
			if job := s.dequeue(); job != nil {
				s.run(job)
			}
		}
	}
}

// drainCanceled releases jobs that were still buffered when an externally
// canceled process root stopped admission.
func (s *BackgroundScheduler) drainCanceled() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.drainQueue(fmt.Errorf("%w: %w", ErrSchedulerClosed, s.root.Err()))
}

func (s *BackgroundScheduler) drainQueue(err error) {
	for job := s.dequeue(); job != nil; job = s.dequeue() {
		s.terminalize(job, nil, execctx.ExecutionReceipt{}, err)
	}
}

func (s *BackgroundScheduler) dequeue() *backgroundJob {
	s.mu.Lock()
	defer s.mu.Unlock()
	job := s.queue.head
	if job == nil {
		return nil
	}
	s.queue.remove(job)
	if s.queue.head != nil && !s.closed {
		s.wakeWorkerLocked()
	}
	return job
}

// A wake is a hint, since a timer may remove the last job before a worker
// takes it. Dequeue relays the wake when more work remains.
func (s *BackgroundScheduler) wakeWorkerLocked() {
	select {
	case s.ready <- struct{}{}:
	default:
	}
}

// run executes one job. The recovery covers the whole execution boundary, not
// only the runner call: context setup, attribution and collection are also
// scheduler-owned work whose panic must still produce exactly one terminal
// result. The deferred terminalization always runs, so no path can strand an
// Await waiter.
func (s *BackgroundScheduler) run(job *backgroundJob) {
	if s.jobFinished(job) {
		job.signalDone()
		return
	}
	var collected *aipapi.Collected
	var receipt execctx.ExecutionReceipt
	var runErr error
	defer func() {
		if recovered := recover(); recovered != nil {
			collected = nil
			runErr = fmt.Errorf("auxreq: background execution failed: %w",
				safety.Capture(safety.BoundaryWorker, auxBackgroundExecutionOperation, recovered))
		}
		s.terminalize(job, collected, receipt, runErr)
	}()
	if err := s.root.Err(); err != nil {
		runErr = fmt.Errorf("%w: %w", ErrSchedulerClosed, err)
		return
	}
	ctx, cancel := context.WithTimeout(s.root, job.timeout)
	defer cancel()
	if !job.deadline.IsZero() {
		var cancelDeadline context.CancelFunc
		ctx, cancelDeadline = context.WithDeadline(ctx, job.deadline)
		defer cancelDeadline()
	}
	if err := ctx.Err(); err != nil {
		runErr = err
		return
	}
	ctx = workerAttributionContext(ctx, job.req, job.scope, job.hasScope)
	if job.hasSponsorship {
		ctx = execctx.WithSponsorship(ctx, job.sponsorship)
	}
	if job.hasSubmission {
		ctx = submission.WithAuthority(ctx, job.submission)
	}
	stream, receipt, err := (Client{}).streamWithRunnerReceipt(ctx, job.req, job.runner, false)
	if err == nil {
		var collectedValue aipapi.Collected
		effective := s.cfg.MaxResultBytes
		if job.maxOutputBytes > 0 && job.maxOutputBytes < effective {
			effective = job.maxOutputBytes
		}
		defaultLimits := aipapi.DefaultCollectLimits()
		limits := aipapi.CollectLimits{
			MaxTextBytes:             effective,
			MaxReasoningBytes:        effective,
			MaxToolArgsTotalBytes:    effective,
			MaxWarnings:              defaultLimits.MaxWarnings,
			MaxAssistantMediaParts:   defaultLimits.MaxAssistantMediaParts,
			MaxAggregatePayloadBytes: effective,
		}
		collectedValue, runErr = aipapi.CollectWithLimits(ctx, stream, limits)
		if runErr != nil && errors.Is(runErr, aipapi.ErrCollectLimitExceeded) {
			runErr = fmt.Errorf("%w: %w: %w", ErrResultTooLarge, auxiliary.ErrResultTooLarge, runErr)
		}
		collected = &collectedValue
		if runErr == nil && estimateCollectedBytes(collected) > effective {
			runErr = fmt.Errorf("%w: %w", ErrResultTooLarge, auxiliary.ErrResultTooLarge)
		}
	} else {
		if stream != nil {
			_ = stream.Close()
		}
		runErr = err
	}
}

func (s *BackgroundScheduler) jobFinished(job *backgroundJob) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return job.finished
}

func workerAttributionContext(ctx context.Context, req auxiliary.Request, parent scope.PrincipalScopeView, hasScope bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if hasScope {
		parent.Origin = scope.OriginInternal
		if req.ParentTraceID != "" {
			parent.ParentTraceID = scope.Known(req.ParentTraceID)
		}
		ctx = scope.WithScope(ctx, parent)
	}
	return ctx
}

// SubmitCollect synchronously captures the current executor and generation
// pin, then transfers both into the bounded queue. Parent cancellation after
// this handoff does not cancel worker execution.
func (s *BackgroundScheduler) SubmitCollect(ctx context.Context, req auxiliary.Request, opts auxiliary.SubmitOptions) (auxiliary.JobID, error) {
	return s.submitCollect(ctx, req, opts, nil, false)
}

// submitCollect performs common admission and ownership transfer for direct
// and generation-bound clients. A bound client supplies the runner already;
// direct clients resolve their provider only after the coalescing fast path.
func (s *BackgroundScheduler) submitCollect(ctx context.Context, req auxiliary.Request, opts auxiliary.SubmitOptions, boundRunner ExecutorRunner, bound bool) (id auxiliary.JobID, err error) {
	var pin genpin.Pin
	var admitted bool
	defer func() {
		if recovered := recover(); recovered != nil {
			id = ""
			err = fmt.Errorf("%w: %w", auxiliary.ErrSubmitFailed,
				safety.Capture(safety.BoundaryWorker, auxBackgroundSubmitOperation, recovered))
		}
		if !admitted && pin != nil {
			if releaseErr := releaseBackgroundPin(pin); releaseErr != nil {
				id = ""
				if err == nil {
					err = auxiliary.ErrSubmitFailed
				}
				err = terminalJobError(err, releaseErr)
			}
		}
		if err == nil && id != "" {
			safeInvokeOnCoalesced(opts.OnCoalesced, !admitted)
		}
	}()
	if bound && boundRunner == nil {
		return "", auxiliary.ErrNotConfigured
	}
	if s == nil {
		return "", ErrSchedulerClosed
	}
	if ctx == nil {
		return "", aipapi.ErrNilContext
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if deadlinePassed(opts.Deadline) {
		return "", context.DeadlineExceeded
	}
	if req.Call == nil {
		return "", fmt.Errorf("auxreq: nil call: %w", aipapi.ErrInvalidCall)
	}
	key := strings.TrimSpace(opts.CoalesceKey)
	if key == "" {
		return "", ErrInvalidCoalesceKey
	}
	if existing, err := s.findCoalesced(ctx, key, opts.Deadline); err != nil {
		return "", err
	} else if existing != "" {
		return existing, nil
	}
	run := boundRunner
	if !bound {
		if s.runner == nil {
			return "", auxiliary.ErrNotConfigured
		}
		run = s.runner()
		if run == nil {
			return "", auxiliary.ErrNotConfigured
		}
	}

	if ret, ok := genpin.FromContext(ctx); ok && ret != nil {
		var retained bool
		pin, retained = ret.Retain(genpin.KindAsync)
		if !retained || pin == nil {
			return "", fmt.Errorf("auxreq: runtime generation pin retain failed: %w", aipapi.ErrInvalidCall)
		}
	}
	request := cloneRequest(req)
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = s.cfg.JobTimeout
	}
	job := &backgroundJob{
		key:            key,
		req:            request,
		runner:         run,
		pin:            pin,
		timeout:        timeout,
		deadline:       opts.Deadline,
		maxOutputBytes: opts.MaxOutputBytes,
		done:           make(chan struct{}),
	}
	if parent, ok := scope.ScopeFromContext(ctx); ok {
		job.scope = parent
		job.hasScope = true
	} else if p, ok := execview.PrincipalFromContext(ctx); ok && strings.TrimSpace(p.ID) != "" {
		job.scope, job.hasScope = coreauth.ScopeFromLegacyPrincipal(p), true
	}
	// The operator-declared funding decision is captured here, at
	// submission: the worker context is derived from the process root, so an
	// inherited context value would never reach the execution.
	if decl, ok := execctx.SponsorshipFromContext(ctx); ok {
		job.sponsorship = decl
		job.hasSponsorship = true
	}
	// Reuse BF405's trusted auxiliary derivation at the enqueue boundary.
	// Capture the child submission and tenant/principal, never the parent's
	// billing call or session identity. It is context-only, not call metadata.
	if parent, ok := submission.AuthorityFromContext(ctx); ok {
		if child, derived := trustedChildLineage(parent); derived {
			job.submission = child
			job.hasSubmission = true
		}
	}

	id, admitted, err = s.publishJob(ctx, job)
	if errors.Is(err, ErrQueueFull) {
		err = fmt.Errorf("%w: %w", auxiliary.ErrQueueSaturated, err)
	} else if err != nil && !errors.Is(err, auxiliary.ErrQueueSaturated) && !errors.Is(err, ErrSchedulerClosed) && !errors.Is(err, auxiliary.ErrNotConfigured) && !errors.Is(err, ErrInvalidCoalesceKey) && !errors.Is(err, aipapi.ErrInvalidCall) && !errors.Is(err, aipapi.ErrNilContext) && !callerBoundError(err) {
		// Preserve typed taxonomy for unknown submit failures; wrap with ErrSubmitFailed.
		err = fmt.Errorf("%w: %w", auxiliary.ErrSubmitFailed, err)
	}
	return id, err
}

// callerBoundError reports whether err is the caller's own bound — its
// cancellation or its absolute deadline — rather than a scheduler failure. Such
// an error keeps its identity instead of being relabeled a submit failure.
func callerBoundError(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

// findCoalesced checks the existing job before resolving a runner or retaining a pin.
func (s *BackgroundScheduler) findCoalesced(ctx context.Context, key string, deadline time.Time) (auxiliary.JobID, error) {
	if err := s.lockAdmission(ctx); err != nil {
		return "", err
	}
	defer s.mu.Unlock()
	id := s.byKey[key]
	if id != "" && deadlinePassed(deadline) {
		return "", context.DeadlineExceeded
	}
	return id, nil
}

// lockAdmission returns with mu held only on success. Check the captured
// cancellation channel under the lock, never a caller-supplied context method.
func (s *BackgroundScheduler) lockAdmission(ctx context.Context) error {
	now := s.now()
	if err := ctx.Err(); err != nil {
		return err
	}
	done := ctx.Done()
	s.mu.Lock()
	s.cleanupLocked(now)
	if s.closed || s.root.Err() != nil {
		s.mu.Unlock()
		return ErrSchedulerClosed
	}
	select {
	case <-done:
		s.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		return context.Canceled
	default:
		return nil
	}
}

func deadlinePassed(deadline time.Time) bool {
	return !deadline.IsZero() && time.Until(deadline) <= 0
}

// safeInvokeOnCoalesced invokes the optional coalescing observer outside any lock
// and recovers from panics so an SDK consumer cannot crash the scheduler.
func safeInvokeOnCoalesced(fn func(bool), coalesced bool) {
	if fn == nil {
		return
	}
	defer func() {
		_ = recover()
	}()
	fn(coalesced)
}

// publishJob commits one job to the bounded queue. It is the publication
// boundary: the caller's context and the job's absolute deadline are
// revalidated here, because resolving the runner, acquiring the generation
// pin and cloning the request can all outlive the bound the caller asked for.
// A job that reaches the queue also gets its expiry timer armed, so a
// deadline that passes while the job waits for a worker ends the job without a
// worker.
func (s *BackgroundScheduler) publishJob(ctx context.Context, job *backgroundJob) (auxiliary.JobID, bool, error) {
	if err := s.lockAdmission(ctx); err != nil {
		return "", false, err
	}
	defer s.mu.Unlock()
	if deadlinePassed(job.deadline) {
		return "", false, context.DeadlineExceeded
	}
	if id, ok := s.byKey[job.key]; ok {
		return id, false, nil
	}
	job.id = s.nextID()
	if s.queue.size == s.cfg.QueueCapacity {
		return "", false, fmt.Errorf("%w: %w", auxiliary.ErrQueueSaturated, ErrQueueFull)
	}
	s.jobs[job.id], s.byKey[job.key] = job, job.id
	s.queue.push(job)
	s.armExpiryLocked(job)
	s.wakeWorkerLocked()
	return job.id, true, nil
}

// armExpiryLocked starts the timer that ends a queued job when its absolute
// deadline passes. The timer is the only mechanism that can end a job that no
// worker has picked up: a worker may be busy for longer than the deadline, and
// the deadline bounds the queue residence as much as the execution.
func (s *BackgroundScheduler) armExpiryLocked(job *backgroundJob) {
	if job.deadline.IsZero() {
		return
	}
	remaining := time.Until(job.deadline)
	job.expiry = time.AfterFunc(remaining, func() { s.expire(job) })
}

// expire ends a job whose absolute deadline passed while it waited in the
// queue. The job becomes terminal without a worker, its generation pin is
// released exactly once, and its queue slot is freed so an expired job cannot
// saturate the queue for healthy submissions. A job a worker already owns is
// left alone: that worker's execution context carries the same deadline and
// ends the job there.
func (s *BackgroundScheduler) expire(job *backgroundJob) {
	if job == nil {
		return
	}
	if !s.claimQueuedExpiry(job) {
		return
	}
	defer s.expiryWG.Done()
	s.terminalize(job, nil, execctx.ExecutionReceipt{}, context.DeadlineExceeded)
}

// claimQueuedExpiry takes the terminal ownership of a job that is still queued
// and registers the in-flight expiry with Close. It returns false when shutdown
// or a worker already owns the job.
func (s *BackgroundScheduler) claimQueuedExpiry(job *backgroundJob) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		// The shutdown drain owns the queued jobs.
		return false
	}
	if !s.queue.remove(job) {
		return false
	}
	s.expiryWG.Add(1)
	return true
}

func (s *BackgroundScheduler) nextID() auxiliary.JobID {
	return auxiliary.JobID(fmt.Sprintf("aux-%d", s.sequence.Add(1)))
}

func cloneRequest(req auxiliary.Request) auxiliary.Request {
	out := req
	if req.Call != nil {
		call := aipapi.CloneCall(*req.Call)
		out.Call = &call
	}
	if len(req.DisablePlugins) > 0 {
		out.DisablePlugins = append([]string(nil), req.DisablePlugins...)
	}
	return out
}

// terminalize is the single terminal publication entry point. Every owner that
// can end a job (worker completion, queue expiry, shutdown drain) goes through
// it, so a panic on any one boundary still publishes one truthful terminal
// state and wakes Await exactly once.
func (s *BackgroundScheduler) terminalize(job *backgroundJob, result *aipapi.Collected, receipt execctx.ExecutionReceipt, err error) {
	if job == nil || !s.claimTerminal(job) {
		return
	}
	defer job.signalDone()
	defer func() {
		if recovered := recover(); recovered != nil {
			s.publishTerminalPanic(job, receipt, err, safety.Capture(safety.BoundaryWorker, auxBackgroundFinishOperation, recovered))
		}
	}()
	s.finish(job, result, receipt, err)
}

func (s *BackgroundScheduler) finish(job *backgroundJob, result *aipapi.Collected, receipt execctx.ExecutionReceipt, err error) {
	// Read the clock outside the scheduler lock: it is a caller-supplied
	// callback and must never be able to strand the mutex.
	completedAt := s.now()
	// Cleanup is a callback boundary of its own. It runs outside the lock and
	// its panic is classified, so the terminal snapshot can still be published.
	releaseErr := job.releasePinSafely()
	finalErr := terminalJobError(err, releaseErr)
	var finalResult *aipapi.Collected
	if finalErr == nil {
		finalResult = aipapi.CloneCollected(result)
	}
	s.storeTerminal(job, finalResult, receipt, completedAt, finalErr)
}

// claimTerminal marks the single owner allowed to publish this job's terminal
// state. Worker completion, expiry and shutdown can race; the claim makes the
// winner unique without holding the lock across cleanup callbacks.
func (s *BackgroundScheduler) claimTerminal(job *backgroundJob) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if job.terminal {
		return false
	}
	job.terminal = true
	return true
}

// storeTerminal publishes the terminal snapshot. No cleanup callback runs
// under the lock, and a repeated publication is a no-op.
func (s *BackgroundScheduler) storeTerminal(job *backgroundJob, result *aipapi.Collected, receipt execctx.ExecutionReceipt, completedAt time.Time, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if job.finished {
		return
	}
	job.finished = true
	job.err = err
	job.completedAt = completedAt
	job.completedOrder = s.completed.Add(1)
	if job.expiry != nil {
		// The job is terminal: its expiry timer has nothing left to end.
		job.expiry.Stop()
		job.expiry = nil
	}
	job.receipt = receipt
	job.result = result
	if !job.forgotten {
		s.jobs[job.id] = job
		s.byKey[job.key] = job.id
		s.retained.add(job)
		s.cleanupLocked(job.completedAt)
	}
}

// publishTerminalPanic is the last-resort publication after a panic in the
// finish path. It still attempts the one-shot pin release, withholds any result
// and reports a classified failure.
func (s *BackgroundScheduler) publishTerminalPanic(job *backgroundJob, receipt execctx.ExecutionReceipt, prior error, pe *safety.PanicError) {
	if job == nil {
		return
	}
	releaseErr := job.releasePinSafely()
	finishErr := fmt.Errorf("auxreq: background terminalization failed: %w", pe)
	if prior != nil {
		finishErr = errors.Join(prior, finishErr)
	}
	s.storeTerminal(job, nil, receipt, time.Now(), terminalJobError(finishErr, releaseErr))
}

// releasePinSafely releases the submit-time generation pin at most once. A
// panicking release is classified instead of escaping the scheduler; the
// ownership outcome is then visible as a terminal job failure rather than a
// false success.
func (j *backgroundJob) releasePinSafely() error {
	var releaseErr error
	j.release.Do(func() { releaseErr = releaseBackgroundPin(j.pin) })
	return releaseErr
}

func releaseBackgroundPin(pin genpin.Pin) error {
	if pin == nil {
		return nil
	}
	err := safety.Call(safety.BoundaryWorker, auxBackgroundPinReleaseOperation, func() error {
		pin.Release()
		return nil
	})
	if pe, ok := err.(*safety.PanicError); ok {
		_ = safety.Call(safety.BoundaryWorker, "aux_background_pin_diagnostic", func() error {
			slog.LogAttrs(context.Background(), slog.LevelError, "auxreq: generation pin ownership uncertain", safety.PanicSlogFieldAttrs(pe)...)
			return nil
		})
	}
	return err
}

// terminalJobError keeps execution and cleanup failures distinguishable while
// preserving error identity. A failed cleanup can never be reported as success.
func terminalJobError(runErr, releaseErr error) error {
	if releaseErr == nil {
		return runErr
	}
	releaseFailure := fmt.Errorf("auxreq: background pin release failed: %w", releaseErr)
	if runErr == nil {
		return releaseFailure
	}
	return errors.Join(runErr, releaseFailure)
}

func (j *backgroundJob) signalDone() {
	j.notifyOnce.Do(func() { close(j.done) })
}

// Await waits for a bounded result without inheriting the worker's lifetime.
func (s *BackgroundScheduler) Await(ctx context.Context, id auxiliary.JobID) (out aipapi.Collected, err error) {
	out, _, err = s.await(ctx, id)
	return out, err
}

// AwaitWithReceipt returns the collected result, the job's host operation
// receipt and the job error from one locked snapshot. It is the internal
// receipt-aware sibling of Await; the public SDK contract is unchanged.
func (s *BackgroundScheduler) AwaitWithReceipt(ctx context.Context, id auxiliary.JobID) (out aipapi.Collected, receipt ExecutionReceipt, err error) {
	return s.await(ctx, id)
}

func (s *BackgroundScheduler) await(ctx context.Context, id auxiliary.JobID) (out aipapi.Collected, receipt ExecutionReceipt, err error) {
	if s == nil {
		return out, receipt, ErrSchedulerClosed
	}
	if ctx == nil {
		return out, receipt, aipapi.ErrNilContext
	}
	if strings.TrimSpace(string(id)) == "" {
		return out, receipt, ErrInvalidJobID
	}
	now := s.now()
	s.mu.Lock()
	s.cleanupLocked(now)
	job, ok := s.jobs[id]
	if !ok {
		s.mu.Unlock()
		return out, receipt, ErrJobNotFound
	}
	done := job.done
	s.mu.Unlock()
	select {
	case <-ctx.Done():
		return out, receipt, ctx.Err()
	case <-done:
	}
	s.mu.Lock()
	job, ok = s.jobs[id]
	if !ok || job.forgotten {
		s.mu.Unlock()
		return out, receipt, ErrJobNotFound
	}
	if !job.finished {
		s.mu.Unlock()
		return out, receipt, errors.New("auxreq: job completion state unavailable")
	}
	receipt = ExecutionReceipt{Execution: job.receipt, CompletedAt: job.completedAt}
	jobErr := job.err
	// The published result is immutable. Forget removes the registry entry,
	// not the snapshot already held by this reader.
	result := job.result
	s.mu.Unlock()
	if jobErr != nil {
		return out, receipt, jobErr
	}
	if result == nil {
		return out, receipt, errors.New("auxreq: completed job has no result")
	}
	aipapi.CloneCollectedInto(&out, result)
	return out, receipt, nil
}

// Poll inspects a background job without blocking. It distinguishes pending,
// completed, failed, and not-found/expired states, clones completed results
// defensively, and does not consume or forget the job.
func (s *BackgroundScheduler) Poll(ctx context.Context, id auxiliary.JobID) (auxiliary.PollResult, error) {
	if s == nil {
		return auxiliary.PollResult{}, ErrSchedulerClosed
	}
	if ctx == nil {
		return auxiliary.PollResult{}, aipapi.ErrNilContext
	}
	if err := ctx.Err(); err != nil {
		return auxiliary.PollResult{}, err
	}
	if strings.TrimSpace(string(id)) == "" {
		return auxiliary.PollResult{}, ErrInvalidJobID
	}
	now := s.now()
	s.mu.Lock()
	s.cleanupLocked(now)
	job, ok := s.jobs[id]
	if !ok {
		s.mu.Unlock()
		return auxiliary.PollResult{State: auxiliary.PollNotFound}, nil
	}
	finished := job.finished
	jobErr := job.err
	resultPtr := job.result
	s.mu.Unlock()
	if !finished {
		return auxiliary.PollResult{State: auxiliary.PollPending}, nil
	}
	if jobErr != nil {
		return auxiliary.PollResult{State: auxiliary.PollFailed, Err: jobErr}, nil
	}
	if resultPtr == nil {
		return auxiliary.PollResult{State: auxiliary.PollFailed, Err: errors.New("auxreq: completed job has no result")}, nil
	}
	var collected aipapi.Collected
	aipapi.CloneCollectedInto(&collected, resultPtr)
	return auxiliary.PollResult{State: auxiliary.PollCompleted, Collected: collected}, nil
}

// Forget removes a result (or prevents a pending result from being retained)
// from the bounded registry. Active work still owns its submit-time pin until
// terminal worker completion.
func (s *BackgroundScheduler) Forget(id auxiliary.JobID) {
	if s == nil || strings.TrimSpace(string(id)) == "" {
		return
	}
	s.mu.Lock()
	if job := s.jobs[id]; job != nil {
		s.forgetLocked(job)
	}
	s.mu.Unlock()
}

func (s *BackgroundScheduler) forgetLocked(job *backgroundJob) {
	job.forgotten = true
	delete(s.jobs, job.id)
	if s.byKey[job.key] == job.id {
		delete(s.byKey, job.key)
	}
	if job.finished {
		s.retained.remove(job)
	}
}

// Close stops admission, cancels worker contexts, joins all workers, and
// drains any jobs that were still buffered so every retained pin is released.
func (s *BackgroundScheduler) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		s.cancel()
		s.wg.Wait()
		// Queue expiry that already took ownership of a job keeps that ownership;
		// join it before the drain claims whatever is still buffered.
		s.expiryWG.Wait()
		s.drainQueue(ErrSchedulerClosed)
		s.closeErr = nil
	})
	return s.closeErr
}

func (s *BackgroundScheduler) cleanupLocked(now time.Time) {
	for _, view := range s.retained.expiryViews(now) {
		for job := view.first(); job != nil; job = view.first() {
			if now.Sub(job.completedAt) < s.cfg.ResultTTL {
				break
			}
			s.forgetLocked(job)
		}
	}
	for s.retained.len() > s.cfg.MaxResults {
		s.forgetLocked(s.oldestRetainedLocked())
	}
}

func estimateCollectedBytes(c *aipapi.Collected) int {
	if c == nil {
		return 0
	}
	n := c.Text.Len() + c.Reasoning.Len()
	for id, b := range c.ToolArgs {
		n += len(id)
		if b != nil {
			n += b.Len()
		}
	}
	for id, name := range c.ToolNames {
		n += len(id) + len(name)
	}
	for _, warning := range c.Warnings {
		n += len(warning)
	}
	for _, part := range c.AssistantMedia {
		n += len(part.Content)
	}
	return n
}

var (
	_ auxiliary.BackgroundClient = (*BackgroundScheduler)(nil)
	_ auxiliary.BackgroundClient = boundBackgroundClient{}
	_ auxiliary.BackgroundPoller = (*BackgroundScheduler)(nil)
	_ auxiliary.BackgroundPoller = boundBackgroundClient{}
	_ ReceiptAwaiter             = (*BackgroundScheduler)(nil)
	_ ReceiptAwaiter             = boundBackgroundClient{}
)
