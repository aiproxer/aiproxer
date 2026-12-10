package runtimebundle

import (
	"context"
	"errors"
	"time"

	"github.com/aiproxer/aiproxer/internal/infra/adminblocks"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
)

func (h *Host) TerminateSession(ctx context.Context, id, reason string, ttl time.Duration) (leglifecycle.TerminationResult, error) {
	return h.TerminateSessionQualified(ctx, leglifecycle.SessionBlockKey{ALegID: id}, reason, ttl)
}

func (h *Host) TerminateSessionQualified(ctx context.Context, key leglifecycle.SessionBlockKey, reason string, ttl time.Duration) (leglifecycle.TerminationResult, error) {
	if h == nil || h.process == nil {
		return leglifecycle.TerminationResult{}, nil
	}
	if h.process.AdminBlocks == nil {
		return h.process.ALegLifecycle.TerminateSessionQualified(ctx, key, reason, ttl)
	}
	b := h.process.AdminBlocks
	done, err := b.begin()
	if err != nil {
		return leglifecycle.TerminationResult{}, leglifecycle.ErrSessionBlockUnavailable
	}
	defer done()
	return h.process.ALegLifecycle.TerminateSessionQualifiedDurable(ctx, key, reason, ttl, b)
}

func (h *Host) SessionBlocks() []leglifecycle.SessionBlock {
	if h == nil || h.process == nil {
		return []leglifecycle.SessionBlock{}
	}
	return h.process.ALegLifecycle.SessionBlocks()
}

func (b *adminBlockMutations) CommitSessionBlock(ctx context.Context, rule leglifecycle.SessionBlock) (int64, []leglifecycle.SessionBlock, error) {
	stored := adminblocks.Rule{Kind: adminblocks.Session, Key: rule.ALegID, Qualifier: rule.Qualifier, Reason: rule.Reason}
	if rule.ExpiresAt != nil {
		stored.ExpiresAt = *rule.ExpiresAt
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	snapshot, err := b.repository.Put(ctx, b.scope, stored, time.Now())
	if errors.Is(err, adminblocks.ErrCapacity) {
		return 0, nil, leglifecycle.ErrSessionBlockCapacity
	}
	if err != nil {
		return 0, nil, leglifecycle.ErrSessionBlockUnavailable
	}
	blocks, err := sessionSnapshot(snapshot)
	return snapshot.Revision, blocks, err
}

func sessionSnapshot(snapshot adminblocks.Snapshot) ([]leglifecycle.SessionBlock, error) {
	if snapshot.Kind != adminblocks.Session {
		return nil, leglifecycle.ErrSessionBlockUnavailable
	}
	blocks := make([]leglifecycle.SessionBlock, 0, len(snapshot.Rules))
	for _, stored := range snapshot.Rules {
		if stored.Kind != adminblocks.Session || !stored.Qualifier.Valid() {
			return nil, leglifecycle.ErrSessionBlockUnavailable
		}
		block := leglifecycle.SessionBlock{ALegID: stored.Key, Qualifier: stored.Qualifier, Reason: stored.Reason}
		if !stored.ExpiresAt.IsZero() {
			expiry := stored.ExpiresAt
			block.ExpiresAt = &expiry
		}
		blocks = append(blocks, block)
	}
	return blocks, nil
}

func (h *Host) DeleteSessionBlock(ctx context.Context, id string) (bool, error) {
	return h.DeleteSessionBlockQualified(ctx, leglifecycle.SessionBlockKey{ALegID: id})
}

func (h *Host) DeleteSessionBlockQualified(ctx context.Context, key leglifecycle.SessionBlockKey) (bool, error) {
	if h == nil || h.process == nil {
		return false, nil
	}
	if h.process.AdminBlocks == nil {
		return h.process.ALegLifecycle.RemoveSessionBlockQualified(key), nil
	}
	b := h.process.AdminBlocks
	done, err := b.begin()
	if err != nil {
		return false, leglifecycle.ErrSessionBlockUnavailable
	}
	defer done()
	return h.process.ALegLifecycle.DeleteSessionBlockQualifiedDurable(ctx, key, b)
}

func (b *adminBlockMutations) DeleteSessionBlock(ctx context.Context, key leglifecycle.SessionBlockKey) (int64, []leglifecycle.SessionBlock, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	result, err := b.repository.DeleteQualified(ctx, b.scope, adminblocks.Session, key.ALegID, key.Qualifier, time.Now())
	if err != nil {
		return 0, nil, false, leglifecycle.ErrSessionBlockUnavailable
	}
	blocks, err := sessionSnapshot(result.Snapshot)
	return result.Snapshot.Revision, blocks, result.Found, err
}

func (h *Host) RemoveSessionBlockQualified(key leglifecycle.SessionBlockKey) bool {
	found, err := h.DeleteSessionBlockQualified(context.Background(), key)
	return err == nil && found
}

func (h *Host) RemoveSessionBlock(id string) bool {
	if h == nil || h.process == nil {
		return false
	}
	found, err := h.DeleteSessionBlock(context.Background(), id)
	return err == nil && found
}
