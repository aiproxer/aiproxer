package runtime

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// authorityLifecycle owns one admission result's synchronized settle/release
// lifecycle and submits complete reservation-set mutations.
type authorityLifecycle struct {
	log *slog.Logger
	// attemptCoord settles/releases coordinator-admitted holds through owning providers.
	attemptCoord *authoritycoord.AttemptCoordinator
	// Pointers keep the value-shaped lifecycle copyable for existing stream and
	// race-owner structs without copying sync/atomic noCopy values. The owner
	// created by newAuthorityLifecycle always initializes them.
	control          *authorityLifecycleControl
	backendAttempted *atomic.Bool
	outputCommitted  *atomic.Bool
}

// authorityCompletion classifies how the lifecycle finalizes coordinator-held
// reservations. Its string values are the provider settlement kind.
type authorityCompletion string

const (
	authorityCompletionFinal        authorityCompletion = "final"
	authorityCompletionPartial      authorityCompletion = "partial"
	authorityCompletionCancellation authorityCompletion = "cancellation"
	authorityCompletionLosing       authorityCompletion = "losing"
	authorityCompletionSwallowed    authorityCompletion = "swallowed"
	authorityCompletionUnavailable  authorityCompletion = "unavailable"
)

// attemptAuthorityDisposition describes how a terminal attempt resolves its
// reservation set. Unset keeps the intent-specific default; ReleaseOnly always
// releases even when the backend was attempted; Losing and Swallowed settle
// with that posture once the backend was attempted and otherwise release.
type attemptAuthorityDisposition uint8

const (
	authorityDispositionUnset attemptAuthorityDisposition = iota
	authorityDispositionLosing
	authorityDispositionSwallowed
	authorityDispositionReleaseOnly
)

type authorityTerminalState uint8

const (
	authorityTerminalOpen authorityTerminalState = iota
	authorityTerminalSettled
	authorityTerminalReleased
)

type authorityLifecycleControl struct {
	mu       sync.Mutex
	state    attemptAuthorityState
	cand     routing.AttemptCandidate
	terminal authorityTerminalState
}

const defaultAuthorityCleanupTimeout = 2 * time.Second

func cleanupContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		timeout = defaultAuthorityCleanupTimeout
	}
	return context.WithTimeout(context.WithoutCancel(ctx), timeout)
}

// newAuthorityLifecycle builds an owner over the supplied logger, reservation
// state, and attempt candidate. The owner is inactive until IsActive reports
// true (correlated + reserved admission result).
func newAuthorityLifecycle(log *slog.Logger, state attemptAuthorityState, cand routing.AttemptCandidate) authorityLifecycle {
	lifecycle := authorityLifecycle{
		log:              log,
		control:          &authorityLifecycleControl{state: state, cand: cand},
		backendAttempted: &atomic.Bool{},
		outputCommitted:  &atomic.Bool{},
	}
	// Most lifecycle owners are created from an opened attempt, so the default
	// is true. The pre-open cleanup owner in tryPlanOpenOnce explicitly resets
	// this until the actual backend Open call begins.
	lifecycle.backendAttempted.Store(true)
	return lifecycle
}

// newAttemptAuthorityLifecycle builds a lifecycle owner wired to the attempt
// coordinator (when present).
func (e *Executor) newAttemptAuthorityLifecycle(state attemptAuthorityState, cand routing.AttemptCandidate) authorityLifecycle {
	if e == nil {
		return newAuthorityLifecycle(nil, state, cand)
	}
	lifecycle := newAuthorityLifecycle(e.Log, state, cand)
	lifecycle.attemptCoord = e.AttemptCoordinator
	return lifecycle
}

func (l *authorityLifecycle) settledLoad() bool {
	if l == nil || l.control == nil {
		return false
	}
	l.control.mu.Lock()
	defer l.control.mu.Unlock()
	return l.control.terminal != authorityTerminalOpen
}

func (l *authorityLifecycle) markOutputCommitted() {
	if l != nil && l.outputCommitted != nil {
		l.outputCommitted.Store(true)
	}
}

// IsActive reports whether this lifecycle owns a correlated live reservation.
func (l *authorityLifecycle) IsActive() bool {
	if l == nil || l.control == nil {
		return false
	}
	l.control.mu.Lock()
	defer l.control.mu.Unlock()
	return l.isActiveLocked()
}

func (l *authorityLifecycle) isActiveLocked() bool {
	return l.control.state.correlation.TraceID != "" &&
		l.control.state.reserved
}

// Settled reports whether the reservation has been settled or released.
func (l *authorityLifecycle) Settled() bool {
	return l.settledLoad()
}

func (l *authorityLifecycle) stateSnapshot() attemptAuthorityState {
	if l == nil || l.control == nil {
		return attemptAuthorityState{}
	}
	l.control.mu.Lock()
	defer l.control.mu.Unlock()
	return l.control.state
}

func eventCarriesAuthoritativeProviderUsage(ev aipapi.Event) bool {
	if authoritativeProviderAccounting(ev.Accounting) {
		return true
	}
	for _, scope := range ev.UsageScopes {
		if authoritativeProviderAccounting(scope.Accounting) {
			return true
		}
	}
	return false
}

func authoritativeProviderAccounting(accounting aipapi.UsageAccountingMetadata) bool {
	if accounting.Authority != aipapi.UsageAuthorityAuthoritative {
		return false
	}
	if accounting.Plane != aipapi.UsagePlaneProviderBillable {
		return false
	}
	return accounting.Source == aipapi.UsageSourceProviderReported ||
		accounting.Source == aipapi.UsageSourceProviderCountAPI
}
