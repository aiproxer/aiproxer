package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/core/terminalwork"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/genpin"
	sdk "github.com/aiproxer/aiproxer/pkg/aipsdk/terminal"
	"golang.org/x/sync/errgroup"
)

const (
	defaultAmbiguousCapacity = 1024
	defaultAmbiguousOpLimit  = 5 * time.Second
	defaultAmbiguousRetryMin = 50 * time.Millisecond
	defaultAmbiguousRetryMax = 5 * time.Second
)

// AmbiguousAppendStore is the durable seam used by the process-owned reconciler.
type AmbiguousAppendStore interface {
	AppendIntentOutcome(context.Context, terminalwork.WorkRecord) (terminalwork.AppendIntentOutcome, error)
	LookupIntent(context.Context, string) (terminalwork.WorkRecord, bool, error)
	PromotePending(context.Context, terminalwork.PromotePendingCommand) error
}

// AmbiguousAppendReconcilerConfig configures the process-owned ambiguous-append worker.
type AmbiguousAppendReconcilerConfig struct {
	Capacity       int
	OperationLimit time.Duration
	RetryMin       time.Duration
	RetryMax       time.Duration
	Clock          func() time.Time
	// After waits for d unless ctx is canceled. Tests inject a barrier seam.
	After             func(ctx context.Context, d time.Duration) error
	Pins              *GenerationPinTracker
	ExecutablePending ExecutablePendingBinder
}

// AmbiguousAppendReconciler owns candidate runtime pins after an ambiguous append
// until durable state is definitive. Exactly one tracked worker processes a
// WorkID-keyed queue; no per-item goroutines. Memory stays bounded by
// 2*Capacity items: live callers stop at Capacity, and only a
// non-reserved caller whose context ends while the queue is full may
// enter the soft second half.
//
// Ownership contract for Take:
//   - Once Take receives an already-ambiguous append, cancellation alone never
//     releases the candidate pin and never drops the WorkID. A canceled or
//     deadline-exceeded non-reserved caller transfers ownership into the
//     queue's soft capacity (Take returns nil), or, when soft capacity is
//     also full, remains the owner in the capacity wait until room opens.
//     A caller already parked on capacity keeps ownership across Shutdown
//     until the drain admits it. The pin is released without transfer only
//     on validation errors, duplicate/conflict resolution against an
//     existing owner, or ErrNotRunning when no live worker can accept
//     ownership — each exactly once with an explicit error.
//   - Before a successful Take return, the caller owns the candidate pin.
//     Validation errors and ErrNotRunning release that pin exactly once.
//     Non-Try IntentService accepts append first and reach Take only on an
//     ambiguous outcome; Try accepts reserve capacity before appending and
//     never wait here. A live-context wait keeps backpressure; a canceled
//     wait transfers into soft capacity instead of parking forever.
//   - After a successful Take return, the reconciler owns the candidate pin
//     until adoption, conflict, terminal classification, or definitive insert.
//     Worker store operations use a private process context, not the request.
type AmbiguousAppendReconciler struct {
	store AmbiguousAppendStore

	capacity int
	opLimit  time.Duration
	retryMin time.Duration
	retryMax time.Duration
	clock    func() time.Time
	after    func(ctx context.Context, d time.Duration) error
	pins     *GenerationPinTracker

	mu   sync.Mutex
	exec ExecutablePendingBinder

	items     map[string]*ambiguousItem
	reserved  int
	waiting   int // Take callers parked on space; keeps a draining worker alive
	accepting bool
	started   bool
	stopping  bool // graceful drain requested; empty => stop worker
	wake      chan struct{}
	done      chan struct{}
	space     *sync.Cond // capacity waiters
}

type ambiguousItem struct {
	workID              string
	record              terminalwork.WorkRecord
	pin                 genpin.Pin
	persisted           bool
	published           bool
	attempt             int
	nextAt              time.Time
	executableResolved  []func()
	confirmedExecutable bool
}

// NewAmbiguousAppendReconciler constructs a reconciler. Start must be called
// before Take. Store and Pins are required.
func NewAmbiguousAppendReconciler(store AmbiguousAppendStore, cfg AmbiguousAppendReconcilerConfig) (*AmbiguousAppendReconciler, error) {
	if store == nil {
		return nil, fmt.Errorf("terminalwork: nil ambiguous append store")
	}
	if cfg.Pins == nil {
		return nil, fmt.Errorf("terminalwork: nil generation pin tracker")
	}
	capacity := cfg.Capacity
	if capacity <= 0 {
		capacity = defaultAmbiguousCapacity
	}
	opLimit := cfg.OperationLimit
	if opLimit <= 0 {
		opLimit = defaultAmbiguousOpLimit
	}
	retryMin := max(cfg.RetryMin, 0)
	if retryMin == 0 {
		// A zero minimum delay makes delay(attempt) zero forever, so a store
		// outage turns the single reconciler worker into a hot loop.
		retryMin = defaultAmbiguousRetryMin
	}
	retryMax := cfg.RetryMax
	if retryMax <= 0 {
		retryMax = defaultAmbiguousRetryMax
	}
	if retryMax < retryMin {
		retryMax = retryMin
	}
	clock := cfg.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	r := &AmbiguousAppendReconciler{
		store:     store,
		capacity:  capacity,
		opLimit:   opLimit,
		retryMin:  retryMin,
		retryMax:  retryMax,
		clock:     clock,
		after:     cfg.After,
		pins:      cfg.Pins,
		exec:      cfg.ExecutablePending,
		items:     make(map[string]*ambiguousItem),
		accepting: true,
		wake:      make(chan struct{}, 1),
	}
	r.space = sync.NewCond(&r.mu)
	return r, nil
}

// SetExecutablePending updates the optional executable pending binder.
func (r *AmbiguousAppendReconciler) SetExecutablePending(b ExecutablePendingBinder) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.exec = b
	r.mu.Unlock()
}

// Start owns exactly one worker goroutine until a successful empty Shutdown.
func (r *AmbiguousAppendReconciler) Start() error {
	if r == nil {
		return ErrNotRunning
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.started {
		return ErrAlreadyStarted
	}
	r.started = true
	r.stopping = false
	r.accepting = true
	r.done = make(chan struct{})
	go r.worker(r.done)
	return nil
}

// ErrAppendRecoveryFull means a bounded caller could not reserve recovery
// capacity and did not attempt the append.
var ErrAppendRecoveryFull = errors.New("terminalwork: append recovery queue full")

type appendSlotKey struct{}

type appendSlot struct {
	reconciler *AmbiguousAppendReconciler
	released   bool // guarded by reconciler.mu
}

// tryReserve admits a bounded caller before it can create an ambiguous write.
// Shutdown drains reserved slots as well as queued items.
func (r *AmbiguousAppendReconciler) tryReserve() (*appendSlot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.accepting {
		return nil, ErrNotRunning
	}
	if len(r.items)+r.reserved >= r.capacity {
		return nil, ErrAppendRecoveryFull
	}
	r.reserved++
	return &appendSlot{reconciler: r}, nil
}

func (s *appendSlot) release() {
	r := s.reconciler
	r.mu.Lock()
	defer r.mu.Unlock()
	s.releaseLocked()
}

func (s *appendSlot) releaseLocked() {
	if s.released {
		return
	}
	r := s.reconciler
	s.released = true
	r.reserved--
	r.space.Broadcast()
	r.signalWakeLocked()
}

// idleLocked reports no queued items, reservations, or parked Take
// waiters. Counting waiters keeps a draining worker alive until every
// caller parked on capacity has transferred ownership or exited, so
// Shutdown cannot stop the worker out from under a parked caller.
func (r *AmbiguousAppendReconciler) idleLocked() bool {
	return len(r.items) == 0 && r.reserved == 0 && r.waiting == 0
}

// Take transfers candidate ownership into the reconciler queue.
//
// Same-WorkID duplicate detection runs before the capacity wait and
// releases the loser only when an existing reconciler item already owns
// that WorkID. Conflict likewise releases the loser. A caller with a
// pre-append reservation can hand off during shutdown and never waits for
// queue capacity.
//
// A non-reserved caller that finds the queue full waits for capacity. If
// its context ends first, ownership transfers into soft capacity (up to
// 2*Capacity items total) instead of parking the caller goroutine, and
// Take returns nil. If soft capacity is also full, the caller keeps
// ownership and keeps waiting; dropping the pin would lose a possibly
// committed append. Callers parked on capacity keep ownership across
// Shutdown: the worker does not stop until every parked caller has
// transferred ownership or exited.
//
// On ErrNotRunning / validation errors the still-caller-owned pin is released
// exactly once. After success the reconciler owns the pin until a definitive
// outcome.
func (r *AmbiguousAppendReconciler) Take(ctx context.Context, amb AmbiguousAppend) error {
	if r == nil {
		if amb.Pin != nil {
			amb.Pin.Release()
		}
		return ErrNotRunning
	}
	workID := strings.TrimSpace(amb.WorkID)
	if workID == "" {
		workID = strings.TrimSpace(amb.Record.WorkID)
	}
	if workID == "" {
		if amb.Pin != nil {
			amb.Pin.Release()
		}
		return fmt.Errorf("%w: empty work id", sdk.ErrInvalid)
	}
	amb.WorkID = workID
	amb.Record.WorkID = workID

	var slot *appendSlot
	if ctx != nil {
		slot, _ = ctx.Value(appendSlotKey{}).(*appendSlot)
	}
	now := r.now()
	r.mu.Lock()
	overCapacity := false
	defer func() {
		r.mu.Unlock()
		if overCapacity {
			slog.Warn("terminalwork: ambiguous append handoff moved to soft capacity", "work_id", workID)
		}
	}()
	reserved := slot != nil && slot.reconciler == r && !slot.released
	// Callers admitted while accepting (or holding a reservation) keep
	// their ownership claim across a Shutdown broadcast; fresh callers
	// arriving after Shutdown begins do not (see canAccept in the loop).
	admitted := reserved || r.accepting
	canceled := func() bool { return ctx != nil && ctx.Err() != nil }
	makeItem := func() *ambiguousItem {
		item := &ambiguousItem{
			workID:    workID,
			record:    amb.Record,
			pin:       amb.Pin,
			persisted: amb.persisted,
			nextAt:    now,
		}
		if amb.executableResolved != nil {
			item.executableResolved = []func(){amb.executableResolved}
		}
		return item
	}
	// stopAfterFunc is registered lazily, only when this call is about to
	// park on the capacity condition with a live context. Registering it
	// unconditionally spawns a goroutine for every already-canceled
	// context: AfterFunc runs the callback immediately, and stop cannot
	// join an already-started callback.
	var stopAfterFunc func() bool
	defer func() {
		if stopAfterFunc != nil {
			stopAfterFunc()
		}
	}()
	parked := false
	defer func() {
		if parked {
			r.waiting--
			if r.stopping && r.idleLocked() {
				r.signalWakeLocked()
			}
		}
	}()

	for {
		if existing, ok := r.items[workID]; ok {
			same := terminalwork.SameIntentReplay(existing.record, amb.Record)
			if amb.Pin != nil {
				amb.Pin.Release()
			}
			if same {
				if amb.executableResolved != nil {
					existing.executableResolved = append(existing.executableResolved, amb.executableResolved)
				}
				return nil
			}
			return ErrIntentReplayConflict
		}
		inUse := len(r.items) + r.reserved
		// Soft capacity: a canceled non-reserved caller may take the
		// queue up to 2*r.capacity instead of parking forever.
		// inUse-r.capacity stays in range for inUse >= r.capacity.
		softRoom := canceled() && inUse >= r.capacity && inUse-r.capacity < r.capacity
		// A fresh caller arriving during graceful drain joins the drain
		// set only when canceled and work remains. The !idleLocked term
		// excludes the window where the worker has decided to exit but
		// not yet cleared started, so a handoff can never land in a dead
		// worker. Parking sets admitted, committing this caller to the
		// drain set.
		canAccept := admitted || (canceled() && r.started && r.stopping && !r.idleLocked())
		switch {
		case !canAccept:
			if amb.Pin != nil {
				amb.Pin.Release()
			}
			return ErrNotRunning
		case reserved || inUse < r.capacity || softRoom:
			overCapacity = !reserved && inUse >= r.capacity
			r.items[workID] = makeItem()
			if reserved {
				slot.releaseLocked()
			}
			r.signalWakeLocked()
			return nil
		}
		// Queue and soft capacity are full, or the caller context is
		// still live: this call remains the pin owner until a removal,
		// slot release, or Shutdown broadcasts space. The lazy
		// AfterFunc below also wakes the wait when ctx ends so the loop
		// can transfer into soft capacity.
		if !parked {
			parked = true
			admitted = true
			r.waiting++
		}
		if stopAfterFunc == nil && ctx != nil && ctx.Done() != nil && !canceled() {
			stopAfterFunc = context.AfterFunc(ctx, func() {
				r.mu.Lock()
				r.space.Broadcast()
				r.mu.Unlock()
			})
		}
		r.space.Wait()
	}
}

// Shutdown stops new handoffs and waits for the queue to drain.
// When the queue is empty, the worker stops and Shutdown succeeds.
// When items remain past ctx, returns ctx error without releasing pins or
// discarding items; the worker stays live and handoffs resume so a later
// recovery drain can complete.
func (r *AmbiguousAppendReconciler) Shutdown(ctx context.Context) error {
	if r == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	r.mu.Lock()
	if !r.started || r.done == nil {
		r.mu.Unlock()
		return nil
	}
	r.accepting = false
	r.stopping = true
	done := r.done
	r.signalWakeLocked()
	r.space.Broadcast()
	r.mu.Unlock()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		r.mu.Lock()
		if !r.idleLocked() {
			// Leave worker live with the ownership it already holds.
			r.stopping = false
			r.accepting = true
		}
		r.mu.Unlock()
		select {
		case <-done:
			return nil
		default:
			return ctx.Err()
		}
	}
}

// Pending reports unique WorkIDs awaiting reconciliation (tests/readiness).
func (r *AmbiguousAppendReconciler) Pending() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.items)
}

func (r *AmbiguousAppendReconciler) signalWakeLocked() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *AmbiguousAppendReconciler) worker(done chan struct{}) {
	defer func() {
		r.mu.Lock()
		r.started = false
		r.stopping = false
		r.done = nil
		r.mu.Unlock()
		close(done)
	}()
	for {
		item, wait, stop := r.nextWork(r.now())
		if stop {
			return
		}
		if item == nil {
			if wait > 0 {
				r.waitForRetry(wait)
			} else {
				<-r.wake
			}
			continue
		}
		remove := r.reconcileOnce(item)
		var retryAt time.Time
		if !remove {
			retryAt = r.now().Add(r.backoff(item.attempt + 1))
		}
		r.mu.Lock()
		cur, ok := r.items[item.workID]
		if !ok || cur != item {
			r.mu.Unlock()
			continue
		}
		if remove {
			r.removeLocked(item.workID, item, false)
		} else {
			item.attempt++
			item.nextAt = retryAt
		}
		stoppingEmpty := r.stopping && r.idleLocked()
		r.mu.Unlock()
		if remove && item.confirmedExecutable {
			for _, resolved := range item.executableResolved {
				err := safety.Call(safety.BoundaryWorker, "terminal_intent_executable_resolved", func() error {
					resolved()
					return nil
				})
				if pe, ok := err.(*safety.PanicError); ok {
					safety.LogPanic(context.Background(), slog.Default(), "terminal intent executable resolution callback panicked", pe)
				}
			}
		}
		if stoppingEmpty {
			return
		}
	}
}

func (r *AmbiguousAppendReconciler) waitForRetry(delay time.Duration) {
	if r.after != nil {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan struct{})
		var waiter errgroup.Group
		waiter.Go(func() error {
			return safety.Call(safety.BoundaryWorker, "terminal_intent_retry_wait", func() error {
				defer close(done)
				return r.after(ctx, delay)
			})
		})
		select {
		case <-done:
		case <-r.wake:
			cancel()
		}
		err := waiter.Wait()
		if pe, ok := err.(*safety.PanicError); ok {
			safety.LogPanic(ctx, slog.Default(), "terminal intent retry wait panicked", pe)
		} else if err != nil && ctx.Err() == nil {
			_ = safety.Call(safety.BoundaryWorker, "terminal_intent_retry_wait_log", func() error {
				slog.WarnContext(ctx, "terminal intent retry wait failed")
				return nil
			})
		}
		if err == nil || ctx.Err() != nil {
			return
		}
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-r.wake:
	}
}

func (r *AmbiguousAppendReconciler) nextWork(now time.Time) (item *ambiguousItem, wait time.Duration, stop bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopping && r.idleLocked() {
		return nil, 0, true
	}
	if len(r.items) == 0 {
		return nil, 0, false
	}
	var earliest *ambiguousItem
	var earliestAt time.Time
	for _, it := range r.items {
		if !it.nextAt.After(now) {
			return it, 0, false
		}
		if earliest == nil || it.nextAt.Before(earliestAt) {
			earliest = it
			earliestAt = it.nextAt
		}
	}
	if earliest == nil {
		return nil, 0, false
	}
	return nil, earliestAt.Sub(now), false
}

func (r *AmbiguousAppendReconciler) now() time.Time {
	now, err := safety.CallValue(safety.BoundaryWorker, "terminal_intent_clock", func() (time.Time, error) {
		return r.clock().UTC(), nil
	})
	if pe, ok := err.(*safety.PanicError); ok {
		safety.LogPanic(context.Background(), slog.Default(), "terminal intent clock panicked", pe)
		return time.Now().UTC()
	}
	return now
}

func (r *AmbiguousAppendReconciler) lookup(ctx context.Context, workID string) (terminalwork.WorkRecord, bool, error) {
	record, found, err := lookupIntent(ctx, r.store, workID)
	if pe, ok := err.(*safety.PanicError); ok {
		safety.LogPanic(ctx, slog.Default(), "terminal intent lookup panicked", pe)
	}
	return record, found, err
}

func (r *AmbiguousAppendReconciler) backoff(attempt int) time.Duration {
	sched := terminalwork.RetrySchedule{
		Initial:    r.retryMin,
		Multiplier: 2,
		Max:        r.retryMax,
	}
	return sched.Delay(attempt)
}

func (r *AmbiguousAppendReconciler) removeLocked(workID string, item *ambiguousItem, releasePin bool) {
	cur, ok := r.items[workID]
	if !ok || (item != nil && cur != item) {
		return
	}
	if releasePin && cur.pin != nil {
		pin := cur.pin
		cur.pin = nil
		func() {
			defer func() { _ = recover() }()
			pin.Release()
		}()
	}
	delete(r.items, workID)
	r.space.Broadcast()
	r.signalWakeLocked()
}

func (r *AmbiguousAppendReconciler) reconcileOnce(item *ambiguousItem) bool {
	if item == nil {
		return true
	}
	token := r.pins.BeginAdoption(item.workID)
	defer token.End()

	opCtx, cancel := context.WithTimeout(context.Background(), r.opLimit)
	defer cancel()

	if item.published {
		return r.classifyAfterPromote(opCtx, item, token)
	}
	if item.persisted {
		return r.classifyLookup(opCtx, item, token)
	}

	outcome, err := appendIntentOutcome(opCtx, r.store, item.record)
	if err == nil && outcome.Inserted {
		return r.adoptAndPromote(opCtx, item, token)
	}
	// Replay or uncertain append: only an exact lookup can resolve ownership.
	return r.classifyLookup(opCtx, item, token)
}

func (r *AmbiguousAppendReconciler) classifyLookup(ctx context.Context, item *ambiguousItem, token *AdoptionToken) bool {
	existing, found, lerr := r.lookup(ctx, item.workID)
	if lerr != nil || !found {
		return false
	}
	if !terminalwork.SameIntentReplay(existing, item.record) {
		r.releaseCandidate(item)
		return true
	}
	if existing.State.IsTerminal() {
		token.observeTerminal()
		item.confirmedExecutable = true
		r.releaseCandidate(item)
		return true
	}
	return r.adoptAndPromote(ctx, item, token)
}

func (r *AmbiguousAppendReconciler) adoptAndPromote(ctx context.Context, item *ambiguousItem, token *AdoptionToken) bool {
	r.mu.Lock()
	exec := r.exec
	pin := item.pin
	r.mu.Unlock()

	published, err := token.publishBound(pin, func() (func(), bool) {
		if exec == nil {
			return nil, false
		}
		return exec.Bind(item.workID, item.record.Versions)
	})
	if err != nil {
		if pe, ok := err.(*safety.PanicError); ok {
			safety.LogPanic(ctx, slog.Default(), "terminal intent binding panicked", pe)
		}
		return false
	}
	r.mu.Lock()
	item.pin = nil
	r.mu.Unlock()
	if published {
		item.published = true
		return r.classifyAfterPromote(ctx, item, token)
	}
	// A duplicate can reuse the existing owner, but must still confirm that
	// the durable row is ready for processing.
	if r.pins.OwnershipSafe(item.workID) {
		item.published = true
		return r.classifyAfterPromote(ctx, item, token)
	}
	// Eligible but nothing to hold (no runtime pin / no executable gen): still
	// promote so processor-visible Intent rows progress (legacy path).
	if pin == nil {
		r.mu.Lock()
		item.published = true
		r.mu.Unlock()
		return r.classifyAfterPromote(ctx, item, token)
	}
	return false
}

func (r *AmbiguousAppendReconciler) classifyAfterPromote(ctx context.Context, item *ambiguousItem, token *AdoptionToken) bool {
	cmd := terminalwork.PromotePendingCommand{
		WorkID: item.workID,
		Now:    r.now(),
	}
	err := safety.Call(safety.BoundaryWorker, "terminal_intent_promote", func() error {
		return r.store.PromotePending(ctx, cmd)
	})
	if err == nil {
		// Row is processor-visible; tracker owns combined resources.
		item.confirmedExecutable = confirmsExecutable(token.executableOwnership())
		return true
	}
	if pe, ok := err.(*safety.PanicError); ok {
		safety.LogPanic(ctx, slog.Default(), "terminal intent promotion panicked", pe)
	}
	existing, found, lerr := r.lookup(ctx, item.workID)
	if lerr != nil || !found {
		return false
	}
	if !terminalwork.SameIntentReplay(existing, item.record) {
		return true
	}
	if existing.State.IsTerminal() {
		token.observeTerminal()
		item.confirmedExecutable = true
		return true
	}
	if isProcessorVisible(existing.State) {
		item.confirmedExecutable = confirmsExecutable(token.executableOwnership())
		return true
	}
	// Still Intent (or unknown nonterminal): retain tracker ownership and retry.
	return false
}

func confirmsExecutable(ownership IntentOwnership) bool {
	return ownership == IntentPending || ownership == IntentTerminal
}

func (r *AmbiguousAppendReconciler) releaseCandidate(item *ambiguousItem) {
	if item == nil || item.pin == nil {
		return
	}
	pin := item.pin
	item.pin = nil
	func() {
		defer func() { _ = recover() }()
		pin.Release()
	}()
}

func isProcessorVisible(state sdk.WorkState) bool {
	return state == sdk.WorkStatePending ||
		state == sdk.WorkStateClaimed ||
		state == sdk.WorkStateRetry
}
