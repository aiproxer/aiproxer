// Package leglifecycle owns A-leg scoped cancellation and B-leg teardown policy.
package leglifecycle

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"golang.org/x/sync/errgroup"
)

var (
	ErrALegCanceled       = errors.New("leglifecycle: a-leg canceled")
	ErrTurnInactive       = errors.New("leglifecycle: turn inactive")
	ErrOperatorTerminated = fmt.Errorf("call terminated by operator: %w", ErrALegCanceled)
)

// ErrCleanupAbandoned reports that a bounded cancel-and-close gave up waiting
// for Cancel or Close. The close was still started and owns the transport until
// it returns; callers that must not fail a served request on a stuck loser can
// treat this sentinel as an explicit, logged degradation.
var ErrCleanupAbandoned = errors.New("leglifecycle: cleanup abandoned")

// cleanupAbandonGrace is the short bounded allowance for Close to return after
// Cancel's budget expired (and for Cancel to report after Close starts). It is
// deliberately much shorter than DefaultCancelTimeout: both operations are
// required to be prompt, and the grace only covers scheduling and a close that
// is already unblocking a cooperative cancel.
const cleanupAbandonGrace = 250 * time.Millisecond

// maxReservedCancels bounds cancel tombstones installed for unknown A-leg
// ids. A tombstone closes the cancel-before-start race for its id, but ids
// that are never started would otherwise accumulate for the process
// lifetime. Eviction drops the oldest reservation; a start racing past the
// bound simply proceeds uncanceled.
const maxReservedCancels = 1024

type CancelKind = aipapi.CancelKind

const (
	CancelExplicit    = aipapi.CancelExplicit
	CancelClientGone  = aipapi.CancelClientGone
	CancelContextDone = aipapi.CancelContextDone
	CancelRaceLoser   = aipapi.CancelRaceLoser
)

type CancelCause = aipapi.CancelCause

type CancelMode = aipapi.CancelMode

const (
	CancelModeNone      = aipapi.CancelModeNone
	CancelModeProvider  = aipapi.CancelModeProvider
	CancelModeTransport = aipapi.CancelModeTransport
	CancelModeCloseOnly = aipapi.CancelModeCloseOnly
)

type CancelResult = aipapi.CancelResult

type BLegAttempt = aipapi.ManagedEventStream

type BLegHandle struct {
	ID      string
	Attempt BLegAttempt
}

type LaunchCommitResult struct {
	Canceled bool
	Cause    CancelCause
}

type launchEntry struct {
	cancel           context.CancelFunc
	facts            liveAttemptFacts
	withdrawn        bool
	withdrawnBridged bool
	finishing        bool
	wakes            map[*bLegWake]struct{}
}

type registeredBLeg struct {
	attempt BLegAttempt
	facts   liveAttemptFacts
	bridged bool
	entry   *launchEntry
}

type LaunchPermit struct {
	aLeg    *ALeg
	bLegID  string
	entry   *launchEntry
	cancel  context.CancelFunc
	settled atomic.Bool
}

func (p *LaunchPermit) Commit(handle BLegAttempt) (LaunchCommitResult, error) {
	if p == nil || p.aLeg == nil {
		return LaunchCommitResult{}, nil
	}
	settled := p.settled.Swap(true)
	a := p.aLeg
	// Publication shares the coordinator mutex with qualified acceptance
	// (TerminateBLegQualified holds c.mu across resolution, predicate, and
	// withdrawal), so a concurrent acceptance either fully precedes or fully
	// follows this publication: the target cannot become ambiguous in the
	// gap. Fixed order is c.mu then a.mu (as in snapshotLocked); End
	// releases a.mu before taking c.mu, so this cannot invert. cancelLaunch
	// only closes a context and never reenters the coordinator.
	if c := a.coordinator; c != nil {
		c.mu.Lock()
		defer c.mu.Unlock()
	}
	a.mu.Lock()
	if p.entry.withdrawn {
		a.mu.Unlock()
		p.cancelLaunch()
		return LaunchCommitResult{Canceled: true, Cause: OperatorCancelCause()}, ErrBLegWithdrawn
	}
	if a.canceled || a.observationTerminated() {
		cause := a.cause
		if a.observationTerminated() {
			cause = OperatorCancelCause()
		}
		a.mu.Unlock()
		p.cancelLaunch()
		return LaunchCommitResult{Canceled: true, Cause: cause}, nil
	}
	if !p.currentLocked(settled) {
		a.mu.Unlock()
		p.cancelLaunch()
		return LaunchCommitResult{Canceled: true, Cause: CancelCause{Kind: CancelContextDone}}, ErrBLegInactive
	}
	if settled {
		a.mu.Unlock()
		return LaunchCommitResult{}, nil
	}
	delete(a.launches, p.bLegID)
	if handle != nil {
		if a.blegs == nil {
			a.blegs = make(map[string]registeredBLeg)
		}
		a.blegs[p.bLegID] = registeredBLeg{attempt: handle, facts: p.entry.facts, entry: p.entry}
		p.entry.facts.owner.rememberCandidateLocked(p.bLegID, p.entry.facts.target, "opened")
	}
	a.mu.Unlock()
	return LaunchCommitResult{}, nil
}

func (p *LaunchPermit) Abort() {
	if p == nil || p.aLeg == nil {
		return
	}
	if p.settled.Swap(true) {
		return
	}
	a := p.aLeg
	a.mu.Lock()
	if cur, ok := a.launches[p.bLegID]; ok && cur == p.entry {
		delete(a.launches, p.bLegID)
	}
	a.mu.Unlock()
	p.cancelLaunch()
}

func (p *LaunchPermit) cancelLaunch() {
	if p.cancel != nil {
		p.cancel()
	}
}

func (p *LaunchPermit) currentLocked(committed bool) bool {
	if committed {
		return p.aLeg.blegs[p.bLegID].entry == p.entry
	}
	return p.aLeg.launches[p.bLegID] == p.entry
}

type CloseOnlyAttempt struct {
	Closer interface{ Close() error }
}

func (a CloseOnlyAttempt) Cancel(context.Context, CancelCause) CancelResult {
	return CancelResult{Mode: CancelModeCloseOnly}
}

func (a CloseOnlyAttempt) Close() error {
	if a.Closer == nil {
		return nil
	}
	return a.Closer.Close()
}

type CoordinatorConfig struct {
	CancelTimeout time.Duration
	Now           func() time.Time
}

// DefaultCancelTimeout bounds B-leg Cancel when CoordinatorConfig.CancelTimeout is unset.
const DefaultCancelTimeout = 2 * time.Second

type Coordinator struct {
	mu                     sync.Mutex
	cfg                    CoordinatorConfig
	alegs                  map[string]*ALeg
	turns                  map[string]map[*ALeg]struct{}
	activeTurns            ActiveTurns
	live                   map[*LiveObservation]struct{}
	observationSequence    uint64
	visibilityID           string
	recent                 []ObservationValue
	historyOmittedUntil    time.Time
	sessionBlocks          map[SessionBlockKey]SessionBlock
	automaticSessionBlocks map[SessionBlockKey]time.Time
	effectiveSessionBlocks map[SessionBlockKey]SessionBlock
	sessionRevision        int64
	sessionOperations      map[SessionBlockKey]*sessionReservation
	lastSessionRefusal     time.Time
	reservedCancels        int
	reservedCancelOrder    []string
}

func NewCoordinator(cfg CoordinatorConfig) *Coordinator {
	return &Coordinator{cfg: cfg, alegs: map[string]*ALeg{}, visibilityID: rand.Text()}
}

func (c *Coordinator) ActiveTurns() *ActiveTurns {
	return &c.activeTurns
}

func (c *Coordinator) ensureALegsLocked() {
	if c != nil && c.alegs == nil {
		c.alegs = map[string]*ALeg{}
	}
}

func (c *Coordinator) StartALeg(id string) *ALeg {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.startALegLocked(id)
}

func (c *Coordinator) startALegLocked(id string) *ALeg {
	c.ensureALegsLocked()
	if a := c.alegs[id]; a != nil {
		c.consumeReservedCancelLocked(a)
		return a
	}
	a := c.newALeg(id)
	c.alegs[id] = a
	return a
}

// StartTurnALeg gives an interactive turn its own launch and B-leg lifetime
// while retaining its lineage for explicit lineage-wide cancellation.
func (c *Coordinator) StartTurnALeg(id string) *ALeg {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.startTurnALegLocked(id)
}

// StartObservedALeg admits one observed execution: under a single coordinator
// lock it checks operator session blocks, starts the ordinary or turn scope and
// registers the observation, so a block published first refuses this work and
// a registration first is visible to the withdrawal. Nil means blocked.
func (c *Coordinator) StartObservedALeg(id string, turn bool, facts LiveFacts) *ALeg {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sessionBlockedForLocked(id, facts.principalScope(), c.sessionClock()) {
		return nil
	}
	var a *ALeg
	if turn {
		a = c.startTurnALegLocked(id)
	} else {
		a = c.startALegLocked(id)
	}
	return &ALeg{aLegLifecycle: a.aLegLifecycle, observation: c.observeLiveCallLocked(id, a, facts)}
}

func (c *Coordinator) startTurnALegLocked(id string) *ALeg {
	if reserved := c.alegs[id]; reserved != nil && reserved.reservedCancel {
		c.consumeReservedCancelLocked(reserved)
		return reserved
	}
	a := c.newALeg(id)
	a.turnScoped = true
	if c.turns == nil {
		c.turns = make(map[string]map[*ALeg]struct{})
	}
	if c.turns[id] == nil {
		c.turns[id] = make(map[*ALeg]struct{})
	}
	c.turns[id][a] = struct{}{}
	return a
}

func (c *Coordinator) CancelALeg(ctx context.Context, id string, cause CancelCause) error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	c.ensureALegsLocked()
	a := c.alegs[id]
	turns := make([]*ALeg, 0, len(c.turns[id]))
	for turn := range c.turns[id] {
		turns = append(turns, turn)
	}
	if a == nil && len(turns) == 0 {
		if cause.Kind == "" {
			cause.Kind = CancelContextDone
		}
		a = c.newALeg(id)
		a.reservedCancel = true
		a.canceled = true
		a.cause = cause
		a.cancelDone = make(chan struct{})
		close(a.cancelDone)
		c.alegs[id] = a
		c.reservedCancels++
		c.reservedCancelOrder = append(c.reservedCancelOrder, id)
		c.evictReservedCancelsLocked()
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()
	err := a.Cancel(ctx, cause)
	for _, turn := range turns {
		if turnErr := turn.CancelActiveTurn(ctx, cause); !errors.Is(turnErr, ErrTurnInactive) {
			err = errors.Join(err, turnErr)
		}
	}
	return err
}

func (c *Coordinator) EndALeg(id string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if a := c.alegs[id]; a != nil && a.reservedCancel && !a.reserveConsumed {
		c.reservedCancels--
	}
	delete(c.alegs, id)
	c.mu.Unlock()
}

// consumeReservedCancelLocked marks a tombstone as started, so it no longer
// counts against the reservation bound. Caller holds c.mu.
func (c *Coordinator) consumeReservedCancelLocked(a *ALeg) {
	if a != nil && a.reservedCancel && !a.reserveConsumed {
		a.reserveConsumed = true
		c.reservedCancels--
	}
}

// evictReservedCancelsLocked drops oldest unconsumed tombstones until the
// reservation count is within the bound. Caller holds c.mu.
func (c *Coordinator) evictReservedCancelsLocked() {
	for c.reservedCancels > maxReservedCancels && len(c.reservedCancelOrder) > 0 {
		id := c.reservedCancelOrder[0]
		c.reservedCancelOrder = c.reservedCancelOrder[1:]
		if len(c.reservedCancelOrder) == 0 {
			c.reservedCancelOrder = nil
		}
		a := c.alegs[id]
		if a == nil || !a.reservedCancel || a.reserveConsumed {
			continue
		}
		delete(c.alegs, id)
		c.reservedCancels--
		if a.operatorCancel != nil {
			a.operatorCancel()
		}
	}
}

// endALegScope removes the ordinary ID mapping only while this scope still owns
// it. A late End from an execution replaced under the same A-leg ID must not
// erase its successor, nor a cancellation reservation installed by CancelALeg
// for a start that raced the drain: both would strand the live scope's B-legs
// outside cancellation authority.
func (c *Coordinator) endALegScope(a *ALeg) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.alegs[a.id] == a {
		if a.reservedCancel && !a.reserveConsumed {
			c.reservedCancels--
		}
		delete(c.alegs, a.id)
	}
}

func (c *Coordinator) newALeg(id string) *ALeg {
	operatorContext, operatorCancel := context.WithCancel(context.Background())
	return &ALeg{aLegLifecycle: &aLegLifecycle{id: id, coordinator: c, launches: map[string]*launchEntry{}, blegs: map[string]registeredBLeg{}, operatorContext: operatorContext, operatorCancel: operatorCancel}}
}

type ALeg struct {
	*aLegLifecycle
	observation *LiveObservation
}

// aLegLifecycle is the existing cancellation authority, shared by observation
// handles that belong to the same ordinary A-leg.
type aLegLifecycle struct {
	id              string
	coordinator     *Coordinator
	turnScoped      bool
	reservedCancel  bool
	reserveConsumed bool

	// operatorContext is immutable after construction and is canceled only by
	// operator termination, never by ordinary client cancellation.
	operatorContext context.Context
	operatorCancel  context.CancelFunc

	mu         sync.Mutex
	canceled   bool
	operator   bool
	ended      bool
	cause      CancelCause
	cancelDone chan struct{}
	cancelErr  error
	launches   map[string]*launchEntry
	blegs      map[string]registeredBLeg
}

func (a *ALeg) BeginBLegLaunch(parent context.Context, bLegID string, target ...LiveCandidate) (context.Context, *LaunchPermit, error) {
	if a == nil {
		if parent == nil {
			parent = context.Background()
		}
		return parent, nil, nil
	}
	if parent == nil {
		parent = context.Background()
	}
	openCtx, cancel := context.WithCancel(parent)
	// Same publication/coordinator exclusion as Commit: a concurrent
	// qualified acceptance fully precedes or follows this launch.
	if c := a.coordinator; c != nil {
		c.mu.Lock()
		defer c.mu.Unlock()
	}
	a.mu.Lock()
	if a.canceled || a.observationTerminated() {
		a.mu.Unlock()
		cancel()
		return nil, nil, a.Err()
	}
	if a.launches == nil {
		a.launches = make(map[string]*launchEntry)
	}
	if old, exists := a.launches[bLegID]; exists {
		old.cancel()
	}
	entry := &launchEntry{cancel: cancel, facts: liveAttemptFacts{owner: a.observation}}
	if len(target) != 0 && a.observation != nil {
		entry.facts = liveAttemptFacts{owner: a.observation, target: target[0]}
	}
	a.launches[bLegID] = entry
	a.observation.rememberCandidateLocked(bLegID, entry.facts.target, "launching")
	a.mu.Unlock()
	return openCtx, &LaunchPermit{aLeg: a, bLegID: bLegID, entry: entry, cancel: cancel}, nil
}

func (a *ALeg) RegisterBLeg(ctx context.Context, h BLegHandle) error {
	_, err := a.RegisterBLegWithPermit(ctx, h)
	return err
}

// RegisterBLegWithPermit retains the direct registration's exact incarnation for
// bridge admission, withdrawal notification and identity-safe release.
func (a *ALeg) RegisterBLegWithPermit(ctx context.Context, h BLegHandle) (*LaunchPermit, error) {
	if a == nil {
		return nil, nil
	}
	if h.Attempt == nil {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}
	// Same publication/coordinator exclusion as Commit, released before any
	// provider cleanup below: cancelAndClose runs provider Cancel/Close,
	// which must never execute under the coordinator mutex.
	c := a.coordinator
	if c != nil {
		c.mu.Lock()
	}
	a.mu.Lock()
	if a.canceled || a.observationTerminated() {
		cause := a.cause
		if a.observationTerminated() {
			cause = OperatorCancelCause()
		}
		a.mu.Unlock()
		if c != nil {
			c.mu.Unlock()
		}
		cleanupErr := cancelAndClose(ctx, a.cancelTimeout(), h.Attempt, cause)
		if cleanupErr != nil {
			return nil, errors.Join(a.Err(), cleanupErr)
		}
		return nil, a.Err()
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			a.mu.Unlock()
			if c != nil {
				c.mu.Unlock()
			}
			cleanupErr := cancelAndClose(ctx, a.cancelTimeout(), h.Attempt, CancelCause{Kind: CancelContextDone})
			if cleanupErr != nil {
				return nil, errors.Join(err, cleanupErr)
			}
			return nil, err
		}
	}
	if a.blegs == nil {
		a.blegs = make(map[string]registeredBLeg)
	}
	previous := a.launches[h.ID]
	delete(a.launches, h.ID)
	entry := &launchEntry{facts: liveAttemptFacts{owner: a.observation}}
	a.blegs[h.ID] = registeredBLeg{attempt: h.Attempt, facts: entry.facts, entry: entry}
	a.observation.rememberCandidateLocked(h.ID, entry.facts.target, "opened")
	permit := &LaunchPermit{aLeg: a, bLegID: h.ID, entry: entry}
	permit.settled.Store(true)
	a.mu.Unlock()
	if c != nil {
		c.mu.Unlock()
	}
	if previous != nil && previous.cancel != nil {
		previous.cancel()
	}
	return permit, nil
}

func (a *ALeg) CancelActiveTurn(ctx context.Context, cause CancelCause) error {
	if a == nil || !a.turnScoped {
		return ErrTurnInactive
	}
	return a.Cancel(ctx, cause)
}

func (a *ALeg) Cancel(ctx context.Context, cause CancelCause) (err error) {
	if a == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if cause.Kind == "" {
		cause.Kind = CancelContextDone
	}
	a.mu.Lock()
	if a.observationTerminated() {
		a.mu.Unlock()
		return nil
	}
	if a.turnScoped && a.ended {
		a.mu.Unlock()
		return ErrTurnInactive
	}
	if a.canceled {
		done := a.cancelDone
		a.mu.Unlock()
		select {
		case <-done:
			return a.cancelErr
		default:
		}
		select {
		case <-done:
			return a.cancelErr
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	cleanup := a.markCanceledLocked(cause)
	a.mu.Unlock()
	return cleanup(ctx)
}

func (a *aLegLifecycle) markCanceledLocked(cause CancelCause) func(context.Context) error {
	a.canceled = true
	a.cause = cause
	a.cancelDone = make(chan struct{})
	launches := make([]context.CancelFunc, 0, len(a.launches))
	for _, l := range a.launches {
		if l != nil && l.cancel != nil {
			launches = append(launches, l.cancel)
		}
	}
	a.launches = map[string]*launchEntry{}
	blegs := make([]BLegAttempt, 0, len(a.blegs))
	for _, b := range a.blegs {
		blegs = append(blegs, b.attempt)
	}
	a.blegs = map[string]registeredBLeg{}
	return func(ctx context.Context) (err error) {
		defer func() {
			a.cancelErr = err
			close(a.cancelDone)
		}()
		if a.operator && a.operatorCancel != nil {
			a.operatorCancel()
		}
		return a.cleanupAttempts(ctx, cause, launches, blegs)
	}
}

func (a *aLegLifecycle) cleanupAttempts(ctx context.Context, cause CancelCause, launches []context.CancelFunc, blegs []BLegAttempt) error {
	for _, cancel := range launches {
		cancel()
	}

	if len(blegs) == 0 {
		return nil
	}
	if len(blegs) == 1 {
		cleanupErr := cancelAndClose(ctx, a.cancelTimeout(), blegs[0], cause)
		if cleanupErr != nil {
			return fmt.Errorf("leglifecycle: cancel and close b-legs: %w", cleanupErr)
		}
		return nil
	}

	timeout := a.cancelTimeout()
	errs := make([]error, len(blegs))
	var group errgroup.Group
	for i, b := range blegs {
		group.Go(func() error {
			return safety.Call(safety.BoundaryWorker, "b_leg_cleanup_dispatch", func() error {
				errs[i] = cancelAndClose(ctx, timeout, b, cause)
				return nil
			})
		})
	}
	cleanupErr := group.Wait()
	for _, err := range errs {
		cleanupErr = errors.Join(cleanupErr, err)
	}
	if cleanupErr != nil {
		return fmt.Errorf("leglifecycle: cancel and close b-legs: %w", cleanupErr)
	}
	return nil
}

func (a *ALeg) Err() error {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.operator || a.observationTerminated() {
		return ErrOperatorTerminated
	}
	if a.canceled {
		return ErrALegCanceled
	}
	return nil
}

func (a *ALeg) End() {
	if a == nil || a.coordinator == nil {
		return
	}
	if o := a.observation; o != nil {
		if o.End() && o.scope.turnScoped {
			o.scope.End()
		}
		return
	}
	c := a.coordinator
	if !a.turnScoped {
		c.endALegScope(a)
		return
	}
	a.mu.Lock()
	a.ended = true
	a.mu.Unlock()
	c.mu.Lock()
	delete(c.turns[a.id], a)
	if len(c.turns[a.id]) == 0 {
		delete(c.turns, a.id)
	}
	c.mu.Unlock()
}

func (a *ALeg) ReleaseBLeg(id string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	delete(a.blegs, id)
	if l, ok := a.launches[id]; ok {
		delete(a.launches, id)
		if l != nil && l.cancel != nil {
			l.cancel()
		}
	}
	a.mu.Unlock()
}

func (a *aLegLifecycle) cancelTimeout() time.Duration {
	if a == nil || a.coordinator == nil {
		return 0
	}
	return a.coordinator.cfg.CancelTimeout
}

func cancelAndClose(parent context.Context, timeout time.Duration, b BLegAttempt, cause CancelCause) error {
	return safety.Call(safety.BoundaryWorker, "b_leg_cleanup", func() error {
		return runCancelAndClose(parent, timeout, b, cause)
	})
}

func runCancelAndClose(parent context.Context, timeout time.Duration, b BLegAttempt, cause CancelCause) error {
	if b == nil {
		return nil
	}
	if cause.Kind == "" {
		cause.Kind = CancelContextDone
	}
	ctx := parent
	if ctx == nil {
		ctx = context.Background()
	}
	effectiveTimeout := timeout
	if effectiveTimeout <= 0 {
		effectiveTimeout = DefaultCancelTimeout
	}
	if deadline, ok := ctx.Deadline(); ok {
		effectiveTimeout = min(effectiveTimeout, max(0, time.Until(deadline)))
	}
	var cleanupErr error
	res, closeErr := BoundedCancelAndClose(ctx, effectiveTimeout,
		func(cancelCtx context.Context) CancelResult { return b.Cancel(cancelCtx, cause) },
		b.Close,
		nil,
	)
	if res.Err != nil {
		cleanupErr = errors.Join(cleanupErr, fmt.Errorf("cancel b-leg: %w", res.Err))
	}
	if closeErr != nil {
		cleanupErr = errors.Join(cleanupErr, fmt.Errorf("close b-leg: %w", closeErr))
	}
	return cleanupErr
}

// BoundedCancelAndClose bounds the whole cancel-and-close operation. Cancel
// runs until it returns or the timeout expires; Close then starts and is
// awaited only for a short grace. A provider that never returns from Cancel or
// Close is abandoned instead of blocking the caller: the close still runs to
// completion in the background and releases the transport when it eventually
// returns, while the result reports ErrCleanupAbandoned so the degradation is
// explicit.
func BoundedCancelAndClose(
	parent context.Context,
	timeout time.Duration,
	cancelFn func(context.Context) CancelResult,
	closeFn func() error,
	force <-chan struct{},
) (CancelResult, error) {
	if timeout <= 0 {
		// A non-positive budget means the caller is already out of time; keep
		// the immediate deadline instead of silently extending it to the
		// package default.
		timeout = time.Nanosecond
	}
	cancelCtx, cancelCancel := context.WithTimeout(context.WithoutCancel(parent), timeout)
	defer cancelCancel()
	cancelDone := make(chan CancelResult, 1)
	go func() {
		result := CancelResult{Mode: CancelModeNone}
		if err := safety.Call(safety.BoundaryBackend, "b_leg_cancel", func() error {
			result = cancelFn(cancelCtx)
			return nil
		}); err != nil {
			result.Err = err
		}
		cancelDone <- result
	}()

	grace := cleanupAbandonGrace
	if deadline, ok := parent.Deadline(); ok {
		grace = min(grace, max(0, time.Until(deadline)))
	}

	cancelResult := CancelResult{Mode: CancelModeNone}
	cancelSettled := false
	// force or the cancel budget expiring means the caller has already decided
	// the cleanup is overdue; the result records that deadline explicitly even
	// when a cooperative Cancel reports its own result inside the grace.
	forcedDeadline := false
	select {
	case cancelResult = <-cancelDone:
		cancelSettled = true
		forcedDeadline = cancelCtx.Err() != nil
		select {
		case <-force:
			forcedDeadline = true
		default:
		}
	case <-force:
		forcedDeadline = true
	case <-cancelCtx.Done():
		forcedDeadline = true
	}

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- safety.Call(safety.BoundaryBackend, "b_leg_close", closeFn)
	}()

	closeSettled := false
	var closeErr error
	closeTimer := time.NewTimer(grace)
	defer closeTimer.Stop()
	select {
	case closeErr = <-closeDone:
		closeSettled = true
	case <-closeTimer.C:
	}

	if !cancelSettled {
		// Close may unblock a cancel that is waiting on the transport. Give it
		// one bounded grace to report its own result before abandoning it.
		cancelTimer := time.NewTimer(grace)
		defer cancelTimer.Stop()
		select {
		case cancelResult = <-cancelDone:
			cancelSettled = true
		case <-cancelTimer.C:
		}
	}

	if forcedDeadline || !cancelSettled || !closeSettled {
		cancelResult.Err = errors.Join(cancelResult.Err, context.DeadlineExceeded)
	}
	if !cancelSettled || !closeSettled {
		cancelResult.Err = errors.Join(cancelResult.Err, ErrCleanupAbandoned)
	}
	if !closeSettled {
		// The close is still owned by its worker; its eventual error has no
		// caller left to report to.
		closeErr = nil
	}
	return cancelResult, closeErr
}
