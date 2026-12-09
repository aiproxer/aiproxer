package b2bua_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
)

func TestMemoryStore_ActivityOrdersCapacityAndExpiry(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	start := time.Unix(1000, 0)
	now := start
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{
		Now: func() time.Time { return now }, TTL: time.Minute, MaxLegs: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	create := func(key string) string {
		t.Helper()
		leg, err := store.CreateALeg(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		return leg.ALegID
	}
	var retired []string
	store.SetALegRetirementObserver(func(id string) {
		retired = append(retired, id)
		if _, err := store.FetchALeg(ctx, id); !errors.Is(err, b2bua.ErrALegNotFound) {
			t.Errorf("retired leg still visible: %v", err)
		}
	})
	checkRetired := func(want ...string) {
		t.Helper()
		if !slices.Equal(retired, want) {
			t.Fatalf("retired %v, want %v", retired, want)
		}
		retired = nil
	}

	a, b := create("a"), create("b")
	now = start.Add(time.Second)
	c := create("c")
	checkRetired(min(a, b))
	survivor := max(a, b)

	now = start.Add(2 * time.Second)
	if _, err := store.Clear(ctx, survivor, start.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	now = start.Add(-time.Second)
	checkRetired(create("backdated"))

	now = start.Add(time.Second + time.Minute)
	create("at-c-expiry")
	checkRetired(c)
	now = start.Add(2*time.Second + time.Minute)
	create("at-survivor-expiry")
	checkRetired(survivor)
}
