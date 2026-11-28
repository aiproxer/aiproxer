package state

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	aipstate "github.com/aiproxer/aiproxer/pkg/aipsdk/state"
)

func TestV2BranchWriteIsolation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reject bool
	}{{name: "committed"}, {name: "refused", reject: true}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store, cfg, registry, keyA, keyB := newBranchWriteFixture(t)
			a := captureBranch(t, registry, keyA)
			b := captureBranch(t, registry, keyB)
			prior := readBranch(t, registry, a)
			store.backing.now = store.backing.now.Add(time.Second)
			barrier := store.blockSlot(t, 0, tc.reject)

			aDone := make(chan error, 1)
			go func() {
				_, err := registry.update(ctx, a, 0, reviseBranch("new-a", cfg.Now(), cfg.TTL))
				aDone <- err
			}()
			awaitBranchWrite(t, barrier.entered)
			type peerResult struct {
				entry branchEntry
				err   error
			}
			bDone := make(chan peerResult, 1)
			go func() {
				if _, err := registry.update(ctx, b, 0, reviseBranch("new-b", cfg.Now(), cfg.TTL)); err != nil {
					bDone <- peerResult{err: err}
					return
				}
				entry, err := registry.snapshot(b)
				bDone <- peerResult{entry: entry, err: err}
			}()
			var observedB branchEntry
			select {
			case result := <-bDone:
				if result.err != nil || result.entry.State.SourceHighWatermark != "new-b" {
					t.Errorf("peer state before target A release: state=%+v err=%v", result.entry.State, result.err)
				}
				observedB = result.entry
			case <-time.After(time.Second):
				t.Error("eligible peer write and read did not finish before target A release")
				barrier.release()
				<-aDone
				<-bDone
				return
			}
			if got := store.slotWrites(); !reflect.DeepEqual(got, []importKey{task22SlotKey(1)}) {
				t.Errorf("writes while A is blocked = %v", got)
			}
			barrier.release()
			if err := <-aDone; (tc.reject && !errors.Is(err, errImportFault)) || (!tc.reject && err != nil) {
				t.Fatalf("target A error = %v, reject=%v", err, tc.reject)
			}

			observedA := readBranch(t, registry, a)
			if tc.reject {
				assertBranchEntry(t, observedA, prior)
			} else if observedA.State.SourceHighWatermark != "new-a" || !observedA.ExpiresAt.After(prior.ExpiresAt) {
				t.Fatal("target A success did not publish its new state and deadline")
			}
			wantWrites := []importKey{task22SlotKey(1)}
			if !tc.reject {
				wantWrites = append(wantWrites, task22SlotKey(0))
			}
			if got := store.slotWrites(); !reflect.DeepEqual(got, wantWrites) {
				t.Fatalf("writes = %v, want %v", got, wantWrites)
			}
			reopened := reopenBranchRegistry(t, store, cfg)
			assertBranchEntry(t, readBranch(t, reopened, captureBranch(t, reopened, keyA)), observedA)
			assertBranchEntry(t, readBranch(t, reopened, captureBranch(t, reopened, keyB)), observedB)
			if _, err := reopened.snapshot(b); !errors.Is(err, ErrBranchMismatch) {
				t.Fatalf("old owner handle retained authority: %v", err)
			}
			if got := store.slotWrites(); len(got) != 0 {
				t.Fatalf("read-only reopen or live capture wrote %v", got)
			}
		})
	}
}

func TestV2BranchSparseReopenAndStaleCapture(t *testing.T) {
	store, cfg, registry, keyA, keyB := newBranchWriteFixture(t)
	a := captureBranch(t, registry, keyA)
	b := captureBranch(t, registry, keyB)
	deadline := readBranch(t, registry, a).ExpiresAt
	store.backing.now = store.backing.now.Add(time.Second)
	updateBranch(t, registry, b, 0, reviseBranch("keep", cfg.Now(), cfg.TTL))
	store.backing.now = deadline
	if _, err := registry.snapshot(a); !errors.Is(err, ErrBranchNotFound) {
		t.Fatalf("expired branch still visible at equality: %v", err)
	}

	reopened := reopenBranchRegistry(t, store, cfg)
	b = captureBranch(t, reopened, keyB)
	updateBranch(t, reopened, b, 1, reviseBranch("kept-slot", cfg.Now(), cfg.TTL))
	a = captureBranch(t, reopened, keyA)
	if err := reopened.retire(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	replacement := captureBranch(t, reopened, keyA)
	if replacement.incarnation == a.incarnation {
		t.Fatal("reused stable branch did not acquire a fresh incarnation")
	}
	if _, err := reopened.update(t.Context(), a, 0, reviseBranch("stale", cfg.Now(), cfg.TTL)); !errors.Is(err, ErrBranchMismatch) {
		t.Fatalf("stale capture was not rejected: %v", err)
	}
	if _, err := reopened.update(t.Context(), replacement, 1, reviseBranch("wrong revision", cfg.Now(), cfg.TTL)); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("wrong revision was not rejected: %v", err)
	}
	if got := store.slotWrites(); !reflect.DeepEqual(got, []importKey{
		task22SlotKey(1), task22SlotKey(0), task22SlotKey(0), task22SlotKey(0),
	}) {
		t.Fatalf("sparse reopen or reuse wrote the wrong slots: %v", got)
	}
}

func TestV2BranchQuotaReservations(t *testing.T) {
	t.Run("branch", func(t *testing.T) {
		store, cfg, _, keyA, keyB := newBranchWriteFixture(t)
		cfg.MaxEntries = 1
		registry := reopenBranchRegistry(t, store, cfg)
		barrier := store.blockSlot(t, 0, true)
		done := make(chan error, 1)
		ctx := t.Context()
		go func() {
			_, err := registry.capture(ctx, keyA)
			done <- err
		}()
		awaitBranchWrite(t, barrier.entered)
		if _, err := registry.capture(ctx, keyB); !errors.Is(err, ErrBranchLimit) {
			t.Errorf("last branch quota stolen by B: %v", err)
		}
		barrier.release()
		if err := <-done; !errors.Is(err, errImportFault) {
			t.Fatalf("capture did not return the backing error: %v", err)
		}
		captureBranch(t, registry, keyB)
		registry = reopenBranchRegistry(t, store, cfg)
		if _, err := registry.capture(ctx, keyA); !errors.Is(err, ErrBranchLimit) {
			t.Fatalf("B did not retain sole quota after reopen: %v", err)
		}
	})

	t.Run("preview", func(t *testing.T) {
		store, cfg, _, keyA, keyB := newBranchWriteFixture(t)
		cfg.MaxPreviewIntents = 1
		registry := reopenBranchRegistry(t, store, cfg)
		a, b := captureBranch(t, registry, keyA), captureBranch(t, registry, keyB)
		barrier := store.blockSlot(t, 0, true)
		intent := func(entry *branchEntry) (bool, error) {
			entry.State.PendingPreviewIntent = &PreviewIntent{Key: "preview"}
			return true, nil
		}
		done := make(chan error, 1)
		ctx := t.Context()
		go func() {
			_, err := registry.update(ctx, a, 0, intent)
			done <- err
		}()
		awaitBranchWrite(t, barrier.entered)
		if _, err := registry.update(ctx, b, 0, intent); !errors.Is(err, ErrPreviewIntentLimit) {
			t.Errorf("last preview quota stolen by B: %v", err)
		}
		barrier.release()
		if err := <-done; !errors.Is(err, errImportFault) {
			t.Fatalf("preview did not return the backing error: %v", err)
		}
		updateBranch(t, registry, b, 0, intent)
		registry = reopenBranchRegistry(t, store, cfg)
		if record := readBranch(t, registry, captureBranch(t, registry, keyA)); record.State.PendingPreviewIntent != nil {
			t.Fatal("failed intent selection was restored")
		}
		if record := readBranch(t, registry, captureBranch(t, registry, keyB)); record.State.PendingPreviewIntent == nil {
			t.Fatal("successful intent was missing on reopen")
		}
	})
}

func TestV2BranchCapacityReapsOnlyUnreservedExpiredSlots(t *testing.T) {
	store, cfg, _, keyA, keyB := newBranchWriteFixture(t)
	cfg.MaxEntries = 2
	var clock atomic.Int64
	clock.Store(cfg.Now().UnixNano())
	cfg.Now = func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	registry := reopenBranchRegistry(t, store, cfg)
	a, b := captureBranch(t, registry, keyA), captureBranch(t, registry, keyB)
	deadline := readBranch(t, registry, a).ExpiresAt

	clock.Store(cfg.Now().Add(time.Second).UnixNano())
	barrier := store.blockSlot(t, 1, false)
	update := reviseBranch("renewed-b", cfg.Now(), cfg.TTL)
	ctx := t.Context()
	bDone := make(chan error, 1)
	go func() {
		_, err := registry.update(ctx, b, 0, update)
		bDone <- err
	}()
	awaitBranchWrite(t, barrier.entered)
	clock.Store(deadline.UnixNano())
	keyC, keyD := keyA, keyA
	keyC.ALegID, keyD.ALegID = "branch-c", "branch-d"
	c := captureBranch(t, registry, keyC)
	if _, err := registry.capture(ctx, keyD); !errors.Is(err, ErrBranchLimit) {
		t.Errorf("in-flight expired target's slot was available for reuse: %v", err)
	}
	barrier.release()
	if err := <-bDone; err != nil {
		t.Fatal(err)
	}
	if _, err := registry.snapshot(a); !errors.Is(err, ErrBranchNotFound) {
		t.Fatalf("expired branch A retained authority: %v", err)
	}
	if state := readBranch(t, registry, b).State; state.SourceHighWatermark != "renewed-b" {
		t.Fatalf("B did not commit its gated renewal: %+v", state)
	}
	if state := readBranch(t, registry, c); state.Key != keyC {
		t.Fatalf("C did not retain its own committed slot: %+v", state)
	}
	if got := store.slotWrites(); !reflect.DeepEqual(got, []importKey{task22SlotKey(0), task22SlotKey(1)}) {
		t.Fatalf("capacity reconciliation wrote the wrong slots: %v", got)
	}
}

func TestV2BranchRecaptureKeepsExpiredSlotOwnership(t *testing.T) {
	for _, name := range []string{"after_pressure", "after_reopen"} {
		t.Run(name, func(t *testing.T) {
			store, cfg, _, keyA, keyB := newBranchWriteFixture(t)
			cfg.MaxEntries = 2
			registry := reopenBranchRegistry(t, store, cfg)
			a := captureBranch(t, registry, keyA)
			captureBranch(t, registry, keyB)
			store.backing.now = readBranch(t, registry, a).ExpiresAt

			keyC := keyA
			keyC.ALegID = "pressure"
			c := captureBranch(t, registry, keyC)
			var expiredKey BranchKey
			var expiredSlot int
			for i := range 2 {
				slot, err := decodeRegistrySlot(store.backing.cells[task22SlotKey(i)].raw)
				if err != nil || slot == nil {
					t.Fatalf("fixture slot %d: %v", i, err)
				}
				if slot.Key == keyA || slot.Key == keyB {
					expiredKey, expiredSlot = slot.Key, i
				}
			}
			if expiredKey == (BranchKey{}) {
				t.Fatal("fixture lacks an expired occupied slot")
			}
			if err := registry.retire(t.Context(), c); err != nil {
				t.Fatal(err)
			}
			if name == "after_reopen" {
				registry = reopenBranchRegistry(t, store, cfg)
			}
			store.backing.start("", 0)
			current := captureBranch(t, registry, expiredKey)
			if got := store.slotWrites(); !reflect.DeepEqual(got, []importKey{task22SlotKey(expiredSlot)}) {
				t.Fatalf("recapture must replace its expired physical slot in one write: %v", got)
			}
			want := readBranch(t, registry, current)
			reopened := reopenBranchRegistry(t, store, cfg)
			assertBranchEntry(t, readBranch(t, reopened, captureBranch(t, reopened, expiredKey)), want)
			if got := store.slotWrites(); len(got) != 0 {
				t.Fatalf("reopen or live capture wrote %v", got)
			}
		})
	}
}

func TestV2BranchRecaptureWaitsForExactSlotReplacement(t *testing.T) {
	store, cfg, _, keyA, keyB := newBranchWriteFixture(t)
	cfg.MaxEntries = 2
	registry := reopenBranchRegistry(t, store, cfg)
	a, b := captureBranch(t, registry, keyA), captureBranch(t, registry, keyB)
	deadline := readBranch(t, registry, a).ExpiresAt
	store.backing.now = store.backing.now.Add(time.Second)
	updateBranch(t, registry, b, 0, reviseBranch("keep-b", cfg.Now(), cfg.TTL))
	store.backing.now = deadline

	keyC := keyA
	keyC.ALegID = "replacement"
	barrier := store.blockSlot(t, 0, true)
	ctx := t.Context()
	cDone := make(chan error, 1)
	go func() {
		_, err := registry.capture(ctx, keyC)
		cDone <- err
	}()
	awaitBranchWrite(t, barrier.entered)

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := registry.capture(canceled, keyA); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled same-slot waiter returned %v", err)
	}

	type result struct {
		handle branchCapture
		err    error
	}
	aDone := make(chan result, 1)
	aStarted := make(chan struct{})
	go func() {
		close(aStarted)
		handle, err := registry.capture(ctx, keyA)
		aDone <- result{handle: handle, err: err}
	}()
	<-aStarted
	updateBranch(t, registry, b, 1, reviseBranch("independent-b", cfg.Now(), cfg.TTL))

	var aResult result
	select {
	case aResult = <-aDone:
		t.Errorf("recapture did not wait for the replacement of its exact physical slot: %v", aResult.err)
	case <-time.After(30 * time.Millisecond):
		barrier.release()
		aResult = <-aDone
	}
	barrier.release()
	if err := <-cDone; !errors.Is(err, errImportFault) {
		t.Fatalf("replacement did not return the backing refusal: %v", err)
	}
	if aResult.err != nil {
		t.Fatalf("bound slot was not restored after refusal: %v", aResult.err)
	}
	if got := store.slotWrites(); !reflect.DeepEqual(got, []importKey{task22SlotKey(1), task22SlotKey(0)}) {
		t.Fatalf("replacement or recapture changed other slots: %v", got)
	}
	wantA, wantB := readBranch(t, registry, aResult.handle), readBranch(t, registry, b)
	reopened := reopenBranchRegistry(t, store, cfg)
	assertBranchEntry(t, readBranch(t, reopened, captureBranch(t, reopened, keyA)), wantA)
	assertBranchEntry(t, readBranch(t, reopened, captureBranch(t, reopened, keyB)), wantB)
}

func TestV2BranchCaptureRejectsLossyKeyEncoding(t *testing.T) {
	const malformed = "\xff"
	for _, tc := range []struct {
		name      string
		key       BranchKey
		recovered BranchKey
	}{
		{name: "leg", key: BranchKey{AuthoritativeSessionID: "session", ALegID: malformed}, recovered: BranchKey{AuthoritativeSessionID: "session", ALegID: "\uFFFD"}},
		{name: "session", key: BranchKey{AuthoritativeSessionID: malformed, ALegID: "leg"}, recovered: BranchKey{AuthoritativeSessionID: "\uFFFD", ALegID: "leg"}},
		{name: "principal", key: BranchKey{ALegID: "leg", PrincipalPartition: malformed}, recovered: BranchKey{ALegID: "leg", PrincipalPartition: "\uFFFD"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, cfg, registry, _, _ := newBranchWriteFixture(t)
			want := readBranch(t, registry, captureBranch(t, registry, tc.recovered))
			store.backing.start("", 0)
			if _, err := registry.capture(t.Context(), tc.key); !errors.Is(err, ErrInvalidBranchKey) {
				t.Errorf("lossy key did not return ErrInvalidBranchKey: %v", err)
			}
			if writes := store.slotWrites(); len(writes) != 0 {
				t.Errorf("lossy key wrote a slot: %v", writes)
			}
			reopened := reopenBranchRegistry(t, store, cfg)
			assertBranchEntry(t, readBranch(t, reopened, captureBranch(t, reopened, tc.recovered)), want)
			if writes := store.slotWrites(); len(writes) != 0 {
				t.Fatalf("literal replacement character changed on reopen: %v", writes)
			}
		})
	}
}

func reviseBranch(watermark string, now time.Time, ttl time.Duration) func(*branchEntry) (bool, error) {
	return func(entry *branchEntry) (bool, error) {
		entry.State.Revision++
		entry.State.SourceHighWatermark = watermark
		entry.State.UpdatedAt, entry.ExpiresAt = now, now.Add(ttl)
		return true, nil
	}
}

func captureBranch(t *testing.T, registry *branchRegistry, key BranchKey) branchCapture {
	t.Helper()
	handle, err := registry.capture(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	return handle
}

func readBranch(t *testing.T, registry *branchRegistry, handle branchCapture) branchEntry {
	t.Helper()
	entry, err := registry.snapshot(handle)
	if err != nil {
		t.Fatal(err)
	}
	return entry
}

func updateBranch(t *testing.T, registry *branchRegistry, handle branchCapture, revision uint64, update func(*branchEntry) (bool, error)) {
	t.Helper()
	if _, err := registry.update(t.Context(), handle, revision, update); err != nil {
		t.Fatal(err)
	}
}

func assertBranchEntry(t *testing.T, got, want branchEntry) {
	t.Helper()
	if !got.ExpiresAt.Equal(want.ExpiresAt) || got.Key != want.Key || !reflect.DeepEqual(got.State, want.State) {
		t.Fatalf("branch state or exact deadline differs: got %+v, want %+v", got, want)
	}
}

type branchWriteBarrier struct {
	key     importKey
	reject  bool
	entered chan struct{}
	done    chan struct{}
	release func()
}

type branchWriteStore struct {
	aipstate.Store
	backing *importStore
	mu      sync.Mutex
	barrier atomic.Pointer[branchWriteBarrier]
}

func newBranchWriteFixture(t *testing.T) (*branchWriteStore, Config, *branchRegistry, BranchKey, BranchKey) {
	t.Helper()
	backing, cfg, row := newRegistryFixture()
	store := &branchWriteStore{Store: backing, backing: backing}
	cfg.Store = store
	cfg = cfg.withDefaults()
	return store, cfg, reopenBranchRegistry(t, store, cfg), row.Key, BranchKey{ALegID: "peer", PrincipalPartition: "other"}
}

func reopenBranchRegistry(t *testing.T, store *branchWriteStore, cfg Config) *branchRegistry {
	t.Helper()
	selected, err := readV2Registry(t.Context(), cfg, store.backing.exact)
	if err != nil {
		t.Fatal(err)
	}
	store.backing.start("", 0)
	return newBranchRegistry(cfg, selected)
}

func (s *branchWriteStore) blockSlot(t *testing.T, index int, reject bool) *branchWriteBarrier {
	t.Helper()
	b := &branchWriteBarrier{key: task22SlotKey(index), reject: reject, entered: make(chan struct{}), done: make(chan struct{})}
	b.release = sync.OnceFunc(func() { close(b.done) })
	t.Cleanup(b.release)
	s.barrier.Store(b)
	s.backing.start("", 0)
	return b
}

func (s *branchWriteStore) slotWrites() []importKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]importKey(nil), s.backing.slotOrder...)
}

func (s *branchWriteStore) Put(ctx context.Context, scope aipstate.Scope, ns, key string, value any, ttl time.Duration) error {
	if b := s.barrier.Load(); b != nil && b.key == (importKey{scope, ns, key}) && s.barrier.CompareAndSwap(b, nil) {
		close(b.entered)
		<-b.done
		if b.reject {
			return errImportFault
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Store.Put(ctx, scope, ns, key, value, ttl)
}

func (s *branchWriteStore) Get(ctx context.Context, scope aipstate.Scope, ns, key string, out any) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Store.Get(ctx, scope, ns, key, out)
}

func awaitBranchWrite(t *testing.T, entered <-chan struct{}) {
	t.Helper()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("target did not reach the backing write barrier")
	}
}
