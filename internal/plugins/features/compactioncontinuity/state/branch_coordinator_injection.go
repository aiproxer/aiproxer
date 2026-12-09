package state

import (
	"context"
	"strings"
)

func (c *BranchCoordinator) SetPendingInjection(ctx context.Context, key BranchSelector, target InjectionTarget) (BranchState, error) {
	captured := key.branchCapture()
	binding, err := BranchBinding(captured.key)
	if err != nil {
		return BranchState{}, err
	}
	if strings.TrimSpace(target.BoundaryKey) == "" || target.CapsuleRevision == 0 {
		return BranchState{}, ErrInjectionMismatch
	}
	return c.mutate(ctx, captured, binding, "pending injection", ErrBranchNotFound, func(state *BranchState) (bool, error) {
		if state.PendingJobID != "" && state.PendingJobBranchBinding != binding {
			return false, ErrPendingJobMismatch
		}
		if target.CapsuleRevision > state.Revision {
			return false, ErrRevisionConflict
		}
		if state.LastReleasedInjection != nil && *state.LastReleasedInjection == (InjectionWatermark{BranchBinding: binding, BoundaryKey: target.BoundaryKey, CapsuleRevision: target.CapsuleRevision}) {
			return false, ErrInjectionAlreadyReleased
		}
		if state.PendingInjection != nil && *state.PendingInjection == target {
			return false, nil
		}
		state.PendingInjection = &target
		return true, nil
	})
}

// ValidateInjection enforces branch and pending-target consistency before a
// caller mutates a canonical request.
func (c *BranchCoordinator) ValidateInjection(_ context.Context, key BranchSelector, target InjectionTarget) (BranchState, error) {
	captured := key.branchCapture()
	binding, err := BranchBinding(captured.key)
	if err != nil {
		return BranchState{}, err
	}
	state, ok, err := c.lookupState(captured, binding)
	if err != nil {
		return BranchState{}, err
	}
	if !ok || state.PendingInjection == nil || *state.PendingInjection != target {
		return BranchState{}, ErrInjectionMismatch
	}
	if state.LastReleasedInjection != nil && *state.LastReleasedInjection == (InjectionWatermark{BranchBinding: binding, BoundaryKey: target.BoundaryKey, CapsuleRevision: target.CapsuleRevision}) {
		return BranchState{}, ErrInjectionAlreadyReleased
	}
	return state, nil
}

// CommitReleasedInjection advances the durable compound watermark only after
// successful final client release. A pre-release validation/Open/abort path
// must leave PendingInjection untouched.
func (c *BranchCoordinator) CommitReleasedInjection(ctx context.Context, key BranchSelector, watermark InjectionWatermark) (BranchState, error) {
	captured := key.branchCapture()
	binding, err := BranchBinding(captured.key)
	if err != nil {
		return BranchState{}, err
	}
	if watermark.BranchBinding != binding {
		return BranchState{}, ErrBranchMismatch
	}
	return c.mutate(ctx, captured, binding, "release watermark", ErrInjectionMismatch, func(state *BranchState) (bool, error) {
		if state.PendingInjection == nil {
			return false, ErrInjectionMismatch
		}
		if *state.PendingInjection != (InjectionTarget{BoundaryKey: watermark.BoundaryKey, CapsuleRevision: watermark.CapsuleRevision}) {
			return false, ErrInjectionMismatch
		}
		wm := watermark
		state.LastReleasedInjection = &wm
		state.PendingInjection = nil
		return true, nil
	})
}
