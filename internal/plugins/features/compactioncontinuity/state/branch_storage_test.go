package state

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"testing"
	"time"

	aipstate "github.com/aiproxer/aiproxer/pkg/aipsdk/state"
)

const task21SlotCount = registrySlotCount

func task21Publish(ctx context.Context, cfg Config, exact func(context.Context, any) (bool, time.Time, error)) ([]branchEntry, error) {
	admitted, err := publishV1Registry(ctx, cfg, exact)
	if err != nil {
		return nil, err
	}
	entries := make([]branchEntry, len(admitted))
	for i, slot := range admitted {
		entries[i] = importBranchEntry(slot)
	}
	return entries, nil
}

func task21DecodeSlot(raw []byte) (branchEntry, bool, error) {
	slot, err := decodeRegistrySlot(raw)
	if err != nil || slot == nil {
		return branchEntry{}, false, err
	}
	return importBranchEntry(*slot), true, nil
}

func importBranchEntry(slot registryBranch) branchEntry {
	state := slot.State.BranchState
	state.CapsuleJSON = slot.State.Capsule
	state.SanitizedSourceJSON = slot.State.Source
	return branchEntry{Key: slot.Key, State: state, ExpiresAt: slot.ExpiresAt}
}

func TestV2RegistryPreservesLiveState(t *testing.T) {
	s, cfg, live := newRegistryFixture()
	cfg.MaxEntries, cfg.MaxPreviewIntents = 1, 1
	live.State = BranchState{
		Revision:                  3,
		CapsuleJSON:               json.RawMessage(`{ "capsule" : 1 }`),
		CapsuleDigest:             [32]byte{42},
		SanitizedSourceJSON:       json.RawMessage(`[ "source" ]`),
		SourceHighWatermark:       "watermark",
		PendingPreviewIntent:      &PreviewIntent{Key: "preview", TargetSourceRevision: 3},
		PendingJobID:              "retained-job",
		PendingJobTargetRevision:  2,
		PendingJobBranchBinding:   live.Key.Binding(),
		PendingInjection:          &InjectionTarget{BoundaryKey: "pending", CapsuleRevision: 3},
		LastReleasedInjection:     &InjectionWatermark{BranchBinding: live.Key.Binding(), BoundaryKey: "released", CapsuleRevision: 2},
		LastCompactionTransaction: "committed",
		UpdatedAt:                 s.now,
	}
	cfg.MaxCapsuleBytes, cfg.MaxSourceBytes = len(live.State.CapsuleJSON), len(live.State.SanitizedSourceJSON)
	expired := live
	expired.Key = BranchKey{ALegID: "expired", PrincipalPartition: "other"}
	expired.ExpiresAt = s.now
	expired.State = BranchState{
		CapsuleJSON:          json.RawMessage(`{"larger_than_the_live_byte_bound":true}`),
		PendingPreviewIntent: &PreviewIntent{Key: "expired"},
	}
	legacy := seedRegistryLegacy(t, s, stateVersion, []branchEntry{expired, live})
	legacy.raw = bytes.Replace(legacy.raw, []byte(`{"capsule":1}`), live.State.CapsuleJSON, 1)
	legacy.raw = bytes.Replace(legacy.raw, []byte(`["source"]`), live.State.SanitizedSourceJSON, 1)
	legacy.deadline = time.Time{} // Nonexpiring legacy envelope doesn't extend the branch deadline.
	s.cells[importSelector] = legacy

	admitted, err := publishV1Registry(context.Background(), cfg, s.exact)
	if err != nil || len(admitted) != 1 || admitted[0].Incarnation == 0 || !reflect.DeepEqual(importBranchEntry(admitted[0]), live) {
		t.Fatalf("import did not preserve the complete live branch: rows=%d err=%v", len(admitted), err)
	}
	stored, err := decodeRegistrySlot(s.cells[s.slotOrder[0]].raw)
	if err != nil || !reflect.DeepEqual(stored, &admitted[0]) {
		t.Fatalf("stored record differs from admitted record: %v", err)
	}
	for _, key := range s.slotOrder[1:] {
		if slot, err := decodeRegistrySlot(s.cells[key].raw); err != nil || slot != nil {
			t.Fatalf("unused slot must be explicitly empty: %v", err)
		}
	}
}

func TestV2RegistryRefusesInvalidLegacy(t *testing.T) {
	for _, name := range []string{"absent", "malformed", "version", "layout", "identity", "duplicate", "zero_deadline", "job_binding", "branch_limit", "intent_limit", "capsule_limit", "source_limit"} {
		t.Run(name, func(t *testing.T) {
			s, cfg, entry := newRegistryFixture()
			rows := []branchEntry{entry}
			version := uint8(stateVersion)
			switch name {
			case "version":
				version = registryVersion
			case "layout":
				rows = make([]branchEntry, registrySlotCount+1)
				for i := range rows {
					rows[i] = entry
					rows[i].Key.ALegID = strconv.Itoa(i)
					rows[i].ExpiresAt = s.now
				}
			case "identity":
				rows[0].Key = BranchKey{ALegID: "unscoped"}
			case "duplicate":
				alias := entry
				alias.Key.ALegID = " " + entry.Key.ALegID
				alias.ExpiresAt = s.now
				rows = append(rows, alias)
			case "zero_deadline":
				rows[0].ExpiresAt = time.Time{}
			case "job_binding":
				rows[0].State.PendingJobID = "foreign-job"
				rows[0].State.PendingJobBranchBinding = "foreign"
			case "branch_limit", "intent_limit":
				rows = append(rows, entry)
				rows[1].Key.ALegID = "peer"
				if name == "branch_limit" {
					cfg.MaxEntries = 1
				} else {
					cfg.MaxPreviewIntents = 1
					rows[0].State.PendingPreviewIntent = &PreviewIntent{Key: "first"}
					rows[1].State.PendingPreviewIntent = &PreviewIntent{Key: "second"}
				}
			case "capsule_limit":
				cfg.MaxCapsuleBytes = 1
				rows[0].State.CapsuleJSON = json.RawMessage(`{}`)
			case "source_limit":
				cfg.MaxSourceBytes = 1
				rows[0].State.SanitizedSourceJSON = json.RawMessage(`[]`)
			}
			before := seedRegistryLegacy(t, s, version, rows)
			switch name {
			case "absent":
				delete(s.cells, importSelector)
			case "malformed":
				before.raw = []byte(`{`)
				s.cells[importSelector] = before
			}
			admitted, err := publishV1Registry(context.Background(), cfg, s.exact)
			if !errors.Is(err, ErrInvalidState) || admitted != nil || len(s.slotOrder) != 0 || s.selectorAttempts != 0 {
				t.Fatalf("invalid legacy state reached staging or publication: rows=%d err=%v", len(admitted), err)
			}
			assertImportSelectorPreserved(t, s, before, name != "absent")
		})
	}
}

func TestV2RegistryRefusesBadReadbackOrCancellation(t *testing.T) {
	for _, name := range []string{"substituted_slot", "missing_slot", "canceled_after_final_read"} {
		t.Run(name, func(t *testing.T) {
			s, cfg, entry := newRegistryFixture()
			before := seedRegistryLegacy(t, s, stateVersion, []branchEntry{entry})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cfg.Store = importReadbackStore{importStore: s, mode: name, cancel: cancel}
			admitted, err := publishV1Registry(ctx, cfg, s.exact)
			want := ErrInvalidState
			if name == "canceled_after_final_read" {
				want = context.Canceled
			}
			if !errors.Is(err, want) || admitted != nil || len(s.slotOrder) != registrySlotCount || s.selectorAttempts != 0 {
				t.Fatalf("expected precommit refusal after staging: rows=%d slots=%d attempts=%d err=%v", len(admitted), len(s.slotOrder), s.selectorAttempts, err)
			}
			assertImportSelectorPreserved(t, s, before, true)
		})
	}
}

type importReadbackStore struct {
	*importStore
	mode   string
	cancel context.CancelFunc
}

func (s importReadbackStore) Get(ctx context.Context, scope aipstate.Scope, ns, key string, out any) (bool, error) {
	found, err := s.importStore.Get(ctx, scope, ns, key, out)
	if err != nil || !found || (importKey{scope, ns, key}) == importSelector {
		return found, err
	}
	switch s.mode {
	case "substituted_slot":
		return true, json.Unmarshal([]byte("null"), out)
	case "missing_slot":
		return false, nil
	case "canceled_after_final_read":
		if len(s.slotReads) == s.slotCount {
			s.cancel()
		}
	}
	return found, nil
}

func newRegistryFixture() (*importStore, Config, branchEntry) {
	s := &importStore{
		now:       time.Unix(1_700_000_000, 123).UTC(),
		cells:     make(map[importKey]importCell),
		slotCount: registrySlotCount,
	}
	s.start("", 0)
	cfg := Config{Store: s, Now: func() time.Time { return s.now }}
	entry := branchEntry{Key: BranchKey{ALegID: "parent", AuthoritativeSessionID: "session"}, ExpiresAt: s.now.Add(time.Minute)}
	return s, cfg, entry
}

func seedRegistryLegacy(t *testing.T, s *importStore, version uint8, entries []branchEntry) importCell {
	t.Helper()
	raw, err := json.Marshal(persistedState{Version: version, Entries: entries})
	if err != nil {
		t.Fatal(err)
	}
	cell := importCell{raw: raw, deadline: s.now.Add(2 * time.Minute)}
	s.cells[importSelector] = cell
	return cell
}

func assertImportSelectorPreserved(t *testing.T, s *importStore, before importCell, wantFound bool) {
	t.Helper()
	after, found := s.cells[importSelector]
	if found != wantFound || (found && (!bytes.Equal(after.raw, before.raw) || !after.deadline.Equal(before.deadline))) {
		t.Fatal("legacy selector bytes or backing deadline changed")
	}
}
