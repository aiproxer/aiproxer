package runtime

import (
	"context"
	"sync/atomic"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func (d attemptAuthorityDisposition) incurredCompletion() (authorityCompletion, bool) {
	switch d {
	case authorityDispositionLosing:
		return authorityCompletionLosing, true
	case authorityDispositionSwallowed:
		return authorityCompletionSwallowed, true
	default:
		return "", false
	}
}

// finalizeAuthority settles operator liability when backend Open (or equivalent
// incurred work) already started; otherwise it releases the pre-work admission.
// ReleaseOnly and never-opened candidates stay on Release.
func (l *authorityLifecycle) finalizeAuthority(ctx context.Context, disposition attemptAuthorityDisposition, usageEv aipapi.Event) {
	if l == nil {
		return
	}
	incurred := l.backendAttempted != nil && l.backendAttempted.Load()
	if completion, ok := disposition.incurredCompletion(); ok && incurred {
		_ = l.Settle(ctx, completion, usageEv, false)
		return
	}
	l.Release(ctx)
}

// Release releases every reservation in the admission result once. It marks
// settled only after the release succeeds, so a failed cleanup can be retried.
// No-op when inactive.
func (l *authorityLifecycle) Release(ctx context.Context) {
	if l == nil || l.control == nil {
		return
	}
	l.control.mu.Lock()
	defer l.control.mu.Unlock()
	if !l.isActiveLocked() {
		return
	}
	if l.control.terminal != authorityTerminalOpen {
		return
	}
	if !l.control.state.viaCoordinator {
		return
	}
	// Release never re-touches providers that already settled successfully.
	unfinished := unfinishedStack(l.control.state.stack, l.control.state.settledProviders)
	if len(unfinished.Handles()) == 0 {
		l.control.terminal = authorityTerminalSettled
		return
	}
	if l.releaseViaCoordinatorStackLocked(ctx, unfinished) {
		if len(l.control.state.settledProviders) > 0 {
			l.control.terminal = authorityTerminalSettled
		} else {
			l.control.terminal = authorityTerminalReleased
		}
	}
}

func (l *authorityLifecycle) releaseViaCoordinatorStackLocked(ctx context.Context, stack authoritycoord.CompensationStack) bool {
	if l.attemptCoord == nil {
		return false
	}
	if len(stack.Handles()) == 0 {
		return true
	}
	cleanupCtx, cancel := cleanupContext(ctx, l.control.state.cleanupTimeout)
	defer cancel()
	fails := l.attemptCoord.Release(cleanupCtx, stack)
	if len(fails) > 0 {
		if l.log != nil {
			l.log.DebugContext(ctx, "attempt coordinator release failures", "count", len(fails), "candidate_key", l.control.cand.Key)
		}
		return false
	}
	return true
}

// Reset replaces the reservation state for a replacement iteration (recv-phase
// failover or parallel winner handoff) and clears the settled guard so the new
// reservation can be settled/released independently.
func (l *authorityLifecycle) Reset(state attemptAuthorityState, cand routing.AttemptCandidate) {
	if l == nil {
		return
	}
	if l.control == nil {
		l.control = &authorityLifecycleControl{}
	}
	l.control.mu.Lock()
	defer l.control.mu.Unlock()
	l.control.state = state
	l.control.cand = cand
	if l.backendAttempted == nil {
		l.backendAttempted = &atomic.Bool{}
	}
	if l.outputCommitted == nil {
		l.outputCommitted = &atomic.Bool{}
	}
	l.control.terminal = authorityTerminalOpen
	l.backendAttempted.Store(true)
	l.outputCommitted.Store(false)
}
