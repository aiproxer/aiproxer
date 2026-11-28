package state

import (
	"context"
	"strings"
)

// BindPreviewIntent consumes a non-billable intent after a successful primary
// Open and records its committed transaction identity.
func (c *BranchCoordinator) BindPreviewIntent(ctx context.Context, key BranchSelector, intentKey, transactionID string) (BranchState, error) {
	if strings.TrimSpace(transactionID) == "" {
		return BranchState{}, ErrInvalidTransaction
	}
	captured := key.branchCapture()
	binding, err := BranchBinding(captured.key)
	if err != nil {
		return BranchState{}, err
	}
	return c.mutate(ctx, captured, binding, "preview binding", ErrPreviewIntentMismatch, func(state *BranchState) (bool, error) {
		if state.PendingPreviewIntent == nil {
			return false, ErrPreviewIntentMismatch
		}
		if state.PendingPreviewIntent.Key != intentKey {
			return false, ErrPreviewIntentMismatch
		}
		state.LastCompactionTransaction = strings.TrimSpace(transactionID)
		state.PendingPreviewIntent = nil
		return true, nil
	})
}

func (c *BranchCoordinator) RecordPreviewIntent(ctx context.Context, key BranchSelector, intent PreviewIntent) (BranchState, error) {
	captured := key.branchCapture()
	binding, err := BranchBinding(captured.key)
	if err != nil {
		return BranchState{}, err
	}
	if strings.TrimSpace(intent.Key) == "" {
		return BranchState{}, ErrPreviewIntentMismatch
	}
	return c.mutate(ctx, captured, binding, "preview intent", ErrBranchNotFound, func(state *BranchState) (bool, error) {
		if state.PendingPreviewIntent != nil {
			old := state.PendingPreviewIntent
			if *old == intent {
				return false, nil
			}
			return false, ErrPreviewIntentMismatch
		}
		state.PendingPreviewIntent = &intent
		return true, nil
	})
}

func (c *BranchCoordinator) previewIntentCountLocked() int {
	count := 0
	for _, entry := range c.entries {
		if entry.State.PendingPreviewIntent != nil {
			count++
		}
	}
	return count
}
