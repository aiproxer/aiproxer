package state

import (
	"context"
	"fmt"
	"strings"
)

// CommitCapsule commits an opaque capsule revision using compare-and-swap
// semantics. expectedRevision zero is valid only for an empty branch.
func (c *BranchCoordinator) CommitCapsule(ctx context.Context, key BranchSelector, expectedRevision uint64, capsule []byte, digest [32]byte, sourceHighWatermark string) (BranchState, error) {
	if c == nil {
		return BranchState{}, ErrBranchNotFound
	}
	captured := key.branchCapture()
	binding, err := BranchBinding(captured.key)
	if err != nil {
		return BranchState{}, err
	}
	if len(capsule) > c.maxCapsuleBytes {
		return BranchState{}, fmt.Errorf("%w: capsule bytes=%d max=%d", ErrStateTooLarge, len(capsule), c.maxCapsuleBytes)
	}
	return c.mutate(ctx, captured, binding, "capsule", ErrBranchNotFound, func(state *BranchState) (bool, error) {
		if state.Revision != expectedRevision {
			return false, fmt.Errorf("%w: have %d, want %d", ErrRevisionConflict, state.Revision, expectedRevision)
		}
		state.Revision++
		state.CapsuleJSON = cloneBytes(capsule)
		state.CapsuleDigest = digest
		state.SourceHighWatermark = strings.TrimSpace(sourceHighWatermark)
		return true, nil
	})
}

// CommitSource stores a bounded sanitized source snapshot on the post-open
// refresh path (RequestOpened, after the preview intent is bound). It does
// not advance the capsule revision, but still compare-checks the current
// revision. Pre-open preparation persists only the preview intent and the
// deterministic capsule with the prior watermark; that staged state stays
// TTL-bounded and inert until a successful open binds the preview intent;
// failed opens must never bind intents, submit billable jobs, or commit release watermarks (§571).
func (c *BranchCoordinator) CommitSource(ctx context.Context, key BranchSelector, expectedRevision uint64, source []byte, highWatermark string) (BranchState, error) {
	captured := key.branchCapture()
	binding, err := BranchBinding(captured.key)
	if err != nil {
		return BranchState{}, err
	}
	if len(source) > c.maxSourceBytes {
		return BranchState{}, fmt.Errorf("%w: source bytes=%d max=%d", ErrStateTooLarge, len(source), c.maxSourceBytes)
	}
	return c.mutate(ctx, captured, binding, "source", ErrBranchNotFound, func(state *BranchState) (bool, error) {
		if state.Revision != expectedRevision {
			return false, fmt.Errorf("%w: have %d, want %d", ErrRevisionConflict, state.Revision, expectedRevision)
		}
		state.SanitizedSourceJSON = cloneBytes(source)
		state.SourceHighWatermark = strings.TrimSpace(highWatermark)
		return true, nil
	})
}
