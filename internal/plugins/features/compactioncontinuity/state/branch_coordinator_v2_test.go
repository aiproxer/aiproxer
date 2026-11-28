package state

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/auxiliary"
	aipstate "github.com/aiproxer/aiproxer/pkg/aipsdk/state"
)

func TestV2BranchCoordinatorMutationWork(t *testing.T) {
	encodedBytes := make(map[string]int)
	for _, branches := range []int{2, 100, registrySlotCount} {
		t.Run(strconv.Itoa(branches), func(t *testing.T) {
			checkV2BranchCoordinatorMutationWork(t, branches, encodedBytes)
		})
	}
}

func checkV2BranchCoordinatorMutationWork(t *testing.T, branches int, encodedBytes map[string]int) {
	t.Helper()
	ctx := t.Context()
	backing, cfg, seed := newRegistryFixture()
	if _, err := openV2Registry(ctx, cfg, backing.exact); err != nil {
		t.Fatal(err)
	}
	peer := seed
	peer.State.CapsuleJSON = []byte(`{"peer":true}`)
	for slot := 1; slot < branches; slot++ {
		peer.Key.ALegID = "peer-" + strconv.Itoa(slot)
		record := makeRegistryBranch(peer, uint64(10_000+slot))
		if err := backing.Put(ctx, aipstate.ScopeGlobal, registryNamespace, strconv.Itoa(slot), &record, 0); err != nil {
			t.Fatal(err)
		}
	}
	store := &measuredBranchStore{Store: backing}
	cfg.Store = store
	open := func() *BranchCoordinator {
		coordinator, err := NewV2BranchCoordinator(ctx, cfg, backing.exact)
		if err != nil {
			t.Fatal(err)
		}
		return coordinator
	}
	c := open()
	key := seed.Key
	binding := key.Binding()
	slot := task22SlotKey(0)
	measure := func(operation string, write bool, run func() error) {
		t.Helper()
		backing.start("", 0)
		store.encoded = 0
		if err := run(); err != nil {
			t.Fatalf("%s: %v", operation, err)
		}
		var want []importKey
		if write {
			want = []importKey{slot}
		}
		if !reflect.DeepEqual(backing.slotOrder, want) || store.encoded != len(want) || backing.selectorAttempts != 0 {
			t.Fatalf("%s writes=%v encodes=%d selectorWrites=%d, want %v",
				operation, backing.slotOrder, store.encoded, backing.selectorAttempts, want)
		}
		if !write {
			return
		}
		bytes := len(backing.cells[slot].raw)
		if prior, ok := encodedBytes[operation]; ok && bytes != prior {
			t.Fatalf("%s at %d branches encoded %d bytes, want the same %d as the near-empty registry", operation, branches, bytes, prior)
		}
		encodedBytes[operation] = bytes
		t.Logf("%s branches=%d encodes=%d writes=%d bytes=%d", operation, branches, store.encoded, len(want), bytes)
	}

	measure("capture", true, func() error {
		_, err := c.Capture(ctx, key)
		return err
	})
	deadline := readBranch(t, c.registry, c.registry.currentHandle(binding)).ExpiresAt
	backing.now = backing.now.Add(time.Second)
	measure("read and live capture", false, func() error {
		if _, err := c.Capture(ctx, key); err != nil {
			return err
		}
		if _, ok, err := c.Snapshot(ctx, key); err != nil || !ok {
			return fmt.Errorf("captured snapshot absent: %v", err)
		}
		if !readBranch(t, c.registry, c.registry.currentHandle(binding)).ExpiresAt.Equal(deadline) {
			t.Fatal("idempotent capture refreshed deadline")
		}
		return nil
	})
	measure("capsule", true, func() error {
		_, err := c.CommitCapsule(ctx, key, 0, []byte(`{"initial":true}`), [32]byte{1}, "capsule")
		return err
	})
	measure("source", true, func() error {
		_, err := c.CommitSource(ctx, key, 1, []byte(`[ "source" ]`), "source")
		return err
	})
	measure("stale source", false, func() error {
		_, err := c.CommitSource(ctx, key, 0, []byte(`[]`), "stale")
		if !errors.Is(err, ErrRevisionConflict) {
			return fmt.Errorf("want revision conflict, got %v", err)
		}
		return nil
	})
	measure("pending job", true, func() error {
		_, err := c.RecordPendingJob(ctx, key, "job", 1)
		return err
	})
	measure("same job and validation", false, func() error {
		if _, err := c.RecordPendingJob(ctx, key, "job", 1); err != nil {
			return err
		}
		_, err := c.ValidatePendingJobBinding(ctx, key, "job", binding)
		return err
	})
	preview := PreviewIntent{Key: "preview", TargetSourceRevision: 1}
	measure("preview intent", true, func() error {
		_, err := c.RecordPreviewIntent(ctx, key, preview)
		return err
	})
	measure("same preview intent", false, func() error {
		_, err := c.RecordPreviewIntent(ctx, key, preview)
		return err
	})
	injection := InjectionTarget{BoundaryKey: "release", CapsuleRevision: 1}
	measure("pending injection", true, func() error {
		_, err := c.SetPendingInjection(ctx, key, injection)
		return err
	})
	measure("same injection and validation", false, func() error {
		if _, err := c.SetPendingInjection(ctx, key, injection); err != nil {
			return err
		}
		_, err := c.ValidateInjection(ctx, key, injection)
		return err
	})

	before := readBranch(t, c.registry, c.registry.currentHandle(binding))
	measure("reopen with pending work", false, func() error {
		c = open()
		assertBranchEntry(t, readBranch(t, c.registry, c.registry.currentHandle(binding)), before)
		return nil
	})
	measure("bind preview", true, func() error {
		_, err := c.BindPreviewIntent(ctx, key, preview.Key, "transaction")
		return err
	})
	measure("merge", true, func() error {
		_, err := c.CommitCapsuleForJob(ctx, key, "job", binding, 1, []byte(`{"merged":true}`), [32]byte{2}, "merged")
		return err
	})
	watermark := InjectionWatermark{BranchBinding: binding, BoundaryKey: injection.BoundaryKey, CapsuleRevision: injection.CapsuleRevision}
	measure("commit release", true, func() error {
		_, err := c.CommitReleasedInjection(ctx, key, watermark)
		return err
	})
	measure("snapshot committed state", false, func() error {
		state, ok, err := c.Snapshot(ctx, key)
		if err != nil || !ok || state.Revision != 2 || state.PendingJobID != "" || state.PendingInjection != nil || state.PendingPreviewIntent != nil ||
			state.LastCompactionTransaction != "transaction" || state.LastReleasedInjection == nil || *state.LastReleasedInjection != watermark ||
			string(state.CapsuleJSON) != `{"merged":true}` || string(state.SanitizedSourceJSON) != `[ "source" ]` {
			t.Fatalf("committed branch state = %+v, present=%v, err=%v", state, ok, err)
		}
		return nil
	})
	measure("retire", true, func() error {
		return c.Retire(ctx, key)
	})
	measure("retire again and reopen", false, func() error {
		if err := c.Retire(ctx, key); err != nil {
			return err
		}
		c = open()
		if _, ok, err := c.Snapshot(ctx, key); ok || err != nil {
			t.Fatalf("retired branch reopened: present=%v, err=%v", ok, err)
		}
		peer.Key.ALegID = "peer-" + strconv.Itoa(branches-1)
		if state, ok, err := c.Snapshot(ctx, peer.Key); err != nil || !ok || string(state.CapsuleJSON) != string(peer.State.CapsuleJSON) {
			t.Fatalf("surviving peer changed: present=%v state=%+v err=%v", ok, state, err)
		}
		return nil
	})
}

type measuredBranchStore struct {
	aipstate.Store
	encoded int
}

func (s *measuredBranchStore) Put(ctx context.Context, scope aipstate.Scope, ns, key string, value any, ttl time.Duration) error {
	if _, ok := value.(*registryBranch); !ok {
		return fmt.Errorf("steady-state write requires one typed branch encode, got %T", value)
	}
	s.encoded++
	return s.Store.Put(ctx, scope, ns, key, value, ttl)
}

func TestV2BranchCoordinatorRejectsLossyStateStrings(t *testing.T) {
	type mutation func(context.Context, *BranchCoordinator, BranchKey, string) (BranchState, error)
	for _, operation := range []struct {
		name  string
		apply mutation
	}{
		{name: "pending_job", apply: func(ctx context.Context, c *BranchCoordinator, key BranchKey, value string) (BranchState, error) {
			return c.RecordPendingJob(ctx, key, auxiliary.JobID(value), 1)
		}},
		{name: "preview_key", apply: func(ctx context.Context, c *BranchCoordinator, key BranchKey, value string) (BranchState, error) {
			return c.RecordPreviewIntent(ctx, key, PreviewIntent{Key: value, TargetSourceRevision: 1})
		}},
		{name: "injection_boundary", apply: func(ctx context.Context, c *BranchCoordinator, key BranchKey, value string) (BranchState, error) {
			return c.SetPendingInjection(ctx, key, InjectionTarget{BoundaryKey: value, CapsuleRevision: 1})
		}},
		{name: "source_watermark", apply: func(ctx context.Context, c *BranchCoordinator, key BranchKey, value string) (BranchState, error) {
			return c.CommitSource(ctx, key, 1, []byte(`[ "source" ]`), value)
		}},
		{name: "compaction_transaction", apply: func(ctx context.Context, c *BranchCoordinator, key BranchKey, value string) (BranchState, error) {
			return c.BindPreviewIntent(ctx, key, "preview", value)
		}},
	} {
		t.Run(operation.name, func(t *testing.T) {
			verifiesV2StateString(t, operation.name, operation.apply)
		})
	}
}

func verifiesV2StateString(t *testing.T, operation string, apply func(context.Context, *BranchCoordinator, BranchKey, string) (BranchState, error)) {
	t.Helper()
	ctx := t.Context()
	backing, cfg, seed := newRegistryFixture()
	open := func() *BranchCoordinator {
		c, err := NewV2BranchCoordinator(ctx, cfg, backing.exact)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	c := open()
	key := seed.Key
	if _, err := c.Capture(ctx, key); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CommitCapsule(ctx, key, 0, []byte(`{}`), [32]byte{1}, ""); err != nil {
		t.Fatal(err)
	}
	if operation == "compaction_transaction" {
		if _, err := c.RecordPreviewIntent(ctx, key, PreviewIntent{Key: "preview", TargetSourceRevision: 1}); err != nil {
			t.Fatal(err)
		}
	}
	handle := c.registry.currentHandle(key.Binding())
	before := readBranch(t, c.registry, handle)
	backing.now = backing.now.Add(time.Second)
	backing.start("", 0)
	if _, err := apply(ctx, c, key, "\xff"); !errors.Is(err, ErrInvalidState) || len(backing.slotOrder) != 0 {
		t.Errorf("lossy state must refuse before writes: err=%v writes=%v", err, backing.slotOrder)
	}
	live := readBranch(t, c.registry, handle)
	reopened := open()
	restored := readBranch(t, reopened.registry, reopened.registry.currentHandle(key.Binding()))
	if !reflect.DeepEqual(live, before) || !reflect.DeepEqual(restored, before) {
		t.Fatalf("rejected mutation changed live or reopened state: live=%+v restored=%+v", live.State, restored.State)
	}

	backing.start("", 0)
	c = reopened
	want, err := apply(ctx, c, key, "\uFFFD")
	if err != nil || len(backing.slotOrder) != 1 {
		t.Fatalf("literal U+FFFD must be accepted and written once: err=%v writes=%v", err, backing.slotOrder)
	}
	c = open()
	got, found, err := c.Snapshot(ctx, key)
	if err != nil || !found || !reflect.DeepEqual(got, want) {
		t.Fatalf("literal U+FFFD did not round-trip: got=%+v want=%+v found=%v err=%v", got, want, found, err)
	}
}

func TestV2JobDisposalHoldsOnlyItsCapturedAuthority(t *testing.T) {
	store, cfg, _, keyA, keyB := newBranchWriteFixture(t)
	cfg.MaxEntries = 2
	var clock atomic.Int64
	clock.Store(cfg.Now().UnixNano())
	cfg.Now = func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	ctx := t.Context()
	coordinator, err := NewV2BranchCoordinator(ctx, cfg, store.backing.exact)
	if err != nil {
		t.Fatal(err)
	}
	a, err := coordinator.CaptureBranch(ctx, keyA)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.Capture(ctx, keyB); err != nil {
		t.Fatal(err)
	}
	expiry := cfg.Now().Add(cfg.TTL)
	clock.Store(cfg.Now().Add(time.Second).UnixNano())
	if _, err := coordinator.CommitSource(ctx, keyB, 0, []byte(`["peer"]`), "initial-b"); err != nil {
		t.Fatal(err)
	}

	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	disposed := make(chan error, 1)
	go func() {
		disposed <- coordinator.WithCurrentCapture(a, func() {
			close(entered)
			<-release
		})
	}()
	awaitBranchWrite(t, entered)
	clock.Store(expiry.UnixNano())
	keyC := keyA
	keyC.ALegID = "replacement"
	peerDone := make(chan error, 1)
	go func() {
		_, err := coordinator.CommitSource(ctx, keyB, 0, []byte(`["peer"]`), "advanced-b")
		if err == nil {
			_, err = coordinator.Capture(ctx, keyC)
		}
		peerDone <- err
	}()
	select {
	case err := <-peerDone:
		if err != ErrBranchLimit {
			t.Errorf("expiry released a slot with an in-flight owned disposal or blocked its peer: %v", err)
		}
	case <-time.After(time.Second):
		t.Error("owned disposal blocked an unrelated branch")
		unblock()
		<-disposed
		<-peerDone
		return
	}
	unblock()
	if err := <-disposed; err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.Capture(ctx, keyC); err != nil {
		t.Fatalf("completed disposition did not release expired slot: %v", err)
	}
}
