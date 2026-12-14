package leasestore

import (
	"container/heap"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/aiproxer/aiproxer/internal/core/concurrencyauthority/domain"
)

func TestMemoryExpiryChoosesClockViews(t *testing.T) {
	now := time.Now()
	wall := now.Round(0)
	require.True(t, hasMonotonic(now))
	require.False(t, hasMonotonic(wall))

	// Model a wall jump by assigning independent time coordinates to each view.
	// Ordinary time.Time constructors cannot synthesize that jump on a real row.
	b := expiryBucket{mirror: expiryHeap{wallOrder: true}}
	heap.Push(&b.mono, expiryEntry{key: "wall-first", deadline: now.Add(time.Second)})
	heap.Push(&b.mono, expiryEntry{key: "mono-first", deadline: now.Add(-time.Second)})
	heap.Push(&b.mirror, expiryEntry{key: "mono-first", deadline: now.Add(time.Second)})
	heap.Push(&b.mirror, expiryEntry{key: "wall-first", deadline: now.Add(-time.Second)})

	wallViews := b.forNow(wall)
	monoViews := b.forNow(now)
	require.Same(t, &b.wall, wallViews[0])
	require.Same(t, &b.wall, monoViews[0])
	require.Equal(t, "wall-first", wallViews[1].entries[0].key)
	require.Equal(t, "mono-first", monoViews[1].entries[0].key)
	require.False(t, wall.Before(wallViews[1].entries[0].deadline))
	require.False(t, now.Before(monoViews[1].entries[0].deadline))
}

func TestExpiryEligibleZeroLease(t *testing.T) {
	// replaceLeaseLockedWithKey passes the zero lease as the previous value
	// for a new key; replaceExpiryLocked must never touch the zero bucket.
	require.False(t, expiryEligible(domain.Lease{}))
}

func TestMemoryExpiryUsesRawKeyAndDropsLegacyViews(t *testing.T) {
	s := NewMemory(MemoryConfig{StoreID: "store"})
	now := time.Now()
	key := s.key(" raw key ")
	unknown := domain.LeaseState("other")
	row := domain.Lease{LeaseID: "row-id", RuleID: " A ", ExpiresAt: now, State: unknown}
	dimension := string(row.Dimensions.Key())
	bucket := leaseBucket{store: "store", rule: row.RuleID, dimension: dimension}

	s.state.mu.Lock()
	defer s.state.mu.Unlock()
	s.replaceLeaseLocked(key, row)
	b := s.state.expiry[bucket]
	require.NotNil(t, b)
	require.Equal(t, []expiryEntry{{key: key, deadline: now}}, b.mono.entries)
	require.Equal(t, b.mono.entries, b.mirror.entries)
	require.False(t, row.IsLive(now.Add(-time.Nanosecond)))
	s.reclaimLocked("A", dimension, now)
	require.Equal(t, unknown, s.state.leases[key].State)
	s.reclaimLocked(row.RuleID, dimension, now.Round(0))
	require.Equal(t, domain.LeaseStateExpired, s.state.leases[key].State)
	require.Empty(t, s.state.expiry)

	s.replaceLeaseLocked(key, row)
	require.Len(t, s.state.expiry, 1)
	s.replaceLeaseLocked(s.key("ambiguous\x00tail"), row)
	require.True(t, s.state.legacy)
	require.Nil(t, s.state.expiry)
	s.reclaimLocked(row.RuleID, dimension, now)
	require.Equal(t, domain.LeaseStateExpired, s.state.leases[key].State)
	require.Equal(t, domain.LeaseStateExpired, s.state.leases[s.key("ambiguous\x00tail")].State)
	require.Nil(t, s.state.expiry)
}
