package leglifecycle

import (
	"context"
	"errors"
	"sync/atomic"
)

// ErrBLegWithdrawn is attempt-local; the A-leg and observation remain usable.
var ErrBLegWithdrawn = errors.New("leglifecycle: b-leg withdrawn by operator")

// ErrBLegInactive rejects a superseded permit without affecting its successor.
var ErrBLegInactive = errors.New("leglifecycle: b-leg incarnation inactive")

// BLegTerminationResult identifies only an accepted current attempt.
type BLegTerminationResult struct {
	ALegID   string `json:"a_leg_id"`
	BLegID   string `json:"b_leg_id"`
	Accepted bool   `json:"accepted"`
	Partial  bool   `json:"partial"`
}

// TerminateBLeg withdraws one current attempt, never its execution or lineage.
// Once accepted, bounded cleanup survives management disconnection.
func (c *Coordinator) TerminateBLeg(ctx context.Context, aLegID, bLegID string) (BLegTerminationResult, error) {
	if c == nil || aLegID == "" || bLegID == "" {
		return BLegTerminationResult{}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return BLegTerminationResult{}, err
	}
	c.mu.Lock()
	result, cleanup := c.terminateBLegLocked(aLegID, bLegID)
	c.mu.Unlock()
	if cleanup == nil {
		return result, nil
	}
	err := cleanup(context.WithoutCancel(ctx))
	result.Partial = result.Partial || err != nil
	return result, err
}

func (c *Coordinator) terminateBLegLocked(aLegID, bLegID string) (BLegTerminationResult, func(context.Context) error) {
	for o := range c.live {
		if o.id != aLegID || o.scope == nil || o.operatorContext.Err() != nil {
			continue
		}
		a := o.scope.aLegLifecycle
		a.mu.Lock()
		partial, cleanup := a.withdrawBLegLocked(o, bLegID)
		a.mu.Unlock()
		if cleanup != nil {
			return BLegTerminationResult{ALegID: aLegID, BLegID: bLegID, Accepted: true, Partial: partial}, cleanup
		}
	}
	return BLegTerminationResult{}, nil
}

// TerminateBLegQualified withdraws one current attempt only when exactly one
// live observation owns (aLegID, bLegID) and that owner's own original facts
// satisfy match. Resolution and the predicate run in the same coordinator and
// lifecycle critical sections as the withdrawal itself: there is no
// first-found-row search, no cross-observation authority transfer, and no
// check-then-act. Ambiguity across distinct owners, an unknown owner, or a
// refused predicate all yield the same non-disclosing miss without canceling
// anything — even when only one of the competing owners would qualify.
//
// The critical section is real: every publication path (BeginBLegLaunch,
// RegisterBLegWithPermit, LaunchPermit.Commit) acquires the coordinator mutex
// before the lifecycle mutex, so a concurrent publication either fully
// precedes this acceptance (and is then seen as ambiguity) or fully follows
// it (and survives on its own owner). Consequently match runs while the
// coordinator and owner lifecycle mutexes are held and MUST NOT publish,
// register, commit, observe, or otherwise reenter the coordinator: such a
// call blocks on the coordinator mutex and deadlocks. A nil match grants
// nothing beyond the uniqueness check; callers still supply the grant
// predicate.
func (c *Coordinator) TerminateBLegQualified(ctx context.Context, aLegID, bLegID string, match func(LiveCall) bool) (BLegTerminationResult, error) {
	if c == nil || aLegID == "" || bLegID == "" {
		return BLegTerminationResult{}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return BLegTerminationResult{}, err
	}
	c.mu.Lock()
	result, cleanup := c.terminateBLegQualifiedLocked(aLegID, bLegID, match)
	c.mu.Unlock()
	if cleanup == nil {
		return result, nil
	}
	err := cleanup(context.WithoutCancel(ctx))
	result.Partial = result.Partial || err != nil
	return result, err
}

func (c *Coordinator) terminateBLegQualifiedLocked(aLegID, bLegID string, match func(LiveCall) bool) (BLegTerminationResult, func(context.Context) error) {
	var owner *LiveObservation
	for o := range c.live {
		if o.id != aLegID || o.scope == nil || o.operatorContext.Err() != nil {
			continue
		}
		a := o.scope.aLegLifecycle
		a.mu.Lock()
		owns := ownsBLegLocked(o, a, bLegID)
		a.mu.Unlock()
		if !owns {
			continue
		}
		if owner != nil {
			return BLegTerminationResult{}, nil
		}
		owner = o
	}
	if owner == nil {
		return BLegTerminationResult{}, nil
	}
	a := owner.scope.aLegLifecycle
	a.mu.Lock()
	defer a.mu.Unlock()
	if !ownsBLegLocked(owner, a, bLegID) {
		return BLegTerminationResult{}, nil
	}
	row := LiveCall{ALegID: owner.id, LiveFacts: owner.facts}
	row.BLegs = liveBLegsLocked(owner, a)
	if match != nil && !match(row) {
		return BLegTerminationResult{}, nil
	}
	partial, cleanup := a.withdrawBLegLocked(owner, bLegID)
	if cleanup == nil {
		return BLegTerminationResult{}, nil
	}
	return BLegTerminationResult{ALegID: aLegID, BLegID: bLegID, Accepted: true, Partial: partial}, cleanup
}

// ownsBLegLocked reports whether o owns the current attempt id without
// mutating anything, mirroring withdrawBLegLocked's ownership exactly. The
// caller holds a.mu.
func ownsBLegLocked(o *LiveObservation, a *aLegLifecycle, id string) bool {
	if launch := a.launches[id]; launch != nil {
		return launch.facts.owner == o
	}
	leg, ok := a.blegs[id]
	return ok && leg.entry != nil && !leg.entry.finishing && leg.facts.owner == o
}

func (a *aLegLifecycle) withdrawBLegLocked(o *LiveObservation, id string) (bool, func(context.Context) error) {
	if a.canceled || a.ended {
		return false, nil
	}
	launch := a.launches[id]
	if launch != nil && launch.facts.owner != o {
		return false, nil
	}
	leg := a.blegs[id]
	var entry *launchEntry
	var handle BLegAttempt
	partial := false
	if launch != nil {
		entry = launch
		partial = true
		delete(a.launches, id)
	} else if leg.entry != nil && !leg.entry.finishing && leg.facts.owner == o {
		entry = leg.entry
		handle = leg.attempt
		entry.withdrawnBridged = leg.bridged
		delete(a.blegs, id)
	} else {
		return false, nil
	}
	entry.withdrawn = true
	wakes := entry.wakes
	entry.wakes = nil
	return partial, func(ctx context.Context) error {
		for wake := range wakes {
			wake.run()
		}
		if entry.cancel != nil {
			entry.cancel()
		}
		return cancelAndClose(ctx, a.cancelTimeout(), handle, OperatorCancelCause())
	}
}

// Err distinguishes a withdrawn contender from a withdrawn published bridge.
// Neither outcome is manufactured by canceling the A-leg.
func (p *LaunchPermit) Err() error {
	if p == nil || p.aLeg == nil {
		return nil
	}
	p.aLeg.mu.Lock()
	defer p.aLeg.mu.Unlock()
	if p.entry.withdrawn {
		if p.entry.withdrawnBridged {
			return ErrOperatorTerminated
		}
		return ErrBLegWithdrawn
	}
	if !p.currentLocked(p.settled.Load()) {
		return ErrBLegInactive
	}
	return nil
}

// TryFinish orders terminal acceptance against selected withdrawal, while retaining
// the registered handle for the existing lineage-wide cleanup owner.
func (p *LaunchPermit) TryFinish() bool {
	if p == nil || p.aLeg == nil {
		return true
	}
	p.aLeg.mu.Lock()
	defer p.aLeg.mu.Unlock()
	if p.entry.withdrawnBridged {
		return false
	}
	p.entry.finishing = true
	return true
}

// TryMarkBridged must run before slot assignment while the caller holds its
// slot lock. Lock order is slot.mu -> a.mu; withdrawal never takes a slot lock.
func (p *LaunchPermit) TryMarkBridged(previous ...*LaunchPermit) bool {
	if p == nil || p.aLeg == nil {
		return true
	}
	a := p.aLeg
	a.mu.Lock()
	defer a.mu.Unlock()
	if p.entry.withdrawn || p.entry.finishing || !p.currentLocked(true) || a.launches[p.bLegID] != nil || a.canceled || a.ended || a.observationTerminated() {
		return false
	}
	var previousIDs []string
	for _, prior := range previous {
		if prior == nil || prior.aLeg == nil || prior.aLeg.aLegLifecycle != a.aLegLifecycle {
			continue
		}
		if prior.entry.withdrawnBridged {
			return false
		}
		previousIDs = append(previousIDs, prior.bLegID)
	}
	a.markBridgedLocked(p.bLegID, previousIDs)
	return true
}

// Release retires only this permit's entry, never a newer same-ID incarnation.
func (p *LaunchPermit) Release() {
	if p == nil || p.aLeg == nil {
		return
	}
	a := p.aLeg
	a.mu.Lock()
	if a.blegs[p.bLegID].entry == p.entry {
		delete(a.blegs, p.bLegID)
	}
	launching := a.launches[p.bLegID] == p.entry
	if launching {
		delete(a.launches, p.bLegID)
	}
	a.mu.Unlock()
	if launching {
		p.cancelLaunch()
	}
}

type bLegWake struct {
	claimed atomic.Bool
	wake    func()
}

func (w *bLegWake) run() {
	if !w.claimed.Swap(true) {
		invokeOperatorWake(w.wake)
	}
}

// OnOperatorTermination binds a nonblocking wake to this entry only. Callbacks
// run outside lifecycle locks, without workers. As with context.AfterFunc, stop
// reports whether it prevented invocation and never waits for a running wake.
func (p *LaunchPermit) OnOperatorTermination(wake func()) func() bool {
	if p == nil || p.aLeg == nil {
		return func() bool { return true }
	}
	a := p.aLeg
	w := &bLegWake{wake: wake}
	a.mu.Lock()
	entry := p.entry
	withdrawn := entry.withdrawn
	if !withdrawn {
		if entry.wakes == nil {
			entry.wakes = make(map[*bLegWake]struct{})
		}
		entry.wakes[w] = struct{}{}
	}
	a.mu.Unlock()
	if withdrawn {
		w.run()
	}
	return func() bool {
		stopped := !w.claimed.Swap(true)
		a.mu.Lock()
		delete(entry.wakes, w)
		a.mu.Unlock()
		return stopped
	}
}
