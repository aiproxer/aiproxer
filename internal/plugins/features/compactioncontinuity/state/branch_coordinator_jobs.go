package state

import (
	"context"
	"fmt"
	"strings"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/auxiliary"
)

// CommitCapsuleForJob applies a revision only if the pending job and parent
// binding still match, preventing late child results from moving branches.
func (c *BranchCoordinator) CommitCapsuleForJob(ctx context.Context, key BranchSelector, jobID auxiliary.JobID, branchBinding string, expectedRevision uint64, capsule []byte, digest [32]byte, sourceHighWatermark string) (BranchState, error) {
	if _, err := c.ValidatePendingJob(ctx, key, jobID); err != nil {
		return BranchState{}, err
	}
	if branchBinding != key.branchCapture().Binding() {
		return BranchState{}, ErrBranchMismatch
	}
	return c.mergeCapsule(ctx, key, jobID, branchBinding, expectedRevision, capsule, digest, sourceHighWatermark)
}

// MergeCapsule validates pending job ownership and commits a late result as a
// new revision. Raw result ownership is outside this coordinator.
func (c *BranchCoordinator) MergeCapsule(ctx context.Context, key BranchSelector, jobID auxiliary.JobID, branchBinding string, baseRevision uint64, capsule []byte, digest [32]byte) (BranchState, error) {
	return c.mergeCapsule(ctx, key, jobID, branchBinding, baseRevision, capsule, digest, "")
}

func (c *BranchCoordinator) mergeCapsule(ctx context.Context, key BranchSelector, jobID auxiliary.JobID, branchBinding string, baseRevision uint64, capsule []byte, digest [32]byte, sourceHighWatermark string) (BranchState, error) {
	if c == nil {
		return BranchState{}, ErrBranchNotFound
	}
	captured := key.branchCapture()
	binding, err := BranchBinding(captured.key)
	if err != nil {
		return BranchState{}, err
	}
	if strings.TrimSpace(branchBinding) == "" || branchBinding != binding {
		return BranchState{}, ErrBranchMismatch
	}
	if len(capsule) > c.maxCapsuleBytes {
		return BranchState{}, fmt.Errorf("%w: capsule bytes=%d max=%d", ErrStateTooLarge, len(capsule), c.maxCapsuleBytes)
	}
	return c.mutate(ctx, captured, binding, "merge", ErrBranchNotFound, func(state *BranchState) (bool, error) {
		if state.PendingJobID == "" || state.PendingJobID != jobID || state.PendingJobBranchBinding != binding {
			return false, ErrPendingJobMismatch
		}
		if state.PendingJobTargetRevision != baseRevision {
			return false, fmt.Errorf("%w: target revision %d, base %d", ErrRevisionConflict, state.PendingJobTargetRevision, baseRevision)
		}
		if state.Revision != baseRevision {
			return false, fmt.Errorf("%w: have %d, want %d", ErrRevisionConflict, state.Revision, baseRevision)
		}
		state.Revision++
		state.CapsuleJSON = cloneBytes(capsule)
		state.CapsuleDigest = digest
		if strings.TrimSpace(sourceHighWatermark) != "" {
			state.SourceHighWatermark = strings.TrimSpace(sourceHighWatermark)
		}
		state.PendingJobID = ""
		state.PendingJobTargetRevision = 0
		state.PendingJobBranchBinding = ""
		return true, nil
	})
}

// RecordPendingJob binds a committed background job to the captured parent.
func (c *BranchCoordinator) RecordPendingJob(ctx context.Context, key BranchSelector, jobID auxiliary.JobID, targetRevision uint64) (BranchState, error) {
	if strings.TrimSpace(string(jobID)) == "" {
		return BranchState{}, ErrPendingJobMismatch
	}
	captured := key.branchCapture()
	binding, err := BranchBinding(captured.key)
	if err != nil {
		return BranchState{}, err
	}
	return c.mutate(ctx, captured, binding, "pending job", ErrBranchNotFound, func(state *BranchState) (bool, error) {
		if state.PendingJobID != "" {
			if state.PendingJobID == jobID && state.PendingJobTargetRevision == targetRevision && state.PendingJobBranchBinding == binding {
				return false, nil
			}
			return false, ErrPendingJobMismatch
		}
		if targetRevision > state.Revision {
			return false, ErrRevisionConflict
		}
		state.PendingJobID = jobID
		state.PendingJobTargetRevision = targetRevision
		state.PendingJobBranchBinding = binding
		return true, nil
	})
}

// ValidatePendingJob is the common guard for Await, merge, revision, and
// reinjection paths. It never accepts a child A-leg as a lookup key.
func (c *BranchCoordinator) ValidatePendingJob(_ context.Context, key BranchSelector, jobID auxiliary.JobID) (BranchState, error) {
	captured := key.branchCapture()
	binding, err := BranchBinding(captured.key)
	if err != nil {
		return BranchState{}, err
	}
	state, ok, err := c.lookupState(captured, binding)
	if err != nil {
		return BranchState{}, err
	}
	if !ok {
		if c.hasSiblingBranch(captured.key) {
			return BranchState{}, ErrBranchMismatch
		}
		return BranchState{}, ErrPendingJobMismatch
	}
	if state.PendingJobID == "" || state.PendingJobID != jobID || state.PendingJobBranchBinding != binding {
		return BranchState{}, ErrPendingJobMismatch
	}
	return state, nil
}

// ValidatePendingJobBinding adds the opaque branch-binding check used around
// scheduler Await. No external call is made while coordinator state is held.
func (c *BranchCoordinator) ValidatePendingJobBinding(ctx context.Context, key BranchSelector, jobID auxiliary.JobID, branchBinding string) (BranchState, error) {
	captured := key.branchCapture()
	binding, err := BranchBinding(captured.key)
	if err != nil {
		return BranchState{}, err
	}
	if branchBinding != binding {
		return BranchState{}, ErrBranchMismatch
	}
	return c.ValidatePendingJob(ctx, key, jobID)
}

// A sibling is only diagnostic. Its binding cannot authorize pending work.
func (c *BranchCoordinator) hasSiblingBranch(key BranchKey) bool {
	key = normalizeBranchKey(key)
	if c.registry != nil {
		return c.registry.hasSiblingBranch(key)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cleanupLocked(c.now())
	for _, entry := range c.entries {
		if siblingBranch(key, normalizeBranchKey(entry.Key)) {
			return true
		}
	}
	return false
}

func siblingBranch(key, other BranchKey) bool {
	return other.AuthoritativeSessionID == key.AuthoritativeSessionID &&
		other.PrincipalPartition == key.PrincipalPartition && other.ALegID != key.ALegID
}
