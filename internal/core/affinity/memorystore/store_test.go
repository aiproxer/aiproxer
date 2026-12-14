package memorystore

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/affinity"
)

func TestStoreRoundTripDeleteAndCancel(t *testing.T) {
	t.Parallel()
	s := New()
	key := affinity.Key{Scope: affinity.ScopeSession, ID: "s1"}
	b := affinity.Binding{Key: key, BackendID: "be1", CandidateKey: "be1:m"}
	if err := s.Set(context.Background(), b); err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.Get(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || got != b {
		t.Fatalf("got (%+v, %v) want (%+v, true)", got, ok, b)
	}
	if err := s.Delete(context.Background(), key); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.Get(context.Background(), key); err != nil || ok {
		t.Fatalf("after delete ok=%v err=%v", ok, err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.Set(canceled, b); err == nil {
		t.Fatal("expected canceled context error")
	}
}

func TestStoreEvictOldest(t *testing.T) {
	t.Parallel()
	s := New()
	ctx := context.Background()
	now := time.Now()
	oldest := affinity.Key{Scope: affinity.ScopeSession, ID: "oldest"}
	middle := affinity.Key{Scope: affinity.ScopeSession, ID: "middle"}
	newest := affinity.Key{Scope: affinity.ScopeClient, ID: "newest"}
	for _, b := range []affinity.Binding{
		{Key: newest, BackendID: "be", UpdatedAt: now},
		{Key: oldest, BackendID: "be", UpdatedAt: now.Add(-time.Hour)},
		{Key: middle, BackendID: "be", UpdatedAt: now.Add(-time.Minute)},
	} {
		if err := s.Set(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	key, ok := s.EvictOldest()
	if !ok || key != oldest {
		t.Fatalf("EvictOldest = (%v, %v), want (%v, true)", key, ok, oldest)
	}
	if s.Len() != 2 {
		t.Fatalf("Len = %d, want 2", s.Len())
	}
	if _, ok, err := s.Get(ctx, oldest); err != nil || ok {
		t.Fatalf("evicted binding ok=%v err=%v, want miss", ok, err)
	}
	if _, ok, err := s.Get(ctx, newest); err != nil || !ok {
		t.Fatalf("newest binding ok=%v err=%v, want hit", ok, err)
	}
	if _, ok := (&Store{}).EvictOldest(); ok {
		t.Fatal("EvictOldest on empty store must report false")
	}

	// Equal timestamps break ties deterministically by scope, then ID.
	tied := New()
	for _, b := range []affinity.Binding{
		{Key: affinity.Key{Scope: affinity.ScopeSession, ID: "a-id"}, BackendID: "be", UpdatedAt: now},
		{Key: affinity.Key{Scope: affinity.ScopeClient, ID: "z-id"}, BackendID: "be", UpdatedAt: now},
	} {
		if err := tied.Set(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	key, ok = tied.EvictOldest()
	want := affinity.Key{Scope: affinity.ScopeClient, ID: "z-id"}
	if !ok || key != want {
		t.Fatalf("EvictOldest tie-break = (%v, %v), want (%v, true)", key, ok, want)
	}
}

func TestStoreConcurrentAccess(t *testing.T) {
	t.Parallel()
	s := New()
	const n = 64
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			key := affinity.Key{Scope: affinity.ScopeClient, ID: fmt.Sprintf("u-%d", i%8)}
			_ = s.Set(context.Background(), affinity.Binding{Key: key, BackendID: fmt.Sprintf("be-%d", i), CandidateKey: "k"})
			_, _, _ = s.Get(context.Background(), key)
		})
	}
	wg.Wait()
}
