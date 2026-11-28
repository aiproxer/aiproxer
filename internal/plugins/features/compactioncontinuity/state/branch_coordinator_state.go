package state

import (
	"context"
	"fmt"
	"sort"
	"time"

	aipstate "github.com/aiproxer/aiproxer/pkg/aipsdk/state"
)

func (cfg Config) withDefaults() Config {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.MaxEntries <= 0 {
		cfg.MaxEntries = DefaultMaxEntries
	}
	if cfg.MaxPreviewIntents <= 0 {
		cfg.MaxPreviewIntents = DefaultMaxPreviewIntents
	}
	if cfg.TTL <= 0 {
		cfg.TTL = DefaultTTL
	}
	if cfg.MaxCapsuleBytes <= 0 {
		cfg.MaxCapsuleBytes = DefaultMaxCapsuleBytes
	}
	if cfg.MaxSourceBytes <= 0 {
		cfg.MaxSourceBytes = DefaultMaxSourceBytes
	}
	return cfg
}

// NewBranchCoordinator constructs the process-owned coordinator.
func NewBranchCoordinator(ctx context.Context, cfg Config) (*BranchCoordinator, error) {
	c := branchCoordinator(cfg)
	c.entries = make(map[string]branchEntry)
	if err := c.load(ctx); err != nil {
		return nil, err
	}
	return c, nil
}

// ExactStateLookup reads one value and its absolute deadline from the paired store.
type ExactStateLookup func(context.Context, aipstate.Scope, string, string, any) (bool, time.Time, error)

// NewSelectedBranchCoordinator opens the selected registry under exclusive ownership.
// A successful v1 switch relinquishes the old writer even if the caller stops afterward.
func NewSelectedBranchCoordinator(ctx context.Context, cfg Config, lookup ExactStateLookup) (*BranchCoordinator, error) {
	if lookup == nil {
		return nil, fmt.Errorf("%w: missing exact selector lookup", ErrInvalidState)
	}
	readExact := func(ctx context.Context, out any) (bool, time.Time, error) {
		return lookup(ctx, aipstate.ScopeGlobal, stateNamespace, stateKey, out)
	}
	return newRegistryCoordinator(ctx, cfg, readExact, true)
}

// NewV2BranchCoordinator exclusively opens the selected v2 registry in the paired store.
func NewV2BranchCoordinator(ctx context.Context, cfg Config, readExact func(context.Context, any) (bool, time.Time, error)) (*BranchCoordinator, error) {
	return newRegistryCoordinator(ctx, cfg, readExact, false)
}

func newRegistryCoordinator(ctx context.Context, cfg Config, readExact func(context.Context, any) (bool, time.Time, error), importLegacy bool) (*BranchCoordinator, error) {
	selected, err := readSelectedRegistry(ctx, cfg, readExact, importLegacy)
	if err != nil {
		return nil, err
	}
	c := branchCoordinator(cfg)
	c.registry = newBranchRegistry(cfg, selected)
	return c, nil
}

func branchCoordinator(cfg Config) *BranchCoordinator {
	cfg = cfg.withDefaults()
	return &BranchCoordinator{
		store:             cfg.Store,
		now:               cfg.Now,
		maxEntries:        cfg.MaxEntries,
		maxPreviewIntents: cfg.MaxPreviewIntents,
		ttl:               cfg.TTL,
		maxCapsuleBytes:   cfg.MaxCapsuleBytes,
		maxSourceBytes:    cfg.MaxSourceBytes,
	}
}

func (c *BranchCoordinator) load(ctx context.Context) error {
	if c == nil || c.store == nil {
		return nil
	}
	var raw persistedState
	found, err := c.store.Get(ctx, aipstate.ScopeGlobal, stateNamespace, stateKey, &raw)
	if err != nil {
		return fmt.Errorf("%w: load: %w", ErrInvalidState, err)
	}
	if !found {
		return nil
	}
	if raw.Version != stateVersion || len(raw.Entries) > c.maxEntries {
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
			c.lastIncarnation++
			entry.incarnation = c.lastIncarnation
			c.entries[entry.Key.Binding()] = cloneBranchEntry(entry)
		}
	}
	if c.previewIntentCountLocked() > c.maxPreviewIntents {
		return fmt.Errorf("%w: persisted intents exceed bound", ErrInvalidState)
	}
	return nil
}

func (c *BranchCoordinator) persist(ctx context.Context, entries map[string]branchEntry) error {
	if c.store == nil {
		return nil
	}
	list := make([]branchEntry, 0, len(entries))
	for _, entry := range entries {
		list = append(list, cloneBranchEntry(entry))
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].Key.Binding() < list[j].Key.Binding()
	})
	return c.store.Put(ctx, aipstate.ScopeGlobal, stateNamespace, stateKey, persistedState{Version: stateVersion, Entries: list}, c.ttl)
}

func (c *BranchCoordinator) cleanupLocked(now time.Time) {
	for binding, entry := range c.entries {
		if !entry.ExpiresAt.IsZero() && !entry.ExpiresAt.After(now) {
			delete(c.entries, binding)
		}
	}
}

func (c *BranchCoordinator) cloneEntriesLocked() map[string]branchEntry {
	out := make(map[string]branchEntry, len(c.entries))
	for binding, entry := range c.entries {
		out[binding] = cloneBranchEntry(entry)
	}
	return out
}

// Capture records the parent branch before detached child creation. It is
// idempotent for an existing non-expired branch.
func (c *BranchCoordinator) Capture(ctx context.Context, key BranchKey) (string, error) {
	captured, err := c.CaptureBranch(ctx, key)
	return captured.Binding(), err
}

// CaptureBranch records the trusted key and returns authority for its exact incarnation.
func (c *BranchCoordinator) CaptureBranch(ctx context.Context, key BranchKey) (CapturedBranch, error) {
	if c == nil {
		return CapturedBranch{}, ErrBranchNotFound
	}
	if c.registry != nil {
		handle, err := c.registry.capture(ctx, key)
		if err != nil {
			return CapturedBranch{}, err
		}
		return CapturedBranch{owner: c, key: normalizeBranchKey(key), target: handle}, nil
	}
	binding, err := BranchBinding(key)
	if err != nil {
		return CapturedBranch{}, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cleanupLocked(c.now())
	if entry, ok := c.entries[binding]; ok {
		return CapturedBranch{owner: c, key: entry.Key, incarnation: entry.incarnation}, nil
	}
	if len(c.entries) >= c.maxEntries {
		return CapturedBranch{}, ErrBranchLimit
	}
	now := c.now()
	c.lastIncarnation++
	entry := branchEntry{
		Key: normalizeBranchKey(key), State: BranchState{UpdatedAt: now},
		ExpiresAt: now.Add(c.ttl), incarnation: c.lastIncarnation,
	}
	next := c.cloneEntriesLocked()
	next[binding] = entry
	if err := c.persist(ctx, next); err != nil {
		return CapturedBranch{}, fmt.Errorf("compactioncontinuity: persist capture: %w", err)
	}
	c.entries = next
	return CapturedBranch{owner: c, key: entry.Key, incarnation: entry.incarnation}, nil
}

// Snapshot returns a defensive copy of state for the captured parent branch.
func (c *BranchCoordinator) Snapshot(_ context.Context, branch BranchSelector) (BranchState, bool, error) {
	if c == nil {
		return BranchState{}, false, ErrBranchNotFound
	}
	captured := branch.branchCapture()
	binding, err := BranchBinding(captured.key)
	if err != nil {
		return BranchState{}, false, err
	}
	return c.lookupState(captured, binding)
}

// Retire removes a branch and its pending state, used for explicit reset/new
// A-leg replacement. It does not cancel external background work.
func (c *BranchCoordinator) Retire(ctx context.Context, branch BranchSelector) error {
	captured := branch.branchCapture()
	binding, err := BranchBinding(captured.key)
	if err != nil {
		return err
	}
	if captured.owner != nil && captured.owner != c {
		return ErrStaleBranchCapture
	}
	if c.registry != nil {
		err := c.registry.retire(ctx, c.targetCapture(captured, binding))
		if missingRegistryTarget(err) {
			if captured.owner != nil {
				return ErrStaleBranchCapture
			}
			return nil
		}
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cleanupLocked(c.now())
	entry, ok := c.entries[binding]
	if captured.owner != nil && (!ok || entry.incarnation != captured.incarnation) {
		return ErrStaleBranchCapture
	}
	if !ok {
		return nil
	}
	next := c.cloneEntriesLocked()
	delete(next, binding)
	if err := c.persist(ctx, next); err != nil {
		return fmt.Errorf("compactioncontinuity: persist retire: %w", err)
	}
	c.entries = next
	return nil
}

// Each operation selects the same change for both formats. A v2 coordinator
// only publishes it through the captured target's slot transaction.
func (c *BranchCoordinator) mutate(ctx context.Context, captured CapturedBranch, binding, operation string, missing error, change func(*BranchState) (bool, error)) (BranchState, error) {
	if captured.owner != nil && captured.owner != c {
		return BranchState{}, ErrStaleBranchCapture
	}
	apply := func(entry *branchEntry) (bool, error) {
		changed, err := change(&entry.State)
		if changed && err == nil {
			entry.State.UpdatedAt = c.now()
			entry.ExpiresAt = entry.State.UpdatedAt.Add(c.ttl)
		}
		return changed, err
	}
	if c.registry != nil {
		entry, err := c.registry.change(ctx, c.targetCapture(captured, binding), apply)
		if missingRegistryTarget(err) {
			if captured.owner != nil {
				return BranchState{}, ErrStaleBranchCapture
			}
			return BranchState{}, missing
		}
		return entry.State, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.cleanupLocked(c.now())
	entry, ok := c.entries[binding]
	if captured.owner != nil && (!ok || entry.incarnation != captured.incarnation) {
		return BranchState{}, ErrStaleBranchCapture
	}
	if !ok {
		return BranchState{}, missing
	}
	hadIntent := entry.State.PendingPreviewIntent != nil
	changed, err := apply(&entry)
	if err != nil {
		return BranchState{}, err
	}
	if !changed {
		return cloneBranchState(entry.State), nil
	}
	if !hadIntent && entry.State.PendingPreviewIntent != nil && c.previewIntentCountLocked() >= c.maxPreviewIntents {
		return BranchState{}, ErrPreviewIntentLimit
	}
	next := c.cloneEntriesLocked()
	next[binding] = entry
	if err := c.persist(ctx, next); err != nil {
		return BranchState{}, fmt.Errorf("compactioncontinuity: persist %s: %w", operation, err)
	}
	c.entries = next
	return cloneBranchState(entry.State), nil
}

func (c *BranchCoordinator) lookupState(captured CapturedBranch, binding string) (BranchState, bool, error) {
	if captured.owner != nil && captured.owner != c {
		return BranchState{}, false, ErrStaleBranchCapture
	}
	if c.registry != nil {
		entry, err := c.registry.snapshot(c.targetCapture(captured, binding))
		if captured.owner != nil && missingRegistryTarget(err) {
			return BranchState{}, false, ErrStaleBranchCapture
		}
		return entry.State, err == nil, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cleanupLocked(c.now())
	entry, ok := c.entries[binding]
	if captured.owner != nil && (!ok || entry.incarnation != captured.incarnation) {
		return BranchState{}, false, ErrStaleBranchCapture
	}
	return cloneBranchState(entry.State), ok, nil
}

func (c *BranchCoordinator) targetCapture(captured CapturedBranch, binding string) branchCapture {
	if captured.owner != nil {
		return captured.target
	}
	return c.registry.currentHandle(binding)
}

// WithCurrentCapture runs the bounded retained-job disposal only while its
// captured branch still has authority. The callback must not call the coordinator.
func (c *BranchCoordinator) WithCurrentCapture(captured CapturedBranch, dispose func()) error {
	if c == nil || captured.owner != c {
		return ErrStaleBranchCapture
	}
	if c.registry != nil {
		target, err := c.registry.lockTarget(captured.target, true)
		if err != nil {
			return ErrStaleBranchCapture
		}
		defer c.registry.unlockWrite(target)
		dispose()
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[captured.Binding()]
	if !ok || entry.incarnation != captured.incarnation || !entry.ExpiresAt.After(c.now()) {
		return ErrStaleBranchCapture
	}
	dispose()
	return nil
}

func missingRegistryTarget(err error) bool {
	return err == ErrBranchNotFound || err == ErrBranchMismatch
}
