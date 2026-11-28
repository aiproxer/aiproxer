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

func TestV2ReopenKeepsLiveDeadlinesAndBounds(t *testing.T) {
	t.Run("selected_read_only", func(t *testing.T) {
		s, cfg, rows := task22Published(t)
		cfg.MaxEntries, cfg.MaxPreviewIntents = 2, 2
		cfg.MaxCapsuleBytes, cfg.MaxSourceBytes = 2, 2
		s.now = rows[2].ExpiresAt // Expired physical row is too large and has an intent.
		for i, want := range [][]branchEntry{rows[:2], rows[1:2], nil} {
			if i > 0 {
				s.now = rows[i-1].ExpiresAt
			}
			s.reset()
			before := s.snapshot()
			live, err := task22Open(context.Background(), cfg, s.exact)
			if err != nil {
				t.Fatalf("selected complete v2 refused: %v", err)
			}
			if len(live) != len(want) {
				t.Fatalf("at %s: live=%d, want %d", s.now, len(live), len(want))
			}
			byKey := make(map[BranchKey]branchEntry, len(live))
			for _, got := range live {
				byKey[got.Key] = got
			}
			for _, row := range want {
				got := byKey[row.Key]
				if got.Key != row.Key || !got.ExpiresAt.Equal(row.ExpiresAt) || !reflect.DeepEqual(got.State, row.State) {
					t.Fatal("reopen changed live identity, state or exact deadline")
				}
			}
			s.assertReadOnly(t, before, true)
		}
	})

	for _, name := range []string{"unknown_selector", "malformed_selector", "mixed_selector", "expiring_selector", "selected_v1", "bad_layout", "missing_empty_slot", "corrupt_live_slot", "zero_deadline", "duplicate_binding", "branch_limit", "capsule_limit", "source_limit", "intent_limit"} {
		t.Run(name, func(t *testing.T) {
			s, cfg, rows := task22Published(t)
			cfg.MaxEntries, cfg.MaxPreviewIntents = 2, 2
			cfg.MaxCapsuleBytes, cfg.MaxSourceBytes = 2, 2
			s.now = rows[2].ExpiresAt
			switch name {
			case "unknown_selector":
				s.cells[importSelector] = importCell{raw: []byte(`{"version":99,"slots":1024}`)}
			case "malformed_selector":
				s.cells[importSelector] = importCell{raw: []byte(`{"version":2,`)}
			case "mixed_selector":
				s.cells[importSelector] = importCell{raw: []byte(`{"version":2,"slots":1024,"entries":[]}`)}
			case "expiring_selector":
				cell := s.cells[importSelector]
				cell.deadline = rows[0].ExpiresAt
				s.cells[importSelector] = cell
			case "selected_v1":
				s.cells[importSelector] = s.cells[task22ObsoleteKey]
			case "bad_layout":
				s.cells[importSelector] = importCell{raw: []byte(`{"version":2,"slots":1}`)}
			case "missing_empty_slot":
				delete(s.cells, task22SlotKey(registrySlotCount-1))
			case "corrupt_live_slot":
				s.cells[task22SlotKey(0)] = importCell{raw: []byte(`{"incarnation":1}`)}
			case "zero_deadline":
				key := task22SlotKey(0)
				slot, err := decodeRegistrySlot(s.cells[key].raw)
				if err != nil || slot == nil {
					t.Fatalf("fixture could not decode live slot: %v", err)
				}
				slot.ExpiresAt = time.Time{}
				raw, err := json.Marshal(slot)
				if err != nil {
					t.Fatal(err)
				}
				s.cells[key] = importCell{raw: raw}
			case "duplicate_binding":
				s.cells[task22SlotKey(registrySlotCount-1)] = s.cells[task22SlotKey(0)]
			case "branch_limit":
				cfg.MaxEntries = 1
			case "capsule_limit":
				cfg.MaxCapsuleBytes = 1
			case "source_limit":
				cfg.MaxSourceBytes = 1
			case "intent_limit":
				cfg.MaxPreviewIntents = 1
			}
			s.reset()
			before := s.snapshot()
			live, err := task22Open(context.Background(), cfg, s.exact)
			if len(live) != 0 || !errors.Is(err, ErrInvalidState) {
				t.Fatalf("expected invalid-state refusal with no admitted rows, got rows=%d err=%v", len(live), err)
			}
			s.assertReadOnly(t, before, false)
			switch name {
			case "unknown_selector", "malformed_selector", "mixed_selector", "expiring_selector", "selected_v1", "bad_layout":
				if len(s.reads) != 0 {
					t.Fatal("invalid selector reached slot reads")
				}
			case "missing_empty_slot", "duplicate_binding":
				if s.reads[task22SlotKey(registrySlotCount-1)] == 0 {
					t.Fatal("invalid final slot was not checked")
				}
			case "corrupt_live_slot", "zero_deadline":
				if s.reads[task22SlotKey(0)] == 0 {
					t.Fatal("corrupt occupied slot was not checked")
				}
			default:
				if len(s.reads) == 0 {
					t.Fatal("lower live bounds were not checked against any selected records")
				}
			}
		})
	}
}

func TestV2ReopenRefusesAmbiguousSelector(t *testing.T) {
	for _, raw := range []string{
		`{"version":99,"version":2,"slots":1024}`,
		`{"version":2,"slots":1,"slots":1024}`,
		`{"VERSION":2,"slots":1024}`,
		`{"\u0076ersion":2,"slots":1024}`,
		`{"version":99,"VERSION":2,"slots":1024}`,
		`{"version":2,"slots":1024}{}`,
	} {
		s, cfg, _ := task22Published(t)
		s.cells[importSelector] = importCell{raw: []byte(raw)}
		s.reset()
		before := s.snapshot()
		live, err := openV2Registry(t.Context(), cfg, s.exact)
		if len(live) != 0 || !errors.Is(err, ErrInvalidState) || len(s.reads) != 0 {
			t.Errorf("selector %s: want refusal before slot reads, got branches=%d reads=%d err=%v", raw, len(live), len(s.reads), err)
		}
		s.assertReadOnly(t, before, false)
	}
}

func TestV2ReopenRequiresCompleteOccupiedSlot(t *testing.T) {
	for _, tc := range []struct {
		name, old, replacement string
		wantZero               bool
	}{
		{name: "missing_revision", old: `"revision":7,`},
		{name: "null_revision", old: `"revision":7,`, replacement: `"revision":null,`},
		{name: "aliased_revision", old: `"revision":7,`, replacement: `"REVISION":7,`},
		{name: "duplicate_revision", old: `"revision":7,`, replacement: `"revision":9,"revision":7,`},
		{name: "missing_update_time", old: `,"updated_at":"`, replacement: `,"other_time":"`},
		{name: "short_digest", old: `"capsule_digest":[42,`, replacement: `"capsule_digest":[`},
		{name: "missing_injection_revision", old: `,"capsule_revision":7`},
		{name: "explicit_zero", old: `"revision":7,`, replacement: `"revision":0,`, wantZero: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, cfg, _ := task22Published(t)
			key := task22SlotKey(0)
			cell := s.cells[key]
			raw := bytes.Replace(cell.raw, []byte(tc.old), []byte(tc.replacement), 1)
			if bytes.Equal(raw, cell.raw) {
				t.Fatal("fixture did not alter the published slot")
			}
			cell.raw = raw
			s.cells[key] = cell
			s.reset()
			before := s.snapshot()
			live, err := openV2Registry(t.Context(), cfg, s.exact)
			if tc.wantZero {
				if err != nil || len(live) != 3 || live[0].State.Revision != 0 {
					t.Fatalf("explicit zero revision did not reopen: branches=%d err=%v", len(live), err)
				}
			} else if len(live) != 0 || !errors.Is(err, ErrInvalidState) || s.reads[key] != 1 {
				t.Fatalf("invalid slot did not refuse activation: branches=%d reads=%d err=%v", len(live), s.reads[key], err)
			}
			s.assertReadOnly(t, before, tc.wantZero)
		})
	}
}

func TestV2FreshRegistryBootstrap(t *testing.T) {
	backer, cfg, _ := newRegistryFixture()
	s := &task22Store{importStore: backer}
	s.reset()
	cfg.Store = s
	live, err := task22Open(context.Background(), cfg, s.exact)
	if err != nil || len(live) != 0 {
		t.Fatalf("fresh bootstrap: rows=%d err=%v", len(live), err)
	}
	cell, found := s.cells[importSelector]
	var selector registrySelector
	if !found || json.Unmarshal(cell.raw, &selector) != nil || !cell.deadline.IsZero() || selector.Version != registryVersion || selector.Slots != registrySlotCount {
		t.Fatal("fresh empty state did not publish the complete nonexpiring v2 selector")
	}
	if s.exactReads != 1 || s.writes[importSelector] != 1 || len(s.writes) != registrySlotCount+1 || len(s.reads) != registrySlotCount || len(s.cells) != registrySlotCount+1 || s.deletes != 0 || s.ttlReads != 0 {
		t.Fatal("fresh bootstrap did not publish exactly one fixed layout and one selector")
	}
	for i := range registrySlotCount {
		k := task22SlotKey(i)
		cell, found := s.cells[k]
		slot, err := decodeRegistrySlot(cell.raw)
		if !found || s.writes[k] != 1 || s.reads[k] != 1 || !cell.deadline.IsZero() || err != nil || slot != nil {
			t.Fatalf("fresh slot %d must be explicitly empty and nonexpiring: %v", i, err)
		}
	}
}

func TestV2FreshRegistryBootstrapRefusesUnverifiedLayout(t *testing.T) {
	s, cfg, _ := newRegistryFixture()
	s.start("readback", 0)
	if live, err := openV2Registry(t.Context(), cfg, s.exact); len(live) != 0 || !errors.Is(err, ErrInvalidState) {
		t.Fatalf("expected fresh bootstrap readback refusal, got rows=%d err=%v", len(live), err)
	}
	if _, found := s.cells[importSelector]; found || s.selectorAttempts != 0 || !s.faulted || len(s.slotWrites) != registrySlotCount {
		t.Fatal("unverified layout reached selector publication, or did not reach the intended readback fault")
	}
	s.start("", 0)
	if live, err := openV2Registry(t.Context(), cfg, s.exact); len(live) != 0 || err != nil || s.selectorWrites != 1 {
		t.Fatalf("retry did not verify and select the empty registry: rows=%d writes=%d err=%v", len(live), s.selectorWrites, err)
	}
}

func task22Open(ctx context.Context, cfg Config, readExact func(context.Context, any) (bool, time.Time, error)) ([]branchEntry, error) {
	live, err := openV2Registry(ctx, cfg, readExact)
	if err != nil {
		return nil, err
	}
	entries := make([]branchEntry, len(live))
	for i, slot := range live {
		entries[i] = importBranchEntry(slot)
	}
	return entries, nil
}

func task22Published(t *testing.T) (*task22Store, Config, []branchEntry) {
	t.Helper()
	backer, cfg, first := newRegistryFixture()
	first.ExpiresAt = backer.now.Add(10 * time.Second)
	first.State.CapsuleJSON = json.RawMessage(`{}`)
	first.State.SanitizedSourceJSON = json.RawMessage(`[]`)
	first.State.Revision = 7
	first.State.UpdatedAt = backer.now
	first.State.CapsuleDigest = [32]byte{42}
	first.State.SourceHighWatermark = "source-watermark"
	first.State.LastCompactionTransaction = "committed"
	first.State.PendingJobID = "retained-job"
	first.State.PendingJobBranchBinding = first.Key.Binding()
	first.State.PendingJobTargetRevision = 6
	first.State.PendingPreviewIntent = &PreviewIntent{Key: "first", TargetSourceRevision: 7}
	first.State.PendingInjection = &InjectionTarget{BoundaryKey: "pending", CapsuleRevision: 7}
	first.State.LastReleasedInjection = &InjectionWatermark{BranchBinding: first.Key.Binding(), BoundaryKey: "released", CapsuleRevision: 6}
	second := first
	second.Key = BranchKey{ALegID: "second", PrincipalPartition: "other-owner"}
	second.ExpiresAt = backer.now.Add(3 * time.Minute)
	second.State.PendingPreviewIntent = &PreviewIntent{Key: "second", TargetSourceRevision: 7}
	second.State.PendingJobID = ""
	second.State.PendingJobBranchBinding = ""
	second.State.PendingJobTargetRevision = 0
	second.State.LastReleasedInjection = nil
	expired := second
	expired.Key.ALegID = "expires-first"
	expired.ExpiresAt = backer.now.Add(5 * time.Second)
	expired.State.CapsuleJSON = json.RawMessage(`{"larger":true}`)
	rows := []branchEntry{first, second, expired}
	legacy := seedRegistryLegacy(t, backer, stateVersion, rows)
	if n, err := task21FrozenReadV1(context.Background(), cfg.withDefaults()); err != nil || n != len(rows) {
		t.Fatalf("fixture setup: frozen v1 reader did not accept seed: rows=%d err=%v", n, err)
	}
	admitted, err := publishV1Registry(context.Background(), cfg, backer.exact)
	if err != nil || len(admitted) != len(rows) {
		t.Fatalf("fixture setup: Task 2.1 publication did not stage all three branches: %v", err)
	}
	rows[1].ExpiresAt = legacy.deadline
	// The real v1 snapshot at the sole selector key was replaced. Keep a valid,
	// obsolete copy off-selector and watch for any unselected read or activation.
	backer.cells[task22ObsoleteKey] = legacy
	s := &task22Store{importStore: backer}
	cfg.Store = s
	return s, cfg, rows
}

var task22ObsoleteKey = importKey{aipstate.ScopeGlobal, stateNamespace, "obsolete-v1-fixture"}

func task22SlotKey(i int) importKey {
	return importKey{aipstate.ScopeGlobal, registryNamespace, strconv.Itoa(i)}
}

type task22Store struct {
	*importStore
	reads, writes map[importKey]int
	deletes       int
}

func (s *task22Store) reset() {
	s.start("", 0)
	s.reads, s.writes = make(map[importKey]int), make(map[importKey]int)
	s.deletes = 0
}

func (s *task22Store) Get(ctx context.Context, scope aipstate.Scope, ns, key string, out any) (bool, error) {
	s.reads[importKey{scope, ns, key}]++
	return s.importStore.Get(ctx, scope, ns, key, out)
}

func (s *task22Store) Put(_ context.Context, scope aipstate.Scope, ns, key string, value any, ttl time.Duration) error {
	k := importKey{scope, ns, key}
	s.writes[k]++
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	cell := importCell{raw: raw}
	if ttl > 0 {
		cell.deadline = s.now.Add(ttl)
	}
	s.cells[k] = cell
	return nil
}

func (s *task22Store) Delete(_ context.Context, scope aipstate.Scope, ns, key string) error {
	s.deletes++
	delete(s.cells, importKey{scope, ns, key})
	return nil
}

func (s *task22Store) snapshot() map[importKey]importCell {
	out := make(map[importKey]importCell, len(s.cells))
	for k, v := range s.cells {
		out[k] = importCell{raw: bytes.Clone(v.raw), deadline: v.deadline}
	}
	return out
}

func (s *task22Store) assertReadOnly(t *testing.T, before map[importKey]importCell, complete bool) {
	t.Helper()
	if s.exactReads != 1 || len(s.writes) != 0 || s.deletes != 0 || s.ttlReads != 0 || !reflect.DeepEqual(s.cells, before) {
		t.Fatal("selected reopen did not use one exact selector read and leave backing bytes/deadlines unchanged")
	}
	for k := range s.reads {
		i, err := strconv.Atoi(k.key)
		if err != nil || i < 0 || i >= registrySlotCount || k != task22SlotKey(i) {
			t.Fatal("reopen read outside the selected layout")
		}
	}
	if complete && len(s.reads) != registrySlotCount {
		t.Fatalf("reopen checked %d of %d required slots", len(s.reads), registrySlotCount)
	}
}
