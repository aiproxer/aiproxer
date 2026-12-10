package state

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"

	aipstate "github.com/aiproxer/aiproxer/pkg/aipsdk/state"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

type branchCapture struct {
	owner       *branchRegistry
	binding     string
	incarnation uint64
}

type registryTarget struct {
	gate  sync.Mutex
	entry branchEntry
	key   BranchKey

	binding     string
	incarnation uint64
	slot        int

	// The directory lock owns this metadata. Expiry reconciliation reads
	// it without waiting on target gates or touching committed payloads.
	deadline time.Time
	live     bool
	intent   bool
	writing  bool
}

type registrySlotOwner struct {
	binding   string
	claim     chan struct{}
	freeIndex int
}

type branchRegistry struct {
	cfg Config

	mu              sync.Mutex
	targets         map[string]*registryTarget
	physical        map[string]int
	slots           [registrySlotCount]registrySlotOwner
	free            []int
	lastIncarnation uint64
	live            int
	creating        int
	intents         int
	reservedIntents int
}

func newBranchRegistry(cfg Config, selected registrySelection) *branchRegistry {
	r := &branchRegistry{
		cfg:      cfg.withDefaults(),
		targets:  make(map[string]*registryTarget, len(selected.live)),
		physical: make(map[string]int, len(selected.live)+len(selected.expired)),
		free:     make([]int, 0, registrySlotCount-len(selected.live)),
	}
	var occupied [registrySlotCount]bool
	for _, record := range selected.live {
		state := record.State.BranchState
		state.CapsuleJSON, state.SanitizedSourceJSON = record.State.Capsule, record.State.Source
		target := &registryTarget{
			entry:   branchEntry{Key: record.Key, State: state, ExpiresAt: record.ExpiresAt},
			key:     record.Key,
			binding: record.Key.Binding(), incarnation: record.Incarnation, slot: record.slot,
			deadline: record.ExpiresAt, live: true, intent: state.PendingPreviewIntent != nil,
		}
		r.targets[target.binding] = target
		r.setPhysicalBindingLocked(target.slot, target.binding)
		r.live++
		if target.intent {
			r.intents++
		}
		r.lastIncarnation = max(r.lastIncarnation, record.Incarnation)
		occupied[target.slot] = true
	}
	for _, expired := range selected.expired {
		r.setPhysicalBindingLocked(expired.slot, expired.binding)
		r.lastIncarnation = max(r.lastIncarnation, expired.incarnation)
	}
	for i := registrySlotCount - 1; i >= 0; i-- {
		if !occupied[i] {
			r.freeSlotLocked(i)
		}
	}
	return r
}

func (r *branchRegistry) capture(ctx context.Context, key BranchKey) (branchCapture, error) {
	key = normalizeBranchKey(key)
	if !utf8.ValidString(key.AuthoritativeSessionID) || !utf8.ValidString(key.ALegID) || !utf8.ValidString(key.PrincipalPartition) {
		return branchCapture{}, ErrInvalidBranchKey
	}
	binding, err := BranchBinding(key)
	if err != nil {
		return branchCapture{}, err
	}
	for {
		now := r.cfg.Now()
		r.mu.Lock()
		target := r.targets[binding]
		if target == nil {
			if slot, occupied := r.physical[binding]; occupied && r.slots[slot].claim != nil {
				claim := r.slots[slot].claim
				r.mu.Unlock()
				select {
				case <-claim:
					continue
				case <-ctx.Done():
					return branchCapture{}, ctx.Err()
				}
			}
			target, err := r.claimLocked(key, binding, now)
			r.mu.Unlock()
			if err != nil {
				return branchCapture{}, err
			}
			return r.finishCapture(ctx, target)
		}
		r.mu.Unlock()

		target.gate.Lock()
		now = r.cfg.Now()
		r.mu.Lock()
		current := r.targets[binding] == target
		live := current && target.live && target.deadline.After(now)
		if current && !live {
			r.removeLocked(target)
		}
		r.mu.Unlock()
		target.gate.Unlock()
		if live {
			return r.handle(target), nil
		}
	}
}

func (r *branchRegistry) claimLocked(key BranchKey, binding string, now time.Time) (*registryTarget, error) {
	if r.live+r.creating >= r.cfg.MaxEntries || len(r.free) == 0 {
		r.reapExpiredLocked(now)
		if r.live+r.creating >= r.cfg.MaxEntries || len(r.free) == 0 {
			return nil, ErrBranchLimit
		}
	}
	if r.lastIncarnation == math.MaxUint64 {
		return nil, fmt.Errorf("%w: exhausted branch incarnations", ErrInvalidState)
	}
	r.lastIncarnation++
	deadline := now.Add(r.cfg.TTL)
	slot, assigned := r.physical[binding]
	if !assigned {
		slot = r.free[len(r.free)-1]
	}
	target := &registryTarget{
		entry:   branchEntry{Key: key, State: BranchState{UpdatedAt: now}, ExpiresAt: deadline},
		key:     key,
		binding: binding, incarnation: r.lastIncarnation, slot: slot,
		deadline: deadline, writing: true,
	}
	// This gate is private until the claim is registered.
	target.gate.Lock()
	r.takeFreeSlotLocked(slot)
	r.slots[slot].claim = make(chan struct{})
	r.targets[binding] = target
	r.creating++
	return target, nil
}

func (r *branchRegistry) finishCapture(ctx context.Context, target *registryTarget) (branchCapture, error) {
	defer target.gate.Unlock()
	record := makeRegistryBranch(target.entry, target.incarnation)
	err := r.writeSlot(ctx, target.slot, &record)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.creating--
	defer close(r.slots[target.slot].claim)
	r.slots[target.slot].claim = nil
	if err != nil {
		r.removeLocked(target)
		return branchCapture{}, err
	}
	r.setPhysicalBindingLocked(target.slot, target.binding)
	target.live, target.writing = true, false
	r.live++
	return r.handle(target), nil
}

func (r *branchRegistry) handle(target *registryTarget) branchCapture {
	return branchCapture{owner: r, binding: target.binding, incarnation: target.incarnation}
}

func (r *branchRegistry) currentHandle(binding string) branchCapture {
	r.mu.Lock()
	defer r.mu.Unlock()
	if target := r.targets[binding]; target != nil {
		return r.handle(target)
	}
	return branchCapture{owner: r, binding: binding}
}

func (r *branchRegistry) hasSiblingBranch(key BranchKey) bool {
	now := r.cfg.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, target := range r.targets {
		if target.live && target.deadline.After(now) && siblingBranch(key, target.key) {
			return true
		}
	}
	return false
}

func (r *branchRegistry) snapshot(handle branchCapture) (branchEntry, error) {
	target, err := r.lockTarget(handle, false)
	if err != nil {
		return branchEntry{}, err
	}
	defer target.gate.Unlock()
	return cloneBranchEntry(target.entry), nil
}

func (r *branchRegistry) update(ctx context.Context, handle branchCapture, revision uint64, change func(*branchEntry) (bool, error)) (branchEntry, error) {
	return r.change(ctx, handle, func(entry *branchEntry) (bool, error) {
		if entry.State.Revision != revision {
			return false, ErrRevisionConflict
		}
		return change(entry)
	})
}

func (r *branchRegistry) change(ctx context.Context, handle branchCapture, change func(*branchEntry) (bool, error)) (branchEntry, error) {
	target, err := r.lockTarget(handle, true)
	if err != nil {
		return branchEntry{}, err
	}
	defer r.unlockWrite(target)
	next := cloneBranchEntry(target.entry)
	changed, err := change(&next)
	if err != nil {
		return branchEntry{}, err
	}
	if !changed {
		return cloneBranchEntry(target.entry), nil
	}
	if err := r.commit(ctx, target, next); err != nil {
		return branchEntry{}, err
	}
	return cloneBranchEntry(next), nil
}

func (r *branchRegistry) commit(ctx context.Context, target *registryTarget, next branchEntry) error {
	if next.Key != target.entry.Key || next.ExpiresAt.IsZero() || !validRegistryIdentity(target.binding, next.State) {
		return ErrInvalidState
	}
	if len(next.State.CapsuleJSON) > r.cfg.MaxCapsuleBytes || len(next.State.SanitizedSourceJSON) > r.cfg.MaxSourceBytes {
		return ErrStateTooLarge
	}
	if !validRegistryPayload(next.State.CapsuleJSON) || !validRegistryPayload(next.State.SanitizedSourceJSON) ||
		!validRegistryStateStrings(next.State) {
		return ErrInvalidState
	}
	intent := next.State.PendingPreviewIntent != nil
	reserve := intent && !target.intent
	if reserve && !r.reserveIntent() {
		return ErrPreviewIntentLimit
	}
	record := makeRegistryBranch(next, target.incarnation)
	err := r.writeSlot(ctx, target.slot, &record)
	r.mu.Lock()
	defer r.mu.Unlock()
	if reserve {
		r.reservedIntents--
	}
	if err != nil {
		return err
	}
	if intent != target.intent {
		if intent {
			r.intents++
		} else {
			r.intents--
		}
	}
	target.entry, target.deadline, target.intent = next, next.ExpiresAt, intent
	return nil
}

func (r *branchRegistry) reserveIntent() bool {
	now := r.cfg.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.intents+r.reservedIntents >= r.cfg.MaxPreviewIntents {
		r.reapExpiredLocked(now)
		if r.intents+r.reservedIntents >= r.cfg.MaxPreviewIntents {
			return false
		}
	}
	r.reservedIntents++
	return true
}

func (r *branchRegistry) retire(ctx context.Context, handle branchCapture) error {
	target, err := r.lockTarget(handle, true)
	if err != nil {
		return err
	}
	defer r.unlockWrite(target)
	if err := r.writeSlot(ctx, target.slot, nil); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.setPhysicalBindingLocked(target.slot, "")
	r.removeLocked(target)
	return nil
}

func (r *branchRegistry) lockTarget(handle branchCapture, writing bool) (*registryTarget, error) {
	if handle.owner != r {
		return nil, ErrBranchMismatch
	}
	r.mu.Lock()
	target := r.targets[handle.binding]
	r.mu.Unlock()
	if target == nil {
		return nil, ErrBranchNotFound
	}

	target.gate.Lock()
	now := r.cfg.Now()
	r.mu.Lock()
	if r.targets[handle.binding] != target || !target.live || !target.deadline.After(now) {
		r.mu.Unlock()
		target.gate.Unlock()
		return nil, ErrBranchNotFound
	}
	if target.incarnation != handle.incarnation {
		r.mu.Unlock()
		target.gate.Unlock()
		return nil, ErrBranchMismatch
	}
	target.writing = writing
	r.mu.Unlock()
	return target, nil
}

func (r *branchRegistry) unlockWrite(target *registryTarget) {
	r.mu.Lock()
	target.writing = false
	r.mu.Unlock()
	target.gate.Unlock()
}

func (r *branchRegistry) reapExpiredLocked(now time.Time) {
	for _, target := range r.targets {
		if !target.writing && !target.deadline.After(now) {
			r.removeLocked(target)
		}
	}
}

func (r *branchRegistry) removeLocked(target *registryTarget) {
	delete(r.targets, target.binding)
	r.freeSlotLocked(target.slot)
	if target.live {
		r.live--
	}
	if target.intent {
		r.intents--
	}
}

// Physical identity survives expiry and is retired only by a successful slot write.
func (r *branchRegistry) setPhysicalBindingLocked(slot int, binding string) {
	delete(r.physical, r.slots[slot].binding)
	r.slots[slot].binding = binding
	if binding != "" {
		r.physical[binding] = slot
	}
}

func (r *branchRegistry) freeSlotLocked(slot int) {
	r.free = append(r.free, slot)
	r.slots[slot].freeIndex = len(r.free)
}

func (r *branchRegistry) takeFreeSlotLocked(slot int) {
	index := r.slots[slot].freeIndex - 1
	last := len(r.free) - 1
	tail := r.free[last]
	r.free[index] = tail
	r.slots[tail].freeIndex = index + 1
	r.slots[slot].freeIndex = 0
	r.free = r.free[:last]
}

func (r *branchRegistry) writeSlot(ctx context.Context, slot int, record *registryBranch) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.cfg.Store.Put(ctx, aipstate.ScopeGlobal, registryNamespace, strconv.Itoa(slot), record, 0); err != nil {
		return fmt.Errorf("compactioncontinuity: write registry slot %d: %w", slot, err)
	}
	return nil
}

func validRegistryPayload(raw jsoncodec.RawMessage) bool {
	return len(raw) == 0 || jsoncodec.Valid(raw)
}

// JSON replaces malformed UTF-8 in strings. Opaque payload bytes use separate
// byte fields, and the branch bindings have already been checked for equality.
func validRegistryStateStrings(state BranchState) bool {
	return utf8.ValidString(string(state.PendingJobID)) &&
		utf8.ValidString(state.SourceHighWatermark) &&
		utf8.ValidString(state.LastCompactionTransaction) &&
		(state.PendingPreviewIntent == nil || utf8.ValidString(state.PendingPreviewIntent.Key)) &&
		(state.PendingInjection == nil || utf8.ValidString(state.PendingInjection.BoundaryKey)) &&
		(state.LastReleasedInjection == nil || utf8.ValidString(state.LastReleasedInjection.BoundaryKey))
}
