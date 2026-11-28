// Package leglifecycle owns A-leg scoped cancellation and B-leg teardown policy.
package leglifecycle

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

var (
	ErrALegCanceled = errors.New("leglifecycle: a-leg canceled")
	ErrTurnInactive = errors.New("leglifecycle: turn inactive")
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
	cancel context.CancelFunc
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
	if p.settled.Swap(true) {
		return LaunchCommitResult{}, nil
	}
	a := p.aLeg
	a.mu.Lock()
	if cur, ok := a.launches[p.bLegID]; ok && cur == p.entry {
		delete(a.launches, p.bLegID)
	}
	if a.canceled {
		cause := a.cause
		a.mu.Unlock()
		p.cancel()
		return LaunchCommitResult{Canceled: true, Cause: cause}, nil
	}
	if handle != nil {
		if a.blegs == nil {
			a.blegs = make(map[string]BLegAttempt)
		}
		a.blegs[p.bLegID] = handle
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
	p.cancel()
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
}

// DefaultCancelTimeout bounds B-leg Cancel when CoordinatorConfig.CancelTimeout is unset.
const DefaultCancelTimeout = 2 * time.Second

type Coordinator struct {
	mu          sync.Mutex
	cfg         CoordinatorConfig
	alegs       map[string]*ALeg
	turns       map[string]map[*ALeg]struct{}
	activeTurns ActiveTurns
}

func NewCoordinator(cfg CoordinatorConfig) *Coordinator {
	return &Coordinator{cfg: cfg, alegs: map[string]*ALeg{}}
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
	c.ensureALegsLocked()
	if a := c.alegs[id]; a != nil {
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
	if reserved := c.alegs[id]; reserved != nil && reserved.reservedCancel {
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
	delete(c.alegs, id)
	c.mu.Unlock()
}

func (c *Coordinator) newALeg(id string) *ALeg {
	return &ALeg{id: id, coordinator: c, launches: map[string]*launchEntry{}, blegs: map[string]BLegAttempt{}}
}

type ALeg struct {
	id             string
	coordinator    *Coordinator
	turnScoped     bool
	reservedCancel bool

	mu         sync.Mutex
	canceled   bool
	ended      bool
	cause      CancelCause
	cancelDone chan struct{}
	cancelErr  error
	launches   map[string]*launchEntry
	blegs      map[string]BLegAttempt
}

func (a *ALeg) BeginBLegLaunch(parent context.Context, bLegID string) (context.Context, *LaunchPermit, error) {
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
	a.mu.Lock()
	if a.canceled {
		a.mu.Unlock()
		cancel()
		return nil, nil, ErrALegCanceled
	}
	if a.launches == nil {
		a.launches = make(map[string]*launchEntry)
	}
	if a.blegs == nil {
		a.blegs = make(map[string]BLegAttempt)
	}
	if old, exists := a.launches[bLegID]; exists {
		old.cancel()
	}
	entry := &launchEntry{cancel: cancel}
	a.launches[bLegID] = entry
	a.mu.Unlock()
	return openCtx, &LaunchPermit{aLeg: a, bLegID: bLegID, entry: entry, cancel: cancel}, nil
}

func (a *ALeg) RegisterBLeg(ctx context.Context, h BLegHandle) error {
	if a == nil {
		return nil
	}
	if h.Attempt == nil {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		return nil
	}
	a.mu.Lock()
	if a.canceled {
		cause := a.cause
		a.mu.Unlock()
		cleanupErr := cancelAndClose(ctx, a.cancelTimeout(), h.Attempt, cause)
		if cleanupErr != nil {
			return errors.Join(ErrALegCanceled, cleanupErr)
		}
		return ErrALegCanceled
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			a.mu.Unlock()
			cleanupErr := cancelAndClose(ctx, a.cancelTimeout(), h.Attempt, CancelCause{Kind: CancelContextDone})
			if cleanupErr != nil {
				return errors.Join(err, cleanupErr)
			}
			return err
		}
	}
	if a.blegs == nil {
		a.blegs = make(map[string]BLegAttempt)
	}
	a.blegs[h.ID] = h.Attempt
	a.mu.Unlock()
	return nil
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
	a.canceled = true
	a.cause = cause
	a.cancelDone = make(chan struct{})
	defer func() {
		a.cancelErr = err
		close(a.cancelDone)
	}()
	launches := make([]context.CancelFunc, 0, len(a.launches))
	for _, l := range a.launches {
		if l != nil && l.cancel != nil {
			launches = append(launches, l.cancel)
		}
	}
	a.launches = map[string]*launchEntry{}
	blegs := make([]BLegAttempt, 0, len(a.blegs))
	for _, b := range a.blegs {
		blegs = append(blegs, b)
	}
	a.blegs = map[string]BLegAttempt{}
	a.mu.Unlock()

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
	var wg sync.WaitGroup
	wg.Add(len(blegs))
	for i, b := range blegs {
		go func() {
			defer wg.Done()
			errs[i] = cancelAndClose(ctx, timeout, b, cause)
		}()
	}
	wg.Wait()

	var cleanupErr error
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
	if a.canceled {
		return ErrALegCanceled
	}
	return nil
}

func (a *ALeg) End() {
	if a == nil || a.coordinator == nil {
		return
	}
	c := a.coordinator
	if !a.turnScoped {
		c.EndALeg(a.id)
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

func (a *ALeg) cancelTimeout() time.Duration {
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
