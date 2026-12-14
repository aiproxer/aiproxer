package decodeqos

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

var (
	// ErrOverweight is returned when weight exceeds the limiter's max inflight byte budget.
	ErrOverweight = errors.New("decodeqos: weight exceeds inflight byte budget")
	// ErrInvalidWeight is returned when weight is negative.
	ErrInvalidWeight = errors.New("decodeqos: negative weight")
	// ErrQueueFull is returned when the bounded decode queue already holds the
	// maximum number of waiters. It maps to 429 with Retry-After.
	ErrQueueFull = errors.New("decodeqos: decode queue full")
	// ErrWaitTimeout is returned when a queued request waits past the decode
	// wait deadline without acquiring a slot. It maps to 429 with Retry-After.
	ErrWaitTimeout = errors.New("decodeqos: decode wait deadline exceeded")
	// ErrSaturated is returned when a slot was granted but the byte budget
	// cannot admit the request weight (fail-fast, no byte queueing). It maps
	// to 429 with Retry-After.
	ErrSaturated = errors.New("decodeqos: decode byte budget saturated")
)

// Defaults for the bounded decode queue when the composition root does not
// supply explicit queue settings. The standard distribution always passes the
// operator-configured server limits (see internal/core/config).
const (
	DefaultMaxWaiters = 10000
	DefaultMaxWait    = 2 * time.Second
)

// rejectLogInterval bounds decode-admission reject warning logs: at most one
// line per interval per limiter, however hostile the arrival pattern.
const rejectLogInterval = 30 * time.Second

// Admission bounds concurrent frontend protocol decode/materialization work and
// weighted in-flight decode bytes while decode is active.
type Admission interface {
	TryAcquire(ctx context.Context, weight int64) (release func(), ok bool, err error)
	Acquire(ctx context.Context, weight int64) (release func(), err error)
}

// Option configures a Limiter at construction.
type Option func(*Limiter)

// WithQueue enables the bounded decode queue: at most maxWaiters requests may
// wait for an active slot, each for at most maxWait (a non-positive maxWait
// waits until ctx cancellation). Without this option the limiter is strict:
// a contended Acquire fails fast with ErrQueueFull.
func WithQueue(maxWaiters int, maxWait time.Duration) Option {
	return func(l *Limiter) {
		if maxWaiters < 0 {
			maxWaiters = 0
		}
		l.maxWaiters = maxWaiters
		l.maxWait = maxWait
	}
}

// WithLogger installs the rate-limited reject warning logger. Nil keeps the
// limiter silent.
func WithLogger(logger *slog.Logger) Option {
	return func(l *Limiter) {
		l.logger = logger
	}
}

// Stats is a bounded-cardinality snapshot of limiter queue counters.
//
// QueuedAcquires counts admissions that claimed a queue position (including
// waits later canceled or timed out), not completed queued admissions.
// TotalWaitNanos accumulates time spent in the queue on every wait exit:
// grant, wait deadline, and context cancellation.
type Stats struct {
	Inflight           int64
	Waiters            int64
	QueuedAcquires     int64
	QueueFullRejects   int64
	WaitTimeoutRejects int64
	SaturatedRejects   int64
	CanceledWaits      int64
	TotalWaitNanos     int64
}

// releaseToken is the pooled release state for one admission. The release
// func captures the token's issuance generation; state packs
// generation<<1|released, so only the current generation's first call
// releases. A stale func retained from a completed admission no-ops after
// the token is reissued (generation mismatch), and repeat calls by the
// current owner no-op (released bit set). Callers remain contractually
// exactly-once; the generation guard makes a violated contract harmless
// instead of freeing a successor's admission.
type releaseToken struct {
	l      *Limiter
	weight int64
	count  int
	state  atomic.Uint64
	fn     func()
}

func (t *releaseToken) releaseGen(gen uint64) {
	want := gen << 1
	if t.state.CompareAndSwap(want, want|1) {
		t.l.doRelease(t.weight, t.count)
		t.l.tokens.Put(t)
	}
}

// Limiter bounds concurrent decode work and its shared in-flight byte budget.
//
// Active decode width is a buffered-channel semaphore: holders send one
// token, release receives exactly one token, waking the FIFO head waiter
// (single-wake, no broadcast storm). Requests beyond the active width wait
// in a bounded queue (see WithQueue) before any body bytes are retained by
// pipeline callers, so queued requests hold no decode-byte budget.
type Limiter struct {
	maxConcurrent    int
	maxInflightBytes int64
	maxWaiters       int
	maxWait          time.Duration
	logger           *slog.Logger

	sem    chan struct{}
	tokens sync.Pool

	mu            sync.Mutex
	inflightCount int
	inflightBytes int64

	waiters            atomic.Int64
	queuedAcquires     atomic.Int64
	queueFullRejects   atomic.Int64
	waitTimeoutRejects atomic.Int64
	saturatedRejects   atomic.Int64
	canceledWaits      atomic.Int64
	totalWaitNanos     atomic.Int64
	lastRejectLogNanos atomic.Int64
}

// New returns nil when maxConcurrent <= 0 or maxInflightBytes <= 0 so callers can keep
// zero-value behavior unlimited. Standard distribution wiring always passes positive finite values.
// Without WithQueue the limiter is strict (fail-fast admission, no waiting).
func New(maxConcurrent int, maxInflightBytes int64, opts ...Option) *Limiter {
	if maxConcurrent <= 0 || maxInflightBytes <= 0 {
		return nil
	}
	l := &Limiter{
		maxConcurrent:    maxConcurrent,
		maxInflightBytes: maxInflightBytes,
		sem:              make(chan struct{}, maxConcurrent),
	}
	l.tokens.New = func() any {
		return &releaseToken{l: l}
	}
	for _, opt := range opts {
		if opt != nil {
			opt(l)
		}
	}
	return l
}

// MaxConcurrent returns the active decode width (0 for a nil limiter).
func (l *Limiter) MaxConcurrent() int {
	if l == nil {
		return 0
	}
	return l.maxConcurrent
}

// MaxWaiters returns the bounded decode-queue capacity (0 = strict fail-fast).
func (l *Limiter) MaxWaiters() int {
	if l == nil {
		return 0
	}
	return l.maxWaiters
}

// MaxWait returns the per-request decode-queue wait deadline.
func (l *Limiter) MaxWait() time.Duration {
	if l == nil {
		return 0
	}
	return l.maxWait
}

// Stats returns a snapshot of the limiter counters. Safe on a nil limiter.
func (l *Limiter) Stats() Stats {
	if l == nil {
		return Stats{}
	}
	l.mu.Lock()
	inflight := l.inflightCount
	l.mu.Unlock()
	return Stats{
		Inflight:           int64(inflight),
		Waiters:            l.waiters.Load(),
		QueuedAcquires:     l.queuedAcquires.Load(),
		QueueFullRejects:   l.queueFullRejects.Load(),
		WaitTimeoutRejects: l.waitTimeoutRejects.Load(),
		SaturatedRejects:   l.saturatedRejects.Load(),
		CanceledWaits:      l.canceledWaits.Load(),
		TotalWaitNanos:     l.totalWaitNanos.Load(),
	}
}

// TryAcquire attempts to reserve decode capacity without waiting behind saturated work.
func (l *Limiter) TryAcquire(ctx context.Context, weight int64) (func(), bool, error) {
	if l == nil {
		return func() {}, true, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if weight < 0 {
		return nil, false, ErrInvalidWeight
	}
	if weight > l.maxInflightBytes {
		return nil, false, ErrOverweight
	}

	// Queued waiters hold FIFO priority: a fail-fast attempt does not barge
	// ahead of them.
	if l.waiters.Load() > 0 {
		return nil, false, nil
	}
	select {
	case l.sem <- struct{}{}:
	default:
		return nil, false, nil
	}

	l.mu.Lock()
	if err := ctx.Err(); err != nil {
		l.mu.Unlock()
		<-l.sem
		return nil, false, err
	}
	if weight > 0 && l.inflightBytes > l.maxInflightBytes-weight {
		l.mu.Unlock()
		<-l.sem
		return nil, false, nil
	}
	l.inflightCount++
	l.inflightBytes += weight
	l.mu.Unlock()
	return l.token(weight, 1).fn, true, nil
}

// Acquire waits for an active decode slot — bounded by the configured queue
// (max waiters, max wait) and ctx — then charges weight against the byte
// budget fail-fast. Errors: ErrQueueFull / ErrWaitTimeout / ErrSaturated
// (all map to 429 + Retry-After via Decide), ErrOverweight /
// ErrInvalidWeight, or the ctx error (maps to 503).
func (l *Limiter) Acquire(ctx context.Context, weight int64) (func(), error) {
	if l == nil {
		return func() {}, nil
	}
	if weight < 0 {
		return nil, ErrInvalidWeight
	}
	if weight > l.maxInflightBytes {
		return nil, ErrOverweight
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	tok, err := l.waitSlot(ctx)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		tok.fn()
		return nil, err
	}
	if weight > 0 {
		l.mu.Lock()
		if l.inflightBytes > l.maxInflightBytes-weight {
			l.mu.Unlock()
			tok.fn()
			l.RecordSaturatedReject()
			return nil, ErrSaturated
		}
		l.inflightBytes += weight
		l.mu.Unlock()
		tok.weight = weight
	}
	return tok.fn, nil
}

// waitSlot acquires one count slot, waiting in the bounded FIFO queue when
// the active width is saturated. The returned token carries only the count
// charge (weight 0); Acquire layers the byte charge onto it before return.
func (l *Limiter) waitSlot(ctx context.Context) (*releaseToken, error) {
	if l.waiters.Load() == 0 {
		select {
		case l.sem <- struct{}{}:
			l.mu.Lock()
			l.inflightCount++
			l.mu.Unlock()
			return l.token(0, 1), nil
		default:
		}
	}

	if !l.claimWaiter() {
		l.queueFullRejects.Add(1)
		l.logReject("queue_full")
		return nil, ErrQueueFull
	}
	l.queuedAcquires.Add(1)
	start := time.Now()
	var timer *time.Timer
	var timeout <-chan time.Time
	if l.maxWait > 0 {
		timer = time.NewTimer(l.maxWait)
		timeout = timer.C
		defer timer.Stop()
	}

	select {
	case l.sem <- struct{}{}:
		l.waiters.Add(-1)
		l.totalWaitNanos.Add(time.Since(start).Nanoseconds())
		l.mu.Lock()
		l.inflightCount++
		l.mu.Unlock()
		return l.token(0, 1), nil
	case <-ctx.Done():
		l.waiters.Add(-1)
		l.canceledWaits.Add(1)
		l.totalWaitNanos.Add(time.Since(start).Nanoseconds())
		return nil, ctx.Err()
	case <-timeout:
		l.waiters.Add(-1)
		l.waitTimeoutRejects.Add(1)
		l.totalWaitNanos.Add(time.Since(start).Nanoseconds())
		l.logReject("wait_timeout")
		return nil, ErrWaitTimeout
	}
}

// claimWaiter atomically takes one queue position iff capacity remains.
func (l *Limiter) claimWaiter() bool {
	for {
		w := l.waiters.Load()
		if w >= int64(l.maxWaiters) {
			return false
		}
		if l.waiters.CompareAndSwap(w, w+1) {
			return true
		}
	}
}

func (l *Limiter) logReject(reason string) {
	logger := l.logger
	if logger == nil {
		return
	}
	now := time.Now()
	last := l.lastRejectLogNanos.Load()
	if last != 0 && now.Sub(time.Unix(0, last)) < rejectLogInterval {
		return
	}
	if !l.lastRejectLogNanos.CompareAndSwap(last, now.UnixNano()) {
		return
	}
	logger.WarnContext(context.Background(), "decode admission queue reject",
		slog.String("reason", reason),
		slog.Int64("waiters", l.waiters.Load()),
		slog.Int("max_waiters", l.maxWaiters),
		slog.Int("max_concurrent_decodes", l.maxConcurrent),
	)
}

func (l *Limiter) token(weight int64, count int) *releaseToken {
	t, ok := l.tokens.Get().(*releaseToken)
	if !ok {
		t = &releaseToken{l: l}
	}
	t.weight = weight
	t.count = count
	gen := t.state.Load()>>1 + 1
	t.state.Store(gen << 1)
	t.fn = func() { t.releaseGen(gen) }
	return t
}

// RecordSaturatedReject counts one byte-budget saturation reject and emits
// the rate-limited reject warning. Pipeline callers invoke it once per
// rejected request at the point a failed retain (ok=false, err=nil) becomes
// a 429, so retries inside a single request are counted once. Nil-safe.
func (l *Limiter) RecordSaturatedReject() {
	if l == nil {
		return
	}
	l.saturatedRejects.Add(1)
	l.logReject("saturated")
}

func (l *Limiter) doRelease(weight int64, count int) {
	l.mu.Lock()
	l.inflightCount -= count
	l.inflightBytes -= weight
	l.mu.Unlock()
	if count > 0 {
		// Receive one semaphore token: wakes the FIFO head waiter only.
		<-l.sem
	}
}

// ByteLimit is the shared capacity for decode and retained backing.
func (l *Limiter) ByteLimit() int64 { return l.maxInflightBytes }

// TryRetain reserves backing storage without consuming a decode count.
func (l *Limiter) TryRetain(ctx context.Context, weight int64) (func(), bool, error) {
	_, release, ok, err := l.TryRetainUpTo(ctx, weight, weight)
	return release, ok, err
}

// TryRetainUpTo reserves available backing capacity up to preferred when at least minimum fits.
func (l *Limiter) TryRetainUpTo(ctx context.Context, minimum, preferred int64) (int64, func(), bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, nil, false, err
	}
	if minimum < 0 {
		return 0, nil, false, ErrInvalidWeight
	}
	if minimum > l.maxInflightBytes {
		return 0, nil, false, ErrOverweight
	}
	available := l.maxInflightBytes - l.inflightBytes
	if available < minimum {
		return 0, nil, false, nil
	}
	weight := min(max(minimum, preferred), available)
	l.inflightBytes += weight
	return weight, l.token(weight, 0).fn, true, nil
}
