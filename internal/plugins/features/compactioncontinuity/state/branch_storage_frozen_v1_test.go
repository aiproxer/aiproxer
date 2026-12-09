package state

import (
	"context"
	"fmt"

	aipstate "github.com/aiproxer/aiproxer/pkg/aipsdk/state"
)

func task21FrozenReadV1(ctx context.Context, cfg Config) (int, error) {
	c := &BranchCoordinator{
		store: cfg.Store, now: cfg.Now, ttl: cfg.TTL,
		maxEntries: cfg.MaxEntries, maxPreviewIntents: cfg.MaxPreviewIntents,
		entries: make(map[string]branchEntry),
	}
	err := c.task21FrozenLoadV1(ctx)
	return len(c.entries), err
}

// Stock load at 84ce3886; only the function name and version/key references are frozen.
func (c *BranchCoordinator) task21FrozenLoadV1(ctx context.Context) error {
	if c == nil || c.store == nil {
		return nil
	}
	var raw persistedState
	found, err := c.store.Get(ctx, aipstate.ScopeGlobal, importV1Namespace, importV1Key, &raw)
	if err != nil {
		return fmt.Errorf("%w: load: %w", ErrInvalidState, err)
	}
	if !found {
		return nil
	}
	if raw.Version != 1 || len(raw.Entries) > c.maxEntries {
		return fmt.Errorf("%w: unsupported version or entry bound", ErrInvalidState)
	}
	for _, entry := range raw.Entries {
		if err := entry.Key.Validate(); err != nil || entry.Key.Binding() == "" {
			return fmt.Errorf("%w: branch entry: %v", ErrInvalidState, err)
		}
		if entry.ExpiresAt.IsZero() {
			entry.ExpiresAt = c.now().Add(c.ttl)
		}
		if entry.ExpiresAt.After(c.now()) {
			c.entries[entry.Key.Binding()] = cloneBranchEntry(entry)
		}
	}
	if c.previewIntentCountLocked() > c.maxPreviewIntents {
		return fmt.Errorf("%w: persisted intents exceed bound", ErrInvalidState)
	}
	return nil
}
