package leglifecycle

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"golang.org/x/sync/errgroup"
)

// OnOperatorTermination binds a wake-up to the existing scope's operator marker.
// The callback is never invoked for ordinary client cancellation.
func (a *ALeg) OnOperatorTermination(wake func()) func() bool {
	if a == nil || a.aLegLifecycle == nil {
		return func() bool { return true }
	}
	if a.observation == nil {
		return onOperatorTermination(a.operatorContext, wake)
	}
	var once sync.Once
	notify := func() { once.Do(wake) }
	stopScope := onOperatorTermination(a.operatorContext, notify)
	stopExecution := onOperatorTermination(a.observation.operatorContext, notify)
	return func() bool {
		scopeStopped := stopScope()
		executionStopped := stopExecution()
		return scopeStopped && executionStopped
	}
}

// OnOperatorTermination wakes a local observation's receiver. A scoped
// observation delegates to its shared cancellation authority.
func (o *LiveObservation) OnOperatorTermination(wake func()) func() bool {
	if o == nil {
		return func() bool { return true }
	}
	if o.scope != nil {
		return (&ALeg{aLegLifecycle: o.scope.aLegLifecycle, observation: o}).OnOperatorTermination(wake)
	}
	return onOperatorTermination(o.operatorContext, wake)
}

// Err reports operator termination of the observation's termination unit.
func (o *LiveObservation) Err() error {
	if o == nil {
		return nil
	}
	if o.operatorContext.Err() != nil {
		return ErrOperatorTerminated
	}
	if o.scope != nil {
		return o.scope.Err()
	}
	return nil
}

func onOperatorTermination(operator context.Context, wake func()) func() bool {
	if operator == nil {
		return func() bool { return true }
	}
	return context.AfterFunc(operator, func() { invokeOperatorWake(wake) })
}

func invokeOperatorWake(wake func()) {
	if err := safety.Call(safety.BoundaryWorker, "operator_termination_wake", func() error { wake(); return nil }); err != nil {
		slog.Error("operator termination wake failed", "error", err)
	}
}

// OperatorCancelCause is the fixed provider-facing cause; operator input never reaches it.
func OperatorCancelCause() CancelCause {
	return CancelCause{Kind: CancelExplicit, Detail: "operator_terminate"}
}

// TerminationResult identifies accepted termination units, not future calls
// sharing their lineage.
type TerminationResult struct {
	ALegIDs []string `json:"a_leg_ids"`
	BLegIDs []string `json:"b_leg_ids"`
	Scopes  int      `json:"scopes"`
	Partial bool     `json:"partial"`
}

// terminationUnit selects what an operator withdrawal withdraws.
type terminationUnit int

const (
	// unitLineage withdraws the shared A-leg cancellation authority, so every
	// execution of that ordinary A-leg ends together and counts once.
	unitLineage terminationUnit = iota
	// unitExecution withdraws only the matching observations. A sibling on the
	// same ordinary A-leg keeps its launches, B-legs and stream.
	unitExecution
)

// TerminateLineage withdraws every live execution of one A-leg lineage, which
// is what POST /calls/{id}/terminate targets. onAccept, when non-nil, runs once
// under the coordinator lock before the first unit is accepted, so a preceding
// admission decision and this withdrawal cannot interleave; an error refuses
// the whole operation and reports no accepted unit.
func (c *Coordinator) TerminateLineage(ctx context.Context, id string, onAccept func() error) (TerminationResult, error) {
	return c.terminate(ctx, func(row LiveCall) bool { return id != "" && row.ALegID == id }, unitLineage, onAccept)
}

// TerminateExecutions withdraws only the live executions an attribution
// predicate matches; unrelated siblings on the same ordinary A-leg keep
// running. It is the live-kill leg of the block and backend controls.
func (c *Coordinator) TerminateExecutions(ctx context.Context, match func(LiveCall) bool) (TerminationResult, error) {
	if match == nil {
		return TerminationResult{}, nil
	}
	return c.terminate(ctx, match, unitExecution, nil)
}

func (a *ALeg) observationTerminated() bool {
	return a.observation != nil && a.observation.operatorContext.Err() != nil
}

func (c *Coordinator) terminate(ctx context.Context, match func(LiveCall) bool, unit terminationUnit, accept func() error) (TerminationResult, error) {
	var result TerminationResult
	if c == nil || match == nil {
		return result, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	c.mu.Lock()
	result, cleanups, err := c.terminateLocked(match, unit, accept)
	c.mu.Unlock()
	if err != nil {
		return TerminationResult{}, err
	}
	return finishTermination(ctx, result, cleanups)
}

func (c *Coordinator) terminateLocked(match func(LiveCall) bool, unit terminationUnit, accept func() error) (TerminationResult, []func(context.Context) error, error) {
	var result TerminationResult
	var cleanups []func(context.Context) error
	// The admission decision is installed exactly once before the first accepted
	// unit; a refusal leaves nothing accepted.
	admit := func() error {
		if result.Scopes != 0 || accept == nil {
			return nil
		}
		return accept()
	}
	for o := range c.live {
		if o.operatorContext.Err() != nil {
			continue
		}
		row := LiveCall{ALegID: o.id, LiveFacts: o.facts}
		if o.scope == nil {
			if match(row) {
				if err := admit(); err != nil {
					return TerminationResult{}, nil, err
				}
				o.operatorCancel()
				result.Scopes++
				result.ALegIDs = append(result.ALegIDs, o.id)
			}
			continue
		}
		a := o.scope.aLegLifecycle
		a.mu.Lock()
		if a.canceled || a.ended {
			a.mu.Unlock()
			continue
		}
		// Match and mark under the same lock as bridge publication.
		row.BLegs = liveBLegsLocked(o, a)
		if !match(row) {
			a.mu.Unlock()
			continue
		}
		if err := admit(); err != nil {
			a.mu.Unlock()
			return TerminationResult{}, nil, err
		}
		result.Scopes++
		result.ALegIDs = append(result.ALegIDs, a.id)
		switch unit {
		case unitExecution:
			o.operatorCancel()
			var launches []context.CancelFunc
			var blegs []BLegAttempt
			for id, launch := range a.launches {
				if launch.facts.owner == o {
					result.BLegIDs = append(result.BLegIDs, id)
					launches = append(launches, launch.cancel)
					delete(a.launches, id)
				}
			}
			for id, leg := range a.blegs {
				if leg.facts.owner == o {
					result.BLegIDs = append(result.BLegIDs, id)
					blegs = append(blegs, leg.attempt)
					delete(a.blegs, id)
				}
			}
			result.Partial = result.Partial || len(launches) != 0
			cleanups = append(cleanups, func(ctx context.Context) error {
				return a.cleanupAttempts(ctx, OperatorCancelCause(), launches, blegs)
			})
		default:
			for id := range a.launches {
				result.BLegIDs = append(result.BLegIDs, id)
			}
			for id := range a.blegs {
				result.BLegIDs = append(result.BLegIDs, id)
			}
			// Pending opens still own late-return cleanup; do not claim it completed.
			result.Partial = result.Partial || len(a.launches) != 0
			a.operator = true
			cleanups = append(cleanups, a.markCanceledLocked(OperatorCancelCause()))
		}
		a.mu.Unlock()
	}
	return result, cleanups, nil
}

func finishTermination(ctx context.Context, result TerminationResult, cleanups []func(context.Context) error) (TerminationResult, error) {
	slices.Sort(result.ALegIDs)
	result.ALegIDs = slices.Compact(result.ALegIDs)
	slices.Sort(result.BLegIDs)
	result.BLegIDs = slices.Compact(result.BLegIDs)
	ctx = context.WithoutCancel(ctx)
	errs := make([]error, len(cleanups))
	var group errgroup.Group
	for i, cleanup := range cleanups {
		group.Go(func() error {
			return safety.Call(safety.BoundaryWorker, "operator_termination_cleanup", func() error {
				errs[i] = cleanup(ctx)
				return nil
			})
		})
	}
	err := errors.Join(group.Wait(), errors.Join(errs...))
	result.Partial = result.Partial || err != nil
	return result, err
}
