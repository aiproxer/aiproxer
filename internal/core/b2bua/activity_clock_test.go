package b2bua

import (
	"errors"
	"slices"
	"testing"
	"time"
)

func TestMemoryStore_MixedClockFallsBackBeforeCreateSweep(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const ttl = time.Minute
	start := time.Now()
	if !hasMonotonicReading(start) {
		t.Skip("time.Now has no monotonic reading on this host")
	}
	now := start
	samples := 0
	store, err := NewMemoryStore(MemoryStoreOptions{TTL: ttl, MaxLegs: 2, Now: func() time.Time {
		samples++
		return now
	}})
	if err != nil {
		t.Fatal(err)
	}
	var retired []string
	store.SetALegRetirementObserver(func(id string) {
		retired = append(retired, id)
		if _, err := store.FetchALeg(ctx, id); !errors.Is(err, ErrALegNotFound) {
			t.Errorf("retired leg still visible: %v", err)
		}
	})
	create := func(key string) string {
		t.Helper()
		before := samples
		leg, err := store.CreateALeg(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		if samples-before != 1 {
			t.Fatalf("CreateALeg sampled clock %d times, want 1", samples-before)
		}
		return leg.ALegID
	}
	expiring := create("expiring")
	now = start.Add(time.Second)
	oldestLive := create("oldest-live")
	if len(store.activity) != 2 {
		t.Fatal("consistent monotonic clock did not use the index")
	}

	now = start.Add(ttl).Round(0)
	create("at-expiry")
	if !slices.Equal(retired, []string{expiring}) {
		t.Fatalf("exact-expiry retirement: got %v, want %s", retired, expiring)
	}
	if store.activity != nil {
		t.Fatal("mixed clock kept the activity index after CreateALeg")
	}

	now = start.Add(ttl + time.Nanosecond)
	create("at-capacity")
	if !slices.Equal(retired, []string{expiring, oldestLive}) {
		t.Fatalf("retirements: got %v, want [%s %s]", retired, expiring, oldestLive)
	}
	if store.activity != nil {
		t.Fatal("legacy mode must remain latched after the clock changes back")
	}
}
