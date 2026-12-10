package runtime

import (
	"context"
	"reflect"
	"sync"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
)

// operatorRecvContext reuses one wake binding per stable caller and attempt.
type operatorRecvContext struct {
	mu      sync.Mutex
	parent  context.Context
	derived context.Context
	cancel  context.CancelFunc
	stop    func() bool
	owner   operatorWakeOwner
	permit  *leglifecycle.LaunchPermit
	closed  bool
}

// bind derives the receive context from the A-leg scope's operator marker.
func (o *operatorRecvContext) bind(parent context.Context, scope *leglifecycle.ALeg, permits ...*leglifecycle.LaunchPermit) context.Context {
	var permit *leglifecycle.LaunchPermit
	if len(permits) > 0 {
		permit = permits[0]
	}
	if scope == nil && permit == nil {
		return parent
	}
	return o.bindOwner(parent, scope, permit)
}

// bindObservation derives the receive context from a scope-less local
// observation's own operator marker.
func (o *operatorRecvContext) bindObservation(parent context.Context, obs *leglifecycle.LiveObservation) context.Context {
	if obs == nil {
		return parent
	}
	return o.bindOwner(parent, obs)
}

// operatorWakeOwner is implemented by both the A-leg scope and the live
// observation, so one cache serves the scoped and local receive paths.
type operatorWakeOwner interface {
	OnOperatorTermination(func()) func() bool
}

func (o *operatorRecvContext) bindOwner(parent context.Context, owner operatorWakeOwner, permits ...*leglifecycle.LaunchPermit) context.Context {
	var permit *leglifecycle.LaunchPermit
	if len(permits) > 0 {
		permit = permits[0]
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		ctx, cancel := context.WithCancel(parent)
		cancel()
		return ctx
	}
	if o.derived != nil && reflect.TypeOf(parent).Comparable() && parent == o.parent && owner == o.owner && permit == o.permit {
		return o.derived
	}
	o.releaseLocked()
	o.parent = parent
	derived, cancel := context.WithCancel(parent)
	o.derived, o.cancel = derived, cancel
	o.owner, o.permit = owner, permit
	stopOwner := owner.OnOperatorTermination(cancel)
	stopEntry := permit.OnOperatorTermination(cancel)
	o.stop = func() bool {
		ownerStopped := stopOwner()
		entryStopped := stopEntry()
		return ownerStopped && entryStopped
	}
	return o.derived
}

func (o *operatorRecvContext) releaseLocked() {
	if o.stop != nil {
		o.stop()
		o.stop = nil
	}
	if o.cancel != nil {
		o.cancel()
		o.cancel = nil
	}
	o.derived = nil
	o.parent = nil
	o.owner = nil
	o.permit = nil
}

func (o *operatorRecvContext) close() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.closed = true
	o.releaseLocked()
}
