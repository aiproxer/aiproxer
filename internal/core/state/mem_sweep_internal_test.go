package state

import (
	"context"
	"fmt"
	"testing"
	"time"

	aipstate "github.com/aiproxer/aiproxer/pkg/aipsdk/state"
)

func TestMemPutSweepsExpiredEntries(t *testing.T) {
	t.Parallel()
	now := time.Unix(1700, 0)
	store, ok := NewMem(func() time.Time { return now }).(*memStore)
	if !ok {
		t.Fatal("NewMem must return the stock memory store")
	}
	store.sweepAfterPuts = 2
	ctx := context.Background()
	for i := range 3 {
		if err := store.Put(ctx, aipstate.ScopeGlobal, "ns", fmt.Sprintf("k%d", i), "v", time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(2 * time.Hour)
	if err := store.Put(ctx, aipstate.ScopeGlobal, "ns", "fresh", "v", 0); err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.data) != 1 {
		t.Fatalf("retained entries = %d, want 1 (expired entries must be swept on Put)", len(store.data))
	}
	if _, ok := store.data[memKey{scope: aipstate.ScopeGlobal, ns: "ns", key: "fresh"}]; !ok {
		t.Fatal("fresh entry must survive the sweep")
	}
}
