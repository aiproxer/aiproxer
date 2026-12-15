package leasestore

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/aiproxer/aiproxer/internal/core/concurrencyauthority/app"
	"github.com/aiproxer/aiproxer/internal/core/concurrencyauthority/domain"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

func TestMemoryMembershipTransitionsMatchLegacy(t *testing.T) {
	ctx := t.Context()
	const ttl = time.Minute
	now := time.Unix(1000, 0)
	indexed, legacy := NewMemoryState(), NewMemoryState()
	legacy.legacy = true
	a := NewMemory(MemoryConfig{StoreID: "store", State: indexed})
	b := NewMemory(MemoryConfig{StoreID: "store", State: legacy})
	alias := func(s *MemoryStore) *MemoryStore { return NewMemory(MemoryConfig{StoreID: "store", State: s.state}) }
	other := func(s *MemoryStore) *MemoryStore { return NewMemory(MemoryConfig{StoreID: "other", State: s.state}) }
	check := func(name string, op func(*MemoryStore) (any, error)) {
		t.Helper()
		want, wantErr := op(b)
		got, gotErr := op(a)
		require.Equal(t, wantErr, gotErr, name)
		require.Equal(t, want, got, name)
		require.Equal(t, legacy.leases, indexed.leases, name)
		assertMemoryMembership(t, indexed)
	}
	lease := func(id, rule, principal string) domain.Lease {
		return domain.NewLease(domain.NewLeaseParams{
			LeaseID: id, RuleID: rule, LogicalID: id, Now: now,
			TTL: ttl, Dimensions: domain.Dimensions{Principal: scope.Known(principal)},
		})
	}
	single := func(c context.Context, id, rule, who string, limit int) func(*MemoryStore) (any, error) {
		return func(s *MemoryStore) (any, error) {
			l := lease(id, rule, who)
			return s.Acquire(c, app.AcquireCommand{Lease: l, RuleID: rule, Dimensions: l.Dimensions, Limit: limit, Now: now})
		}
	}
	member := func(id, rule string, limit int, mode domain.RuleMode) app.AcquireSetMember {
		l := lease(id, rule, "target")
		return app.AcquireSetMember{Lease: l, RuleID: rule, Dimensions: l.Dimensions, Limit: limit, Mode: mode}
	}
	set := func(id string, members ...app.AcquireSetMember) func(*MemoryStore) (any, error) {
		return func(s *MemoryStore) (any, error) {
			return alias(s).AcquireSet(ctx, app.AcquireSetCommand{SetID: id, RequestID: id, Members: members, TTL: ttl, RenewBefore: 15 * time.Second, Now: now})
		}
	}
	renew := func(gen int64) func(*MemoryStore) (any, error) {
		return func(s *MemoryStore) (any, error) {
			return alias(s).Renew(ctx, app.RenewCommand{LeaseID: "single", ExpectedGeneration: gen, TTL: ttl, Now: now})
		}
	}
	renewSet := func(gen int64) func(*MemoryStore) (any, error) {
		return func(s *MemoryStore) (any, error) {
			return s.RenewSet(ctx, app.RenewSetCommand{SetID: "holder", ExpectedGeneration: gen, TTL: ttl, RenewBefore: 15 * time.Second, Now: now})
		}
	}
	strict, advisory := domain.RuleModeStrict, domain.RuleModeAdvisory
	check("different store same ID", func(s *MemoryStore) (any, error) { return single(ctx, "single", "B", "target", 1)(other(s)) })
	check("insert", single(ctx, "single", "C", "one", 1))
	check("replay", single(ctx, "single", "C", "one", 1))
	check("renew CAS miss", renew(9))
	check("renew", renew(1))
	check("release", func(s *MemoryStore) (any, error) {
		return s.Release(ctx, app.ReleaseCommand{LeaseID: "single", Now: now})
	})
	check("renew terminal", renew(2))
	check("same key moves bucket", single(ctx, "single", "D", "two", 1))
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	check("canceled acquire", single(canceled, "cancel", "D", "three", 1))
	check("grant two-member set in sorted order", set("holder", member("b", "B", 1, strict), member("c", "C", 1, strict)))
	check("set replay", set("holder", member("b", "B", 1, strict), member("c", "C", 1, strict)))
	check("mark uncertain", func(s *MemoryStore) (any, error) { return nil, alias(s).MarkSetUncertain(ctx, "holder", now) })
	now = now.Add(ttl)
	check("strict deny at uncertain expiry without partial member", set("denied", member("probe-b", "B", 1, strict), member("probe-a", "A", 1, strict)))
	_, exists := indexed.leases[a.key("probe-a")]
	require.False(t, exists)
	require.Nil(t, indexed.sets[leaseSetBucket{store: "store", id: "denied"}])
	check("A still available", single(ctx, "free-a", "A", "target", 1))
	check("advisory B proceeds", set("advisory", member("advisory-b", "B", 1, advisory)))
	check("set renewal CAS miss", renewSet(9))
	check("set renew recovers uncertain", renewSet(1))
	releaseSet := func(s *MemoryStore) (any, error) {
		return alias(s).ReleaseSet(ctx, app.ReleaseSetCommand{SetID: "holder", Now: now})
	}
	check("release set", releaseSet)
	check("release set replay", releaseSet)
	check("renew released set", renewSet(2))
	check("overwrite terminal set member with single", single(ctx, "b", "D", "new", 1))
	require.Len(t, indexed.sets[leaseSetBucket{store: "store", id: "holder"}], 1)
	require.Equal(t, domain.LeaseStateReleased, indexed.leases[a.key("c")].State)
}

func assertMemoryMembership(t *testing.T, state *MemoryState) {
	t.Helper()
	require.False(t, state.legacy)
	bucketRows, setRows := 0, 0
	for key, row := range state.leases {
		store, _, _ := strings.Cut(key, "\x00")
		require.Contains(t, state.buckets[leaseBucket{store, row.RuleID, string(row.Dimensions.Key())}], key)
		if row.SetID != "" {
			require.Contains(t, state.sets[leaseSetBucket{store, row.SetID}], key)
			setRows++
		}
	}
	for _, keys := range state.buckets {
		require.NotEmpty(t, keys)
		bucketRows += len(keys)
	}
	for _, keys := range state.sets {
		require.NotEmpty(t, keys)
		setRows -= len(keys)
	}
	require.Len(t, state.leases, bucketRows)
	require.Zero(t, setRows)
}

func TestMemoryAcquireSetBucketsByLeaseDimensionsWithUnsafeLabels(t *testing.T) {
	ctx := t.Context()
	now := time.Unix(1000, 0)
	valid := domain.Dimensions{Principal: scope.Known("alice")}
	unsafe := func() domain.Dimensions {
		return domain.Dimensions{
			Principal:    scope.Known("alice"),
			PolicyLabels: map[string]scope.Value{"bad key": scope.Known("x")},
		}
	}
	require.Equal(t, "", string(unsafe().Key()), "unsafe label keys must encode to the empty dimension key")
	cases := []struct {
		name       string
		memberDims domain.Dimensions
		leaseDims  domain.Dimensions
	}{
		{"equal unsafe dims", unsafe(), unsafe()},
		{"member unsafe lease valid", unsafe(), valid},
		{"member valid lease unsafe", valid, unsafe()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state := NewMemoryState()
			s := NewMemory(MemoryConfig{StoreID: "store", State: state})
			lease := domain.NewLease(domain.NewLeaseParams{
				LeaseID: "L1", RuleID: "rule", LogicalID: "req", Now: now,
				TTL: time.Minute, Dimensions: tc.leaseDims,
			})
			member := app.AcquireSetMember{
				Lease: lease, RuleID: "rule", Dimensions: tc.memberDims,
				Limit: 5, Mode: domain.RuleModeStrict,
			}
			res, err := s.AcquireSet(ctx, app.AcquireSetCommand{
				SetID: "set-1", RequestID: "req", Members: []app.AcquireSetMember{member},
				TTL: time.Minute, RenewBefore: 15 * time.Second, Now: now,
			})
			require.NoError(t, err)
			require.False(t, res.CapacityExceeded)
			assertMemoryMembership(t, state)
		})
	}
}

func TestMemoryMembershipPreservesLegacySeparatorAliases(t *testing.T) {
	ctx := t.Context()
	now := time.Unix(1000, 0)
	state := NewMemoryState()
	outer := NewMemory(MemoryConfig{StoreID: "a", State: state})
	inner := NewMemory(MemoryConfig{StoreID: "a\x00b", State: state})
	admit := func(s *MemoryStore, id string) app.AcquireResult {
		t.Helper()
		l := domain.NewLease(domain.NewLeaseParams{LeaseID: id, RuleID: "rule", Now: now, TTL: time.Minute})
		got, err := s.Acquire(ctx, app.AcquireCommand{Lease: l, RuleID: l.RuleID, Dimensions: l.Dimensions, Now: now, Limit: 1})
		require.NoError(t, err)
		return got
	}
	require.False(t, admit(inner, "id").CapacityExceeded)
	require.True(t, state.legacy)
	require.True(t, admit(outer, "different").CapacityExceeded, "legacy prefix includes the nested row")
	got := admit(outer, "b\x00id")
	require.True(t, got.Replayed)
	require.Equal(t, "id", got.Lease.LeaseID, "colliding composite keys still resolve to the original row")
}

func TestMemoryMembershipAmbiguousSetReconstruction(t *testing.T) {
	s := NewMemory(MemoryConfig{StoreID: "s"})
	s.state.mu.Lock()
	defer s.state.mu.Unlock()
	for i, id := range []string{"x", "y"} {
		s.replaceLeaseLocked(s.key(id), domain.Lease{LeaseID: id, RuleID: "same-rule", SetID: "set", SetGeneration: int64(i + 1)})
	}
	got := s.loadSetLocked("set", time.Time{})
	require.Len(t, got.Members, 2)
	require.True(t, ambiguousSet(got))
	require.Equal(t, got.Members[0].SetGeneration, got.Generation, "as before, the first traversed member supplies the header")
	assertMemoryMembership(t, s.state)
}
