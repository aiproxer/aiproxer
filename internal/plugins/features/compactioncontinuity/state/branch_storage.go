package state

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"strconv"
	"strings"
	"time"

	aipstate "github.com/aiproxer/aiproxer/pkg/aipsdk/state"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

const (
	registryVersion   = 2
	registrySlotCount = 1024 // Fixed v2 layout, independent of the live branch limit.
	registryNamespace = "aip.compaction-continuity/branch-coordinator/v2"
)

type registrySelector struct {
	Version uint8 `json:"version"`
	Slots   int   `json:"slots"`
}

// A slot is either JSON null or one complete record. Use byte fields instead
// of RawMessage for the opaque payloads so JSON encoding cannot rewrite them.
type registryBranch struct {
	slot        int
	Key         BranchKey          `json:"key"`
	ExpiresAt   time.Time          `json:"expires_at"`
	Incarnation uint64             `json:"incarnation"`
	State       *registrySlotState `json:"state"`
}

type expiredRegistrySlot struct {
	binding     string
	slot        int
	incarnation uint64
}

type registrySelection struct {
	live    []registryBranch
	expired []expiredRegistrySlot
}

type registrySlotState struct {
	BranchState
	Capsule []byte `json:"capsule_bytes,omitempty"`
	Source  []byte `json:"source_bytes,omitempty"`
}

func makeRegistryBranch(entry branchEntry, incarnation uint64) registryBranch {
	state := entry.State
	capsule, source := state.CapsuleJSON, state.SanitizedSourceJSON
	state.CapsuleJSON, state.SanitizedSourceJSON = nil, nil
	return registryBranch{
		Key: entry.Key, ExpiresAt: entry.ExpiresAt, Incarnation: incarnation,
		State: &registrySlotState{BranchState: state, Capsule: capsule, Source: source},
	}
}

func decodeRegistrySlot(raw jsoncodec.RawMessage) (*registryBranch, error) {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, nil
	}
	if !validRegistrySlotFields(raw) {
		return nil, fmt.Errorf("%w: incomplete or ambiguous registry slot", ErrInvalidState)
	}
	var slot registryBranch
	decoder := jsoncodec.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&slot); err != nil {
		return nil, fmt.Errorf("%w: malformed registry slot", ErrInvalidState)
	}
	if slot.Incarnation == 0 || slot.ExpiresAt.IsZero() || slot.Key != normalizeBranchKey(slot.Key) ||
		!validRegistryIdentity(slot.Key.Binding(), slot.State.BranchState) ||
		slot.State.CapsuleJSON != nil || slot.State.SanitizedSourceJSON != nil ||
		(len(slot.State.Capsule) != 0 && !jsoncodec.Valid(slot.State.Capsule)) ||
		(len(slot.State.Source) != 0 && !jsoncodec.Valid(slot.State.Source)) {
		return nil, fmt.Errorf("%w: invalid registry branch record", ErrInvalidState)
	}
	return &slot, nil
}

func validRegistrySlotFields(raw jsoncodec.RawMessage) bool {
	slot, ok := registryObject(raw, "key", "expires_at", "incarnation", "state")
	if !ok {
		return false
	}
	if _, ok := registryObject(slot["key"], "a_leg_id"); !ok {
		return false
	}
	state, ok := registryObject(slot["state"], "revision", "capsule_digest", "updated_at")
	if !ok {
		return false
	}
	var digest []*byte
	if jsoncodec.Unmarshal(state["capsule_digest"], &digest) != nil || len(digest) != sha256.Size {
		return false
	}
	for _, octet := range digest {
		if octet == nil {
			return false
		}
	}
	if intent, exists := state["pending_preview_intent"]; exists {
		if _, ok := registryObject(intent, "key", "target_source_revision"); !ok {
			return false
		}
	}
	if injection, exists := state["pending_injection"]; exists {
		if _, ok := registryObject(injection, "boundary_key", "capsule_revision"); !ok {
			return false
		}
	}
	if watermark, exists := state["last_released_injection"]; exists {
		if _, ok := registryObject(watermark, "branch_binding", "boundary_key", "capsule_revision"); !ok {
			return false
		}
	}
	return true
}

// Check names and presence before the typed decoder can fold aliases or default missing fields.
func registryObject(raw jsoncodec.RawMessage, required ...string) (map[string]jsoncodec.RawMessage, bool) {
	if !jsoncodec.Valid(raw) {
		return nil, false
	}
	decoder := jsoncodec.NewDecoder(bytes.NewReader(raw))
	if first, _ := decoder.Token(); first != jsoncodec.Delim('{') {
		return nil, false
	}
	fields := make(map[string]jsoncodec.RawMessage, len(required))
	for decoder.More() {
		start := decoder.InputOffset()
		token, err := decoder.Token()
		name, ok := token.(string)
		if err != nil || !ok {
			return nil, false
		}
		spelling := bytes.TrimSpace(raw[start:decoder.InputOffset()])
		spelling = bytes.TrimSpace(bytes.TrimPrefix(spelling, []byte(",")))
		if !bytes.Equal(spelling, []byte(`"`+name+`"`)) ||
			strings.ContainsFunc(name, func(r rune) bool { return r != '_' && (r < 'a' || r > 'z') }) {
			return nil, false
		}
		if _, duplicate := fields[name]; duplicate {
			return nil, false
		}
		var value jsoncodec.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, false
		}
		fields[name] = value
	}
	for _, name := range required {
		value, exists := fields[name]
		if !exists || bytes.Equal(value, []byte("null")) {
			return nil, false
		}
	}
	return fields, true
}

func validRegistryIdentity(binding string, state BranchState) bool {
	return binding != "" &&
		((state.PendingJobID == "" && state.PendingJobBranchBinding == "" && state.PendingJobTargetRevision == 0) ||
			(state.PendingJobID != "" && state.PendingJobBranchBinding == binding)) &&
		(state.LastReleasedInjection == nil || state.LastReleasedInjection.BranchBinding == binding)
}

// publishV1Registry runs only under exclusive reconstruction. readExact must
// read the legacy selector from cfg.Store using the same clock as cfg.Now.
// A successful call replaces v1; the caller must not resume the v1 writer.
func publishV1Registry(ctx context.Context, cfg Config, readExact func(context.Context, any) (bool, time.Time, error)) ([]registryBranch, error) {
	if cfg.Store == nil || cfg.Now == nil || readExact == nil {
		return nil, fmt.Errorf("%w: registry import requires a paired store, exact read and clock", ErrInvalidState)
	}
	cfg = cfg.withDefaults()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var legacy persistedState
	found, deadline, err := readExact(ctx, &legacy)
	if err != nil {
		return nil, fmt.Errorf("%w: unreadable legacy selector", ErrInvalidState)
	}
	if !found {
		return nil, fmt.Errorf("%w: unsupported legacy selector or layout bound", ErrInvalidState)
	}
	selected, err := publishLegacyRegistry(ctx, cfg, legacy, deadline)
	return selected.live, err
}

func publishLegacyRegistry(ctx context.Context, cfg Config, legacy persistedState, deadline time.Time) (registrySelection, error) {
	if legacy.Version != stateVersion || len(legacy.Entries) > registrySlotCount {
		return registrySelection{}, fmt.Errorf("%w: unsupported legacy selector or layout bound", ErrInvalidState)
	}

	now := cfg.Now()
	seen := make(map[string]struct{}, len(legacy.Entries))
	staged := make([]registryBranch, 0, len(legacy.Entries))
	for _, entry := range legacy.Entries {
		entry.Key = normalizeBranchKey(entry.Key)
		binding := entry.Key.Binding()
		if binding == "" || entry.ExpiresAt.IsZero() {
			return registrySelection{}, fmt.Errorf("%w: invalid legacy branch identity or deadline", ErrInvalidState)
		}
		if _, ok := seen[binding]; ok {
			return registrySelection{}, fmt.Errorf("%w: duplicate legacy branch binding", ErrInvalidState)
		}
		seen[binding] = struct{}{}
		if !deadline.IsZero() && deadline.Before(entry.ExpiresAt) {
			entry.ExpiresAt = deadline
		}
		if !entry.ExpiresAt.After(now) {
			continue
		}
		if !validRegistryIdentity(binding, entry.State) {
			return registrySelection{}, fmt.Errorf("%w: invalid legacy state binding", ErrInvalidState)
		}
		staged = append(staged, makeRegistryBranch(entry, uint64(len(staged)+1)))
	}
	if err := checkRegistryBounds(cfg, staged); err != nil {
		return registrySelection{}, err
	}
	verified, err := stageRegistry(ctx, cfg.Store, staged)
	if err != nil {
		return registrySelection{}, err
	}

	selected, err := admitRegistry(ctx, cfg, verified)
	if err != nil {
		return registrySelection{}, err
	}
	if err := publishRegistrySelector(ctx, cfg.Store); err != nil {
		return registrySelection{}, err
	}
	return selected, nil
}

// openV2Registry requires exclusive reconstruction with the store's own
// exact selector read and clock. It never imports v1 or returns a writer.
func openV2Registry(ctx context.Context, cfg Config, readExact func(context.Context, any) (bool, time.Time, error)) ([]registryBranch, error) {
	selected, err := readV2Registry(ctx, cfg, readExact)
	return selected.live, err
}

func readV2Registry(ctx context.Context, cfg Config, readExact func(context.Context, any) (bool, time.Time, error)) (registrySelection, error) {
	return readSelectedRegistry(ctx, cfg, readExact, false)
}

func readSelectedRegistry(ctx context.Context, cfg Config, readExact func(context.Context, any) (bool, time.Time, error), importLegacy bool) (registrySelection, error) {
	if cfg.Store == nil || cfg.Now == nil || readExact == nil {
		return registrySelection{}, fmt.Errorf("%w: registry open requires a paired store, exact read and clock", ErrInvalidState)
	}
	cfg = cfg.withDefaults()
	if err := ctx.Err(); err != nil {
		return registrySelection{}, err
	}
	var raw jsoncodec.RawMessage
	found, deadline, err := readExact(ctx, &raw)
	if err != nil {
		return registrySelection{}, fmt.Errorf("%w: unreadable registry selector: %w", ErrInvalidState, err)
	}
	if !found {
		if _, err := stageRegistry(ctx, cfg.Store, nil); err != nil {
			return registrySelection{}, err
		}
		return registrySelection{}, publishRegistrySelector(ctx, cfg.Store)
	}
	fields, ok := registryObject(raw, "version")
	var version uint8
	if !ok || len(fields) != 2 || jsoncodec.Unmarshal(fields["version"], &version) != nil {
		return registrySelection{}, fmt.Errorf("%w: unsupported registry selector", ErrInvalidState)
	}
	if importLegacy && version == stateVersion {
		entries, ok := fields["entries"]
		var legacy persistedState
		if !ok || bytes.Equal(entries, []byte("null")) || jsoncodec.Unmarshal(raw, &legacy) != nil {
			return registrySelection{}, fmt.Errorf("%w: unreadable legacy selector", ErrInvalidState)
		}
		return publishLegacyRegistry(ctx, cfg, legacy, deadline)
	}
	var slots int
	if version != registryVersion || !deadline.IsZero() ||
		jsoncodec.Unmarshal(fields["slots"], &slots) != nil || slots != registrySlotCount {
		return registrySelection{}, fmt.Errorf("%w: unsupported registry selector", ErrInvalidState)
	}

	var branches []registryBranch
	seen := make(map[string]struct{})
	for i := range registrySlotCount {
		if err := ctx.Err(); err != nil {
			return registrySelection{}, err
		}
		raw, err := readRegistrySlot(ctx, cfg.Store, i)
		if err != nil {
			return registrySelection{}, err
		}
		slot, err := decodeRegistrySlot(raw)
		if err != nil {
			return registrySelection{}, err
		}
		if slot == nil {
			continue
		}
		binding := slot.Key.Binding()
		if _, ok := seen[binding]; ok {
			return registrySelection{}, fmt.Errorf("%w: duplicate registry branch binding", ErrInvalidState)
		}
		seen[binding] = struct{}{}
		slot.slot = i
		branches = append(branches, *slot)
	}
	return admitRegistry(ctx, cfg, branches)
}

func publishRegistrySelector(ctx context.Context, store aipstate.Store) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	selector := registrySelector{Version: registryVersion, Slots: registrySlotCount}
	if err := store.Put(ctx, aipstate.ScopeGlobal, stateNamespace, stateKey, selector, 0); err != nil {
		return fmt.Errorf("%w: publish registry selector: %w", ErrInvalidState, err)
	}
	return nil
}

func admitRegistry(ctx context.Context, cfg Config, branches []registryBranch) (registrySelection, error) {
	now := cfg.Now()
	selected := registrySelection{live: branches[:0]}
	for _, slot := range branches {
		if slot.ExpiresAt.After(now) {
			selected.live = append(selected.live, slot)
		} else {
			selected.expired = append(selected.expired, expiredRegistrySlot{
				binding: slot.Key.Binding(), slot: slot.slot, incarnation: slot.Incarnation,
			})
		}
	}
	clear(branches[len(selected.live):])
	if err := checkRegistryBounds(cfg, selected.live); err != nil {
		return registrySelection{}, err
	}
	if err := ctx.Err(); err != nil {
		return registrySelection{}, err
	}
	return selected, nil
}

func checkRegistryBounds(cfg Config, branches []registryBranch) error {
	if len(branches) > cfg.MaxEntries {
		return fmt.Errorf("%w: registry branches exceed live bound", ErrInvalidState)
	}
	intents := 0
	for _, branch := range branches {
		if len(branch.State.Capsule) > cfg.MaxCapsuleBytes || len(branch.State.Source) > cfg.MaxSourceBytes {
			return fmt.Errorf("%w: registry branch: %w", ErrInvalidState, ErrStateTooLarge)
		}
		if branch.State.PendingPreviewIntent != nil {
			intents++
		}
	}
	if intents > cfg.MaxPreviewIntents {
		return fmt.Errorf("%w: registry intents exceed live bound", ErrInvalidState)
	}
	return nil
}

func stageRegistry(ctx context.Context, store aipstate.Store, branches []registryBranch) ([]registryBranch, error) {
	var expected [registrySlotCount][sha256.Size]byte
	for i := range expected {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		raw := jsoncodec.RawMessage("null")
		if i < len(branches) {
			var err error
			raw, err = jsoncodec.Marshal(&branches[i])
			if err != nil {
				return nil, fmt.Errorf("%w: cannot encode registry slot %d", ErrInvalidState, i)
			}
		}
		expected[i] = sha256.Sum256(raw)
		if err := store.Put(ctx, aipstate.ScopeGlobal, registryNamespace, strconv.Itoa(i), raw, 0); err != nil {
			return nil, fmt.Errorf("%w: stage registry slot %d: %w", ErrInvalidState, i, err)
		}
	}

	verified := make([]registryBranch, 0, len(branches))
	for i, digest := range expected {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		raw, err := readRegistrySlot(ctx, store, i)
		if err != nil {
			return nil, err
		}
		if sha256.Sum256(raw) != digest {
			return nil, fmt.Errorf("%w: registry readback mismatch at slot %d", ErrInvalidState, i)
		}
		slot, err := decodeRegistrySlot(raw)
		if err != nil {
			return nil, err
		}
		if slot != nil {
			slot.slot = i
			verified = append(verified, *slot)
		}
	}
	return verified, nil
}

func readRegistrySlot(ctx context.Context, store aipstate.Store, i int) (jsoncodec.RawMessage, error) {
	var raw jsoncodec.RawMessage
	found, err := store.Get(ctx, aipstate.ScopeGlobal, registryNamespace, strconv.Itoa(i), &raw)
	if err != nil {
		return nil, fmt.Errorf("%w: read registry slot %d: %w", ErrInvalidState, i, err)
	}
	if !found {
		return nil, fmt.Errorf("%w: missing registry slot %d", ErrInvalidState, i)
	}
	return raw, nil
}
