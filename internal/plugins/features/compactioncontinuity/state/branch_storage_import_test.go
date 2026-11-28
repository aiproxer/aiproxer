package state

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	aipstate "github.com/aiproxer/aiproxer/pkg/aipsdk/state"
)

const (
	importV1Namespace = "aip.compaction-continuity/branch-coordinator/v1"
	importV1Key       = "process"
)

type importKey struct {
	scope   aipstate.Scope
	ns, key string
}

var (
	importSelector = importKey{aipstate.ScopeGlobal, importV1Namespace, importV1Key}
	errImportFault = errors.New("injected prepublication store fault")
)

type importCell struct {
	raw      []byte
	deadline time.Time
}

type importStore struct {
	now                                                     time.Time
	cells                                                   map[importKey]importCell
	slotWrites, slotReads                                   map[importKey]int
	slotOrder                                               []importKey
	mode                                                    string
	failWrite, selectorAttempts, selectorWrites, exactReads int
	faulted                                                 bool
	selectorGets, ttlReads                                  int
	slotCount                                               int
	advanceAtReadback                                       time.Time
}

func (s *importStore) start(mode string, failWrite int) {
	s.mode, s.failWrite = mode, failWrite
	s.slotWrites, s.slotReads = make(map[importKey]int), make(map[importKey]int)
	s.slotOrder = nil
	s.selectorAttempts, s.selectorWrites, s.exactReads = 0, 0, 0
	s.faulted = false
	s.selectorGets, s.ttlReads = 0, 0
}

func (s *importStore) lookup(k importKey) (importCell, bool) {
	c, ok := s.cells[k]
	if ok && !c.deadline.IsZero() && !s.now.Before(c.deadline) {
		delete(s.cells, k)
		return importCell{}, false
	}
	return c, ok
}

func (s *importStore) exact(_ context.Context, out any) (bool, time.Time, error) {
	s.exactReads++
	c, ok := s.lookup(importSelector)
	if !ok {
		return false, time.Time{}, nil
	}
	if out != nil {
		if err := json.Unmarshal(c.raw, out); err != nil {
			return true, time.Time{}, err
		}
	}
	return true, c.deadline, nil
}

func (s *importStore) Get(_ context.Context, scope aipstate.Scope, ns, key string, out any) (bool, error) {
	k := importKey{scope, ns, key}
	if k == importSelector {
		s.selectorGets++
	} else {
		if s.mode == "readback" && s.slotWrites[k] == 1 {
			s.faulted = true
			return false, errImportFault
		}
		if s.slotWrites[k] == 1 {
			s.slotReads[k]++
			if len(s.slotReads) == s.slotCount && !s.advanceAtReadback.IsZero() {
				s.now = s.advanceAtReadback
			}
		}
	}
	c, ok := s.lookup(k)
	if !ok || out == nil {
		return ok, nil
	}
	return true, json.Unmarshal(c.raw, out)
}

func (s *importStore) Put(_ context.Context, scope aipstate.Scope, ns, key string, value any, ttl time.Duration) error {
	k := importKey{scope, ns, key}
	if k == importSelector {
		s.selectorAttempts++
		if s.selectorAttempts != 1 || len(s.slotWrites) != s.slotCount || len(s.slotReads) != s.slotCount || ttl != 0 {
			return errors.New("selector attempted without complete write/readback or without nonexpiring TTL")
		}
		for slot, n := range s.slotWrites {
			if n != 1 || s.slotReads[slot] == 0 {
				return errors.New("selector attempted without verifying every staged slot")
			}
		}
		if s.mode == "selector" {
			s.faulted = true
			return errImportFault
		}
	} else {
		s.slotOrder = append(s.slotOrder, k)
		if len(s.slotOrder) == s.failWrite {
			s.faulted = true
			return errImportFault
		}
		if scope != aipstate.ScopeGlobal || ttl != 0 {
			return errors.New("slot must be global with no backing TTL")
		}
	}
	var raw []byte
	var err error
	if b, ok := value.([]byte); ok {
		raw = bytes.Clone(b)
	} else {
		raw, err = json.Marshal(value)
	}
	if err != nil {
		return err
	}
	s.cells[k] = importCell{raw: raw}
	if k == importSelector {
		s.selectorWrites++
	} else {
		s.slotWrites[k]++
	}
	return nil
}

func (*importStore) Delete(context.Context, aipstate.Scope, string, string) error {
	return errors.New("unexpected delete during import")
}

func (s *importStore) InspectTTL(context.Context, aipstate.Scope, string, string) (time.Duration, bool, error) {
	s.ttlReads++
	return 0, false, errors.New("import must not reconstruct deadline from TTL")
}

func TestV2SelectorOwnsImport(t *testing.T) {
	ctx := context.Background()
	start := time.Unix(1_700_000_000, 123).UTC()
	backing := start.Add(20 * time.Second)
	equality := start.Add(5 * time.Second)
	row := func(id string, expires time.Time, revision uint64) branchEntry {
		key, err := NewBranchKey("session", id, "")
		if err != nil {
			t.Fatal(err)
		}
		return branchEntry{Key: key, ExpiresAt: expires, State: BranchState{Revision: revision, UpdatedAt: start}}
	}
	old := []branchEntry{
		row("backing-wins", start.Add(time.Minute), 1),
		row("branch-wins", start.Add(12*time.Second), 2),
		row("expires-in-stage", equality, 3),
	}
	seed := func(t *testing.T, s *importStore, version int, rows []branchEntry, deadline time.Time) importCell {
		t.Helper()
		b, err := json.Marshal(struct {
			Version int           `json:"version"`
			Entries []branchEntry `json:"entries"`
		}{version, rows})
		if err != nil {
			t.Fatal(err)
		}
		s.cells[importSelector] = importCell{bytes.Clone(b), deadline}
		return importCell{b, deadline}
	}
	for _, tc := range []struct {
		name, mode string
		failWrite  int
	}{
		{"first_write", "write", 1},
		{"middle_write", "write", task21SlotCount / 2},
		{"last_write", "write", task21SlotCount},
		{"readback", "readback", 0},
		{"selector", "selector", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &importStore{now: start, cells: make(map[importKey]importCell), slotCount: task21SlotCount}
			cfg := Config{Store: s, Now: func() time.Time { return s.now }, MaxEntries: len(old), MaxPreviewIntents: DefaultMaxPreviewIntents, TTL: DefaultTTL, MaxSourceBytes: DefaultMaxSourceBytes, MaxCapsuleBytes: DefaultMaxCapsuleBytes}
			before := seed(t, s, 1, old, backing)
			s.start(tc.mode, tc.failWrite)
			live, err := task21Publish(ctx, cfg, s.exact)
			if !s.faulted {
				t.Fatalf("2045 TASK 2.1 RED: %s fault not reached; import result: %v", tc.name, err)
			}
			if err == nil || len(live) != 0 || s.selectorWrites != 0 || s.exactReads != 1 {
				t.Fatalf("failed import exposed state or did not use one exact read: live=%d err=%v selectorWrites=%d exactReads=%d", len(live), err, s.selectorWrites, s.exactReads)
			}
			if s.selectorGets != 0 || s.ttlReads != 0 {
				t.Fatal("failed import read the selector outside the exact-read contract")
			}
			if tc.failWrite > 0 && len(s.slotOrder) != tc.failWrite {
				t.Fatalf("after failed slot write: %d attempts, want %d", len(s.slotOrder), tc.failWrite)
			}
			wantSelectorAttempts := 0
			if tc.mode == "selector" {
				wantSelectorAttempts = 1
			}
			if s.selectorAttempts != wantSelectorAttempts {
				t.Fatalf("selector attempts=%d want %d", s.selectorAttempts, wantSelectorAttempts)
			}
			after, found := s.lookup(importSelector)
			if !found || !bytes.Equal(before.raw, after.raw) || !after.deadline.Equal(before.deadline) {
				t.Fatal("prepublication fault changed old selector bytes or its exact backing deadline")
			}
			if n, err := task21FrozenReadV1(ctx, cfg); err != nil || n != len(old) {
				t.Fatalf("frozen v1 load after refusal: live=%d err=%v", n, err)
			}

			staleSlots := append([]importKey(nil), s.slotOrder...)

			// Replace v1 on the same backer before retry. Both a revision and the
			// backing deadline change; an old branch is removed and one is added.
			newBacking := backing.Add(3 * time.Second)
			current := []branchEntry{old[0], row("new-short", old[1].ExpiresAt, 22), old[2]}
			current[0].State.Revision = 11
			seed(t, s, 1, current, newBacking)
			s.start("", 0)
			s.advanceAtReadback = equality
			live, err = task21Publish(ctx, cfg, s.exact)
			if err != nil {
				t.Fatal(err)
			}
			if s.exactReads != 1 || s.selectorWrites != 1 || s.selectorAttempts != 1 || len(s.slotOrder) != task21SlotCount {
				t.Fatalf("retry did not re-read and republish a complete layout: reads=%d writes=%d attempts=%d slots=%d", s.exactReads, s.selectorWrites, s.selectorAttempts, len(s.slotOrder))
			}
			if s.selectorGets != 0 || s.ttlReads != 0 {
				t.Fatal("successful import read the selector outside the exact-read contract")
			}
			for _, k := range staleSlots {
				if s.slotWrites[k] != 1 {
					t.Fatalf("retry did not overwrite previously attempted slot %q", k.key)
				}
			}
			if !s.now.Equal(equality) || len(live) != 2 {
				t.Fatalf("publication equality: clock=%s live=%d, want %s and 2", s.now, len(live), equality)
			}
			want := map[string]branchEntry{current[0].Key.Binding(): current[0], current[1].Key.Binding(): current[1]}
			e := want[current[0].Key.Binding()]
			e.ExpiresAt = newBacking
			want[e.Key.Binding()] = e
			check := func(label string, rows []branchEntry) {
				t.Helper()
				seen := make(map[string]bool)
				for _, got := range rows {
					k := got.Key.Binding()
					w, ok := want[k]
					if !ok || seen[k] || got.Key != w.Key || got.State.Revision != w.State.Revision || !got.ExpiresAt.Equal(w.ExpiresAt) {
						t.Fatalf("%s: unexpected, duplicate or stale row %s rev=%d deadline=%s", label, got.Key.ALegID, got.State.Revision, got.ExpiresAt)
					}
					seen[k] = true
				}
				if len(seen) != len(want) {
					t.Fatalf("%s: %d rows, want %d", label, len(seen), len(want))
				}
			}
			check("admitted at publication", live)
			var stored []branchEntry
			var expiredRows int
			for k := range s.slotWrites {
				cell := s.cells[k]
				e, occupied, err := task21DecodeSlot(cell.raw)
				if err != nil || !cell.deadline.IsZero() {
					t.Fatalf("slot %s: decode=%v deadline=%s", k.key, err, cell.deadline)
				}
				if occupied && e.Key.Binding() == current[2].Key.Binding() && e.ExpiresAt.Equal(equality) {
					expiredRows++
					if expiredRows > 1 {
						t.Fatal("duplicate expired branch in staged slots")
					}
					continue // An expired physical row is allowed; it cannot be admitted.
				}
				if occupied {
					stored = append(stored, e)
				}
			}
			check("slot bytes", stored)
			var header struct {
				Version int `json:"version"`
			}
			c, found := s.lookup(importSelector)
			if !found || !c.deadline.IsZero() || json.Unmarshal(c.raw, &header) != nil || header.Version != 2 {
				t.Fatal("same selector key is not a nonexpiring v2 selector")
			}
			if _, err := task21FrozenReadV1(ctx, cfg); !errors.Is(err, ErrInvalidState) || !strings.Contains(err.Error(), "unsupported version or entry bound") {
				t.Fatalf("frozen stock v1 reader did not refuse v2 selector: %v", err)
			}
		})
	}
}
