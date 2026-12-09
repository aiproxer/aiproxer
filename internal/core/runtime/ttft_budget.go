package runtime

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type ttftTimeoutScope string

const (
	ttftTimeoutNone   ttftTimeoutScope = ""
	ttftTimeoutGlobal ttftTimeoutScope = "global"
	ttftTimeoutLeaf   ttftTimeoutScope = "leaf"
)

type ttftBudget struct {
	mu            sync.Mutex
	start         time.Time
	global        time.Duration
	done          bool
	leafDeadlines map[string]time.Time
	// armed holds the release of each transport link made by transportContext.
	// The commit runs them, so a committed stream never meets the budget.
	armed []func()
}

// errTTFTScopeExpired is the cancellation cause of a transport context whose
// TTFT scope fired while the budget was still uncommitted.
var errTTFTScopeExpired = errors.New("runtime: ttft scope expired before first output")

func newTTFTBudget(start time.Time, sel *routing.Selector) *ttftBudget {
	if sel == nil || sel.GlobalTTFTTimeout == nil {
		return &ttftBudget{start: start}
	}
	return &ttftBudget{start: start, global: *sel.GlobalTTFTTimeout}
}

func (b *ttftBudget) markCommitted() {
	if b != nil {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.done = true
		for _, release := range b.armed {
			release()
		}
		b.armed = nil
	}
}

func (b *ttftBudget) deadline(now time.Time, candidateKey string, leaf *time.Duration) (time.Time, ttftTimeoutScope, bool) {
	if b == nil {
		return time.Time{}, ttftTimeoutNone, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.done {
		return time.Time{}, ttftTimeoutNone, false
	}
	var dl time.Time
	scope := ttftTimeoutNone
	if b.global > 0 {
		dl = b.start.Add(b.global)
		scope = ttftTimeoutGlobal
	}
	if leaf != nil && *leaf > 0 {
		if b.leafDeadlines == nil {
			b.leafDeadlines = map[string]time.Time{}
		}
		leafDL, ok := b.leafDeadlines[candidateKey]
		if !ok {
			leafDL = now.Add(*leaf)
			b.leafDeadlines[candidateKey] = leafDL
		}
		if scope == ttftTimeoutNone || leafDL.Before(dl) {
			dl = leafDL
			scope = ttftTimeoutLeaf
		}
	}
	return dl, scope, scope != ttftTimeoutNone
}

type ttftContextDeadline struct {
	scope    ttftTimeoutScope
	deadline time.Time
	parent   context.Context
}

// expired reports whether a failure is the scope's own TTFT timeout while the
// caller's parent is still live. A transport cancelled by transportContext
// reports context.Canceled: that is a TTFT timeout when the scope's cause is
// on ctx, or when the scope's deadline has passed with the caller still live
// (the cancellation then cannot come from the caller, which is still live).
// Any other error stays a backend error.
func (d ttftContextDeadline) expired(ctx context.Context, err error) bool {
	if d.scope == ttftTimeoutNone || d.parent == nil || d.parent.Err() != nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	return errors.Is(err, context.Canceled) && (d.timedOut(ctx) || !time.Now().Before(d.deadline))
}

// timedOut reports whether ctx was cancelled by this scope's TTFT deadline.
func (d ttftContextDeadline) timedOut(ctx context.Context) bool {
	return d.scope != ttftTimeoutNone && ctx != nil && errors.Is(context.Cause(ctx), errTTFTScopeExpired)
}

// reached reports whether a raced arm's first output arrived at or after its
// pre-commit TTFT bound while the race is still live. It is the winning-event
// analogue of expired: there is no provider error to classify, only the arm's
// own deadline and cause. A caller, A-leg or race cancellation that shares the
// scope is not a TTFT expiry and is left to its own path.
func (d ttftContextDeadline) reached(ctx context.Context) bool {
	if d.scope == ttftTimeoutNone || d.deadline.IsZero() {
		return false
	}
	if d.parent != nil && d.parent.Err() != nil {
		return false
	}
	return d.timedOut(ctx) || !time.Now().Before(d.deadline)
}

func (b *ttftBudget) scopedContext(parent context.Context, now time.Time, candidateKey string, leaf *time.Duration) (context.Context, context.CancelFunc, ttftContextDeadline) {
	if parent == nil {
		return parent, func() {}, ttftContextDeadline{}
	}
	dl, scope, ok := b.deadline(now, candidateKey, leaf)
	if !ok {
		return parent, func() {}, ttftContextDeadline{}
	}
	ctx, cancel := context.WithDeadlineCause(parent, dl, errTTFTScopeExpired)
	return ctx, cancel, ttftContextDeadline{scope: scope, deadline: dl, parent: parent}
}

// transportContext returns the context a backend open and its stream transport
// run under. It descends from parent and is cancelled with the TTFT cause if
// the scope context ttft ends before the budget commits. The commit releases
// the link and calls release, which ends the scope's own timer, so a committed
// stream keeps its transport past the budget. Callers pass it only when a TTFT
// scope is active.
func (b *ttftBudget) transportContext(parent, ttft context.Context, release context.CancelFunc) context.Context {
	ctx, cancel := context.WithCancelCause(parent)
	fire := func() {
		// Only the scope's own expiry cancels through this link. A caller,
		// A-leg or request-deadline cancellation that shares the scope already
		// reaches ctx through its own parent chain, and that chain keeps the
		// real cause instead of relabelling it a TTFT expiry.
		if !ttftScopeExpired(ttft) {
			return
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		if !b.done {
			cancel(errTTFTScopeExpired)
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.done {
		stop := context.AfterFunc(ttft, fire)
		b.armed = append(b.armed, func() {
			disarmTTFTLink(ttft, stop, cancel)
			release()
		})
	}
	return ctx
}

// ttftScopeExpired reports the scope's own deadline expiry. Both pre-commit
// links use it so a caller, A-leg or request-deadline cancellation that shares
// the scope never surfaces as a TTFT expiry on the provider view.
func ttftScopeExpired(scope context.Context) bool {
	return scope != nil && errors.Is(context.Cause(scope), errTTFTScopeExpired)
}

// disarmTTFTLink stops a pending pre-commit TTFT watcher at commit. The
// callback may already have missed the commit flag, or stop may prevent it
// from running at all; if the scope expired before the commit, apply the
// expiry here so a first output arriving just after the deadline cannot
// rescue the attempt. The caller holds ttftBudget.mu, exactly like the armed
// callbacks it runs.
func disarmTTFTLink(scope context.Context, stop func() bool, cancel context.CancelCauseFunc) {
	if stop != nil {
		stop()
	}
	if cancel != nil && errors.Is(context.Cause(scope), errTTFTScopeExpired) {
		cancel(errTTFTScopeExpired)
	}
}

func ttftFailure(scope ttftTimeoutScope, candidateKey string) error {
	return &aipapi.UpstreamFailureError{
		Phase:        aipapi.PhasePreOutput,
		Recoverable:  scope == ttftTimeoutLeaf,
		Reason:       ttftAttemptReason(scope),
		CandidateKey: candidateKey,
	}
}

func ttftAttemptReason(scope ttftTimeoutScope) string {
	switch scope {
	case ttftTimeoutLeaf:
		return "leaf ttft timeout"
	case ttftTimeoutGlobal:
		return "global ttft timeout"
	default:
		return "ttft timeout"
	}
}
