package leasestore

import (
	"context"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/aiproxer/aiproxer/internal/core/concurrencyauthority/app"
	"github.com/aiproxer/aiproxer/internal/core/concurrencyauthority/domain"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

const retainedTerminalClaimCap = 1024

func retainedTerminalCounts(state *MemoryState) (released, expired int) {
	for _, lease := range state.leases {
		switch lease.State {
		case domain.LeaseStateReleased:
			released++
		case domain.LeaseStateExpired:
			expired++
		}
	}
	return released, expired
}

func retentionDims() domain.Dimensions {
	return domain.Dimensions{Principal: scope.Known("alice")}
}

func retentionAcquire(t *testing.T, s *MemoryStore, leaseID string, now time.Time, ttl time.Duration, limit int) app.AcquireResult {
	t.Helper()
	return retentionAcquireRule(t, s, leaseID, "retention-rule", now, ttl, limit)
}

func retentionAcquireRule(t *testing.T, s *MemoryStore, leaseID, ruleID string, now time.Time, ttl time.Duration, limit int) app.AcquireResult {
	t.Helper()
	lease := domain.NewLease(domain.NewLeaseParams{
		LeaseID: leaseID, RuleID: ruleID, RuleVersion: "v1",
		LogicalID: "req-" + leaseID, Namespace: "default",
		Dimensions: retentionDims(), Now: now, TTL: ttl,
	})
	res, err := s.Acquire(context.Background(), app.AcquireCommand{
		Lease: lease, RuleID: lease.RuleID, Dimensions: lease.Dimensions,
		Limit: limit, Mode: domain.RuleModeStrict, Now: now,
	})
	require.NoError(t, err)
	require.False(t, res.CapacityExceeded, "acquire %s unexpectedly denied", leaseID)
	return res
}

func retentionChurnReleased(t *testing.T, s *MemoryStore, prefix, ruleID string, count int, now time.Time) {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < count; i++ {
		id := fmt.Sprintf("%s-%04d", prefix, i)
		retentionAcquireRule(t, s, id, ruleID, now, time.Minute, 100000)
		_, err := s.Release(ctx, app.ReleaseCommand{LeaseID: id, Now: now})
		require.NoError(t, err)
	}
}

func retentionLeasePresent(state *MemoryState, s *MemoryStore, leaseID string) (domain.Lease, bool) {
	state.mu.Lock()
	defer state.mu.Unlock()
	lease, ok := state.leases[s.key(leaseID)]
	return lease, ok
}

func assertExpiryEntriesLive(t *testing.T, state *MemoryState) {
	t.Helper()
	state.mu.Lock()
	defer state.mu.Unlock()
	for bucket, b := range state.expiry {
		for _, h := range []*expiryHeap{&b.wall, &b.mono, &b.mirror} {
			for key := range h.positions {
				_, ok := state.leases[key]
				require.True(t, ok, "expiry entry %q in bucket %v without lease row", key, bucket)
			}
		}
	}
}

func TestMemoryStore_RetainedReleasedLeasesAreBoundedAndRecentKeepSemantics(t *testing.T) {
	state := NewMemoryState()
	s := NewMemory(MemoryConfig{StoreID: "retention-released", State: state})
	ctx := context.Background()
	now := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)

	retentionAcquire(t, s, "live-keeper", now, time.Hour, 100000)
	const churn = retainedTerminalClaimCap + 64
	for i := 0; i < churn; i++ {
		id := fmt.Sprintf("rel-%04d", i)
		retentionAcquire(t, s, id, now, time.Minute, 100000)
		rel, err := s.Release(ctx, app.ReleaseCommand{LeaseID: id, Now: now})
		require.NoError(t, err)
		require.True(t, rel.Applied)
		require.Equal(t, domain.LeaseStateReleased, rel.Lease.State)
	}

	released, expired := retainedTerminalCounts(state)
	require.Equal(t, 0, expired)
	require.LessOrEqual(t, released, retainedTerminalClaimCap)
	require.Greater(t, released, 0, "recent terminal leases must be retained")

	newest := fmt.Sprintf("rel-%04d", churn-1)
	_, err := s.Renew(ctx, app.RenewCommand{LeaseID: newest, ExpectedGeneration: 1, TTL: time.Minute, Now: now})
	require.ErrorIs(t, err, domain.ErrLeaseReleased)
	again, err := s.Release(ctx, app.ReleaseCommand{LeaseID: newest, Now: now})
	require.NoError(t, err)
	require.True(t, again.Applied)
	require.Equal(t, domain.LeaseStateReleased, again.Lease.State)
	q, err := s.Query(ctx, app.QueryCommand{LeaseID: newest, State: domain.LeaseStateReleased, Now: now})
	require.NoError(t, err)
	require.Len(t, q.Leases, 1)

	_, err = s.Renew(ctx, app.RenewCommand{LeaseID: "rel-0000", ExpectedGeneration: 1, TTL: time.Minute, Now: now})
	require.ErrorIs(t, err, app.ErrNotFound, "evicted oldest terminal lease renews as not found")
	oldQ, err := s.Query(ctx, app.QueryCommand{LeaseID: "rel-0000", State: domain.LeaseStateReleased, Now: now})
	require.NoError(t, err)
	require.Empty(t, oldQ.Leases)

	replay := retentionAcquire(t, s, "live-keeper", now, time.Hour, 100000)
	require.True(t, replay.Replayed, "live lease must survive terminal eviction")
	denied := func() app.AcquireResult {
		lease := domain.NewLease(domain.NewLeaseParams{
			LeaseID: "one-too-many", RuleID: "retention-rule", LogicalID: "req-x",
			Dimensions: retentionDims(), Now: now, TTL: time.Minute,
		})
		res, err := s.Acquire(ctx, app.AcquireCommand{
			Lease: lease, RuleID: lease.RuleID, Dimensions: lease.Dimensions,
			Limit: 1, Mode: domain.RuleModeStrict, Now: now,
		})
		require.NoError(t, err)
		return res
	}()
	require.True(t, denied.CapacityExceeded, "live keeper still occupies the single slot")
	assertMemoryMembership(t, state)
}

func TestMemoryStore_RetainedExpiredLeasesAreBoundedByReclaim(t *testing.T) {
	state := NewMemoryState()
	s := NewMemory(MemoryConfig{StoreID: "retention-expired", State: state})
	ctx := context.Background()
	now := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)

	const churn = retainedTerminalClaimCap + 32
	for i := 0; i < churn; i++ {
		retentionAcquire(t, s, fmt.Sprintf("exp-%04d", i), now, time.Second, 100000)
	}
	later := now.Add(2 * time.Second)
	retentionAcquire(t, s, "exp-survivor", later, time.Hour, 100000)

	released, expired := retainedTerminalCounts(state)
	require.Equal(t, 0, released)
	require.LessOrEqual(t, expired, retainedTerminalClaimCap)
	require.Greater(t, expired, 0, "recent expired leases must be retained")

	newest := fmt.Sprintf("exp-%04d", churn-1)
	_, err := s.Renew(ctx, app.RenewCommand{LeaseID: newest, ExpectedGeneration: 1, TTL: time.Minute, Now: later})
	require.ErrorIs(t, err, domain.ErrLeaseExpired)
	_, err = s.Renew(ctx, app.RenewCommand{LeaseID: "exp-0000", ExpectedGeneration: 1, TTL: time.Minute, Now: later})
	require.ErrorIs(t, err, app.ErrNotFound, "evicted oldest expired lease renews as not found")

	replay := retentionAcquire(t, s, "exp-survivor", later, time.Hour, 100000)
	require.True(t, replay.Replayed)
	assertMemoryMembership(t, state)
}

func retentionSetMember(leaseID, ruleID string, now time.Time) app.AcquireSetMember {
	lease := domain.NewLease(domain.NewLeaseParams{
		LeaseID: leaseID, RuleID: ruleID, RuleVersion: "v1",
		LogicalID: "req-" + leaseID, Namespace: "default",
		Dimensions: retentionDims(), Now: now, TTL: time.Minute,
	})
	return app.AcquireSetMember{
		Lease: lease, RuleID: ruleID, Dimensions: lease.Dimensions,
		Limit: 100000, Mode: domain.RuleModeStrict,
	}
}

func retentionAcquireSet(t *testing.T, s *MemoryStore, setID, prefix string, now time.Time) {
	t.Helper()
	res, err := s.AcquireSet(context.Background(), app.AcquireSetCommand{
		SetID: setID, RequestID: "req-" + setID,
		Members: []app.AcquireSetMember{
			retentionSetMember(prefix+"-a", "retention-rule-a", now),
			retentionSetMember(prefix+"-b", "retention-rule-b", now),
		},
		TTL: time.Minute, RenewBefore: 15 * time.Second, Now: now,
	})
	require.NoError(t, err)
	require.False(t, res.CapacityExceeded, "acquire set %s unexpectedly denied", setID)
	require.Len(t, res.Set.Members, 2)
}

func TestMemoryStore_RetainedTerminalSetsEvictAtomically(t *testing.T) {
	state := NewMemoryState()
	s := NewMemory(MemoryConfig{StoreID: "retention-sets", State: state})
	ctx := context.Background()
	now := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)

	retentionAcquireSet(t, s, "live-set", "live", now)

	const churnSets = retainedTerminalClaimCap/2 + 32
	for i := 0; i < churnSets; i++ {
		setID := fmt.Sprintf("set-%04d", i)
		retentionAcquireSet(t, s, setID, fmt.Sprintf("m%04d", i), now)
		rel, err := s.ReleaseSet(ctx, app.ReleaseSetCommand{SetID: setID, Now: now})
		require.NoError(t, err)
		require.True(t, rel.Applied)
	}

	state.mu.Lock()
	membersBySet := map[string]int{}
	for _, lease := range state.leases {
		if lease.SetID != "" {
			membersBySet[lease.SetID]++
		}
	}
	state.mu.Unlock()
	for setID, n := range membersBySet {
		require.Equal(t, 2, n, "set %s retained partially", setID)
	}

	released, expired := retainedTerminalCounts(state)
	require.Equal(t, 0, expired)
	require.LessOrEqual(t, released, retainedTerminalClaimCap)
	require.Greater(t, released, 0, "recent terminal sets must be retained")

	renewed, err := s.RenewSet(ctx, app.RenewSetCommand{
		SetID: "live-set", ExpectedGeneration: 1, TTL: time.Minute, RenewBefore: 15 * time.Second, Now: now,
	})
	require.NoError(t, err, "live set must survive terminal eviction")
	require.EqualValues(t, 2, renewed.Set.Generation)

	newestSet := fmt.Sprintf("set-%04d", churnSets-1)
	_, err = s.RenewSet(ctx, app.RenewSetCommand{
		SetID: newestSet, ExpectedGeneration: 1, TTL: time.Minute, RenewBefore: 15 * time.Second, Now: now,
	})
	require.ErrorIs(t, err, domain.ErrLeaseReleased)
	_, err = s.RenewSet(ctx, app.RenewSetCommand{
		SetID: "set-0000", ExpectedGeneration: 1, TTL: time.Minute, RenewBefore: 15 * time.Second, Now: now,
	})
	require.ErrorIs(t, err, app.ErrNotFound, "evicted oldest terminal set renews as not found")
	assertMemoryMembership(t, state)
}

func TestMemoryStore_TerminalMemberOfLiveSetIsNotEvicted(t *testing.T) {
	state := NewMemoryState()
	s := NewMemory(MemoryConfig{StoreID: "retention-mixed-set", State: state})
	ctx := context.Background()
	now := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)

	retentionAcquireSet(t, s, "mixed-set", "mixed", now)
	rel, err := s.Release(ctx, app.ReleaseCommand{LeaseID: "mixed-a", Now: now})
	require.NoError(t, err)
	require.True(t, rel.Applied)

	const churn = retainedTerminalClaimCap + 64
	for i := 0; i < churn; i++ {
		id := fmt.Sprintf("churn-%04d", i)
		retentionAcquire(t, s, id, now, time.Minute, 100000)
		_, err := s.Release(ctx, app.ReleaseCommand{LeaseID: id, Now: now})
		require.NoError(t, err)
	}

	state.mu.Lock()
	memberA, aOK := state.leases[s.key("mixed-a")]
	memberB, bOK := state.leases[s.key("mixed-b")]
	state.mu.Unlock()
	require.True(t, aOK, "terminal member of a live set must not be evicted alone")
	require.Equal(t, domain.LeaseStateReleased, memberA.State)
	require.True(t, bOK)
	require.Equal(t, domain.LeaseStateActive, memberB.State)

	renewed, err := s.RenewSet(ctx, app.RenewSetCommand{
		SetID: "mixed-set", ExpectedGeneration: 1, TTL: time.Minute, RenewBefore: 15 * time.Second, Now: now,
	})
	require.NoError(t, err)
	require.Len(t, renewed.Set.Members, 2)
	assertMemoryMembership(t, state)
}

// Claim: cycling one stable lease ID through release/re-acquire keeps the
// terminal FIFO itself bounded (source: reviewer finding on the retention
// mechanism — terminal->active transitions must unlink the queued entry,
// or re-terminalizing accumulates a stale entry per cycle forever).
func TestMemoryStore_TerminalQueueBoundedUnderSameIDLeaseCycles(t *testing.T) {
	state := NewMemoryState()
	s := NewMemory(MemoryConfig{StoreID: "retention-cycle", State: state})
	ctx := context.Background()
	now := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)

	for i := 0; i < 3*retainedTerminalClaimCap; i++ {
		retentionAcquire(t, s, "cycle-id", now, time.Minute, 100000)
		_, err := s.Release(ctx, app.ReleaseCommand{LeaseID: "cycle-id", Now: now})
		require.NoError(t, err)
	}

	state.mu.Lock()
	queueLen := state.terminals.len()
	state.mu.Unlock()
	require.Equal(t, 1, queueLen, "one retained terminal lease after same-ID cycles")
	assertMemoryMembership(t, state)
}

// Claim: a same-ID lease re-acquired after release and released again over
// the retention cap keeps recent-tombstone semantics, while the oldest
// other tombstone is evicted instead (source: PR recent-tombstone contract;
// mutant: stale front queue entry evicts the just-released lease).
func TestMemoryStore_ReacquiredSameIDLeaseKeepsSemanticsWhenReReleasedOverCap(t *testing.T) {
	state := NewMemoryState()
	s := NewMemory(MemoryConfig{StoreID: "retention-reuse", State: state})
	ctx := context.Background()
	now := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)

	retentionAcquire(t, s, "reuse-id", now, time.Minute, 100000)
	_, err := s.Release(ctx, app.ReleaseCommand{LeaseID: "reuse-id", Now: now})
	require.NoError(t, err)
	retentionAcquire(t, s, "reuse-id", now, time.Minute, 100000)
	retentionChurnReleased(t, s, "b", "retention-rule", retainedTerminalClaimCap, now)

	rel, err := s.Release(ctx, app.ReleaseCommand{LeaseID: "reuse-id", Now: now})
	require.NoError(t, err)
	require.True(t, rel.Applied)

	_, err = s.Renew(ctx, app.RenewCommand{LeaseID: "reuse-id", ExpectedGeneration: 1, TTL: time.Minute, Now: now})
	require.ErrorIs(t, err, domain.ErrLeaseReleased, "just-released same-ID lease must keep released semantics")
	again, err := s.Release(ctx, app.ReleaseCommand{LeaseID: "reuse-id", Now: now})
	require.NoError(t, err)
	require.True(t, again.Applied, "idempotent re-release of the newest tombstone")
	q, err := s.Query(ctx, app.QueryCommand{LeaseID: "reuse-id", State: domain.LeaseStateReleased, Now: now})
	require.NoError(t, err)
	require.Len(t, q.Leases, 1)

	_, err = s.Renew(ctx, app.RenewCommand{LeaseID: "b-0000", ExpectedGeneration: 1, TTL: time.Minute, Now: now})
	require.ErrorIs(t, err, app.ErrNotFound, "oldest tombstone is evicted instead")
	assertMemoryMembership(t, state)
	assertExpiryEntriesLive(t, state)
}

// Claim: the same-ID reuse rule holds for a whole re-acquired lease set
// (mutant: stale member entries evict the freshly released set atomically
// inside its own ReleaseSet).
func TestMemoryStore_ReacquiredSameIDSetKeepsSemanticsWhenReReleasedOverCap(t *testing.T) {
	state := NewMemoryState()
	s := NewMemory(MemoryConfig{StoreID: "retention-reuse-set", State: state})
	ctx := context.Background()
	now := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)

	retentionAcquireSet(t, s, "cycle-set", "cyc", now)
	_, err := s.ReleaseSet(ctx, app.ReleaseSetCommand{SetID: "cycle-set", Now: now})
	require.NoError(t, err)
	retentionAcquireSet(t, s, "cycle-set", "cyc", now)
	retentionChurnReleased(t, s, "set-churn", "retention-rule", retainedTerminalClaimCap, now)

	rel, err := s.ReleaseSet(ctx, app.ReleaseSetCommand{SetID: "cycle-set", Now: now})
	require.NoError(t, err)
	require.True(t, rel.Applied)

	_, err = s.RenewSet(ctx, app.RenewSetCommand{SetID: "cycle-set", ExpectedGeneration: 1, TTL: time.Minute, RenewBefore: 15 * time.Second, Now: now})
	require.ErrorIs(t, err, domain.ErrLeaseReleased, "just-released same-ID set must keep released semantics")
	_, err = s.Renew(ctx, app.RenewCommand{LeaseID: "set-churn-0000", ExpectedGeneration: 1, TTL: time.Minute, Now: now})
	require.ErrorIs(t, err, app.ErrNotFound, "oldest tombstone is evicted instead")
	assertMemoryMembership(t, state)
}

// Claim: terminal members of still-live sets never evict alone and do not
// consume the evictable-tombstone budget (mutant: skipped members stay
// counted after queue drop, so a new release over cap evicts itself).
func TestMemoryStore_LiveSetTerminalMembersDoNotConsumeRetentionBudget(t *testing.T) {
	state := NewMemoryState()
	s := NewMemory(MemoryConfig{StoreID: "retention-blocked", State: state})
	ctx := context.Background()
	now := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)

	for i := 0; i < retainedTerminalClaimCap; i++ {
		prefix := fmt.Sprintf("blk-%04d", i)
		retentionAcquireSet(t, s, "blocked-"+prefix, prefix, now)
		_, err := s.Release(ctx, app.ReleaseCommand{LeaseID: prefix + "-a", Now: now})
		require.NoError(t, err)
	}

	retentionAcquire(t, s, "fresh-x", now, time.Minute, 100000)
	_, err := s.Release(ctx, app.ReleaseCommand{LeaseID: "fresh-x", Now: now})
	require.NoError(t, err)

	_, err = s.Renew(ctx, app.RenewCommand{LeaseID: "fresh-x", ExpectedGeneration: 1, TTL: time.Minute, Now: now})
	require.ErrorIs(t, err, domain.ErrLeaseReleased, "newest tombstone must survive eviction pressure from un-evictable members")
	again, err := s.Release(ctx, app.ReleaseCommand{LeaseID: "fresh-x", Now: now})
	require.NoError(t, err)
	require.True(t, again.Applied)
	q, err := s.Query(ctx, app.QueryCommand{LeaseID: "fresh-x", State: domain.LeaseStateReleased, Now: now})
	require.NoError(t, err)
	require.Len(t, q.Leases, 1)

	memberA, ok := retentionLeasePresent(state, s, "blk-0000-a")
	require.True(t, ok, "terminal member of a live set is retained")
	require.Equal(t, domain.LeaseStateReleased, memberA.State)
	memberB, ok := retentionLeasePresent(state, s, "blk-0000-b")
	require.True(t, ok)
	require.Equal(t, domain.LeaseStateActive, memberB.State)

	released, expired := retainedTerminalCounts(state)
	require.Equal(t, retainedTerminalClaimCap+1, released, "live-set members plus the newest tombstone")
	require.Equal(t, 0, expired)
	assertMemoryMembership(t, state)
	assertRetentionInvariants(t, state)
}

// Claim: an expired multi-rule set whose cold bucket is never reclaimed
// again still evicts atomically once its hot member is reclaimed over cap
// (mutant: stored-active past-expiry peer blocks eviction forever and the
// expired hot member leaks).
func TestMemoryStore_ExpiredSetEvictsAtomicallyAcrossBuckets(t *testing.T) {
	state := NewMemoryState()
	s := NewMemory(MemoryConfig{StoreID: "retention-skew", State: state})
	ctx := context.Background()
	now := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)

	retentionAcquireSet(t, s, "skew-set", "skew", now)
	later := now.Add(2 * time.Minute)
	retentionAcquireRule(t, s, "skew-trigger", "retention-rule-a", later, time.Hour, 100000)
	retentionChurnReleased(t, s, "skew-churn", "retention-rule-a", retainedTerminalClaimCap+64, later)

	_, ok := retentionLeasePresent(state, s, "skew-a")
	require.False(t, ok, "expired hot member evicted with its set")
	_, ok = retentionLeasePresent(state, s, "skew-b")
	require.False(t, ok, "past-expiry cold member evicted atomically with its set")
	_, err := s.RenewSet(ctx, app.RenewSetCommand{SetID: "skew-set", ExpectedGeneration: 1, TTL: time.Minute, RenewBefore: 15 * time.Second, Now: later})
	require.ErrorIs(t, err, app.ErrNotFound, "evicted expired set renews as not found")
	assertMemoryMembership(t, state)
	assertExpiryEntriesLive(t, state)
}

// Claim: when the last live member leaves a set whose remaining member is
// terminal and out of the evictable queue, that member is re-queued and
// evicts under later pressure instead of leaking (mutant: no orphan
// re-queue on SetID change).
func TestMemoryStore_TerminalMemberRequeuedWhenLivePeerLeavesSet(t *testing.T) {
	state := NewMemoryState()
	s := NewMemory(MemoryConfig{StoreID: "retention-orphan", State: state})
	ctx := context.Background()
	now := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)

	retentionAcquireSet(t, s, "orphan-s", "orphan", now)
	_, err := s.Release(ctx, app.ReleaseCommand{LeaseID: "orphan-a", Now: now})
	require.NoError(t, err)
	retentionChurnReleased(t, s, "orphan-churn", "retention-rule", retainedTerminalClaimCap+64, now)
	_, ok := retentionLeasePresent(state, s, "orphan-a")
	require.True(t, ok, "terminal member retained while its set is live")

	_, err = s.AcquireSet(ctx, app.AcquireSetCommand{
		SetID: "orphan-s2", RequestID: "req-orphan-s2",
		Members:     []app.AcquireSetMember{retentionSetMember("orphan-b", "retention-rule-b", now)},
		TTL:         time.Minute,
		RenewBefore: 15 * time.Second,
		Now:         now,
	})
	require.NoError(t, err)

	retentionChurnReleased(t, s, "orphan-next", "retention-rule", retainedTerminalClaimCap+76, now)
	_, ok = retentionLeasePresent(state, s, "orphan-a")
	require.False(t, ok, "orphaned terminal member re-queued and evicted")
	_, ok = retentionLeasePresent(state, s, "orphan-b")
	require.True(t, ok, "moved member stays live in its new set")
	_, err = s.RenewSet(ctx, app.RenewSetCommand{SetID: "orphan-s2", ExpectedGeneration: 1, TTL: time.Minute, RenewBefore: 15 * time.Second, Now: now})
	require.NoError(t, err)
	assertMemoryMembership(t, state)
}

// Claim: in legacy mode, terminal-set eviction is isolated to the evicting
// store even when another store sharing the state uses the same SetID
// (mutant: first-separator prefix conflates stores a\x00b and a\x00c).
func TestMemoryStore_LegacySetEvictionIsolatesStoresSharingState(t *testing.T) {
	state := NewMemoryState()
	storeB := NewMemory(MemoryConfig{StoreID: "a\x00b", State: state})
	storeC := NewMemory(MemoryConfig{StoreID: "a\x00c", State: state})
	ctx := context.Background()
	now := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)

	retentionAcquireSet(t, storeB, "shared-set", "bset", now)
	rel, err := storeB.ReleaseSet(ctx, app.ReleaseSetCommand{SetID: "shared-set", Now: now})
	require.NoError(t, err)
	require.True(t, rel.Applied)
	retentionAcquireSet(t, storeC, "shared-set", "cset", now)
	require.True(t, state.legacy)

	retentionChurnReleased(t, storeB, "leg-churn", "retention-rule", retainedTerminalClaimCap+64, now)

	_, ok := retentionLeasePresent(state, storeB, "bset-a")
	require.False(t, ok, "store B terminal set evicted in its own store")
	_, ok = retentionLeasePresent(state, storeB, "bset-b")
	require.False(t, ok)
	memberA, ok := retentionLeasePresent(state, storeC, "cset-a")
	require.True(t, ok, "store C live set untouched")
	require.Equal(t, domain.LeaseStateActive, memberA.State)
	_, ok = retentionLeasePresent(state, storeC, "cset-b")
	require.True(t, ok)

	renewed, err := storeC.RenewSet(ctx, app.RenewSetCommand{SetID: "shared-set", ExpectedGeneration: 1, TTL: time.Minute, RenewBefore: 15 * time.Second, Now: now})
	require.NoError(t, err, "store C set still renews after store B eviction")
	require.EqualValues(t, 2, renewed.Set.Generation)

	released, expired := retainedTerminalCounts(state)
	require.Equal(t, retainedTerminalClaimCap, released)
	require.Equal(t, 0, expired)
	assertRetentionInvariants(t, state)
}

// Claim: a terminal member of a set whose live peer later expires in a
// bucket that is never reclaimed again still evicts once eviction pressure
// runs at a time past the peer expiry (mutant: the terminal member leaves
// the evictable queue while the peer is live and is never revisited).
func TestMemoryStore_TerminalMemberOfExpiredSetEvictsAfterColdPeerExpiry(t *testing.T) {
	state := NewMemoryState()
	s := NewMemory(MemoryConfig{StoreID: "retention-cold-peer", State: state})
	ctx := context.Background()
	now := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)

	retentionAcquireSet(t, s, "cold-set", "cold", now)
	_, err := s.Release(ctx, app.ReleaseCommand{LeaseID: "cold-a", Now: now})
	require.NoError(t, err)

	retentionChurnReleased(t, s, "cold-churn", "retention-rule", retainedTerminalClaimCap+64, now)
	_, ok := retentionLeasePresent(state, s, "cold-a")
	require.True(t, ok, "terminal member retained while its peer is live")

	later := now.Add(2 * time.Minute)
	retentionChurnReleased(t, s, "cold-later", "retention-rule", retainedTerminalClaimCap+64, later)

	_, ok = retentionLeasePresent(state, s, "cold-a")
	require.False(t, ok, "terminal member evicted after cold peer expiry")
	_, ok = retentionLeasePresent(state, s, "cold-b")
	require.False(t, ok, "expired cold peer evicted atomically with its set")
	assertMemoryMembership(t, state)
	assertExpiryEntriesLive(t, state)
	assertRetentionInvariants(t, state)
}

// Claim: eviction pressure carrying a zero (or otherwise early) clock does
// not permanently drop a terminal set member whose peer is not yet expired;
// once pressure runs past the peer expiry the set evicts (mutant: blocked
// front entry is popped and forgotten under the early clock).
func TestMemoryStore_TerminalMemberSurvivesZeroTimeEvictionPressure(t *testing.T) {
	state := NewMemoryState()
	s := NewMemory(MemoryConfig{StoreID: "retention-zero-clock", State: state})
	ctx := context.Background()
	now := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)

	retentionAcquireSet(t, s, "zero-set", "zero", now)
	_, err := s.Release(ctx, app.ReleaseCommand{LeaseID: "zero-a", Now: now})
	require.NoError(t, err)

	retentionChurnReleased(t, s, "zero-churn", "retention-rule", retainedTerminalClaimCap, now)
	retentionAcquire(t, s, "zero-fresh", now, time.Minute, 100000)
	_, err = s.Release(ctx, app.ReleaseCommand{LeaseID: "zero-fresh", Now: time.Time{}})
	require.NoError(t, err, "eviction pressure under a zero clock")

	later := now.Add(2 * time.Minute)
	retentionChurnReleased(t, s, "zero-later", "retention-rule", retainedTerminalClaimCap+64, later)

	_, ok := retentionLeasePresent(state, s, "zero-a")
	require.False(t, ok, "terminal member evicted after zero-clock pressure and peer expiry")
	_, ok = retentionLeasePresent(state, s, "zero-b")
	require.False(t, ok, "expired peer evicted atomically with its set")
	assertMemoryMembership(t, state)
	assertRetentionInvariants(t, state)
}

// Claim: every member of a fully terminal set counts against the retention
// cap, even when members terminalized at different times and the set was
// blocked while a peer was live (mutant: members dropped from the queue
// while blocked stay retained but uncounted, so K-member sets hold
// K*cap terminal rows).
func TestMemoryStore_AllTerminalSetMembersCountAgainstRetentionBudget(t *testing.T) {
	state := NewMemoryState()
	s := NewMemory(MemoryConfig{StoreID: "retention-all-terminal", State: state})
	ctx := context.Background()
	now := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)

	for i := 0; i < retainedTerminalClaimCap; i++ {
		prefix := fmt.Sprintf("atc-%04d", i)
		retentionAcquireSet(t, s, "atc-set-"+prefix, prefix, now)
		_, err := s.Release(ctx, app.ReleaseCommand{LeaseID: prefix + "-a", Now: now})
		require.NoError(t, err)
	}
	retentionChurnReleased(t, s, "atc-churn", "retention-rule", retainedTerminalClaimCap+64, now)
	for i := 0; i < retainedTerminalClaimCap; i++ {
		prefix := fmt.Sprintf("atc-%04d", i)
		_, err := s.Release(ctx, app.ReleaseCommand{LeaseID: prefix + "-b", Now: now})
		require.NoError(t, err)
	}

	released, expired := retainedTerminalCounts(state)
	require.Equal(t, 0, expired)
	require.LessOrEqual(t, released, retainedTerminalClaimCap,
		"fully terminal set members must all count against the cap")

	state.mu.Lock()
	membersBySet := map[string]int{}
	for _, lease := range state.leases {
		if lease.SetID != "" {
			membersBySet[lease.SetID]++
		}
	}
	state.mu.Unlock()
	for setID, n := range membersBySet {
		require.Equal(t, 2, n, "set %s retained partially", setID)
	}
	assertMemoryMembership(t, state)
	assertRetentionInvariants(t, state)
}

// Claim: AcquireSet enforces the retention cap before returning, including
// when moving a member out of a set re-queues a previously blocked terminal
// peer (mutant: no post-mutation eviction in AcquireSet leaves the queue
// over cap until the next unrelated operation).
func TestMemoryStore_AcquireSetEvictsAfterMovingMemberOutOfSet(t *testing.T) {
	state := NewMemoryState()
	s := NewMemory(MemoryConfig{StoreID: "retention-move-out", State: state})
	ctx := context.Background()
	now := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)

	retentionAcquireSet(t, s, "move-s", "move", now)
	_, err := s.Release(ctx, app.ReleaseCommand{LeaseID: "move-a", Now: now})
	require.NoError(t, err)
	retentionChurnReleased(t, s, "move-churn", "retention-rule", retainedTerminalClaimCap+64, now)
	_, ok := retentionLeasePresent(state, s, "move-a")
	require.True(t, ok, "terminal member retained while its set is live")

	_, err = s.AcquireSet(ctx, app.AcquireSetCommand{
		SetID: "move-s2", RequestID: "req-move-s2",
		Members:     []app.AcquireSetMember{retentionSetMember("move-b", "retention-rule-b", now)},
		TTL:         time.Minute,
		RenewBefore: 15 * time.Second,
		Now:         now,
	})
	require.NoError(t, err)

	state.mu.Lock()
	require.LessOrEqual(t, state.terminals.len(), retainedTerminalClaimCap,
		"AcquireSet must return with the terminal queue at or under cap")
	state.mu.Unlock()
	assertMemoryMembership(t, state)
	assertRetentionInvariants(t, state)
}

// assertRetentionInvariants recomputes the retention bookkeeping from
// state.leases alone: the FIFO must hold exactly the terminal rows, the
// blocked counts must equal the terminal members of mixed sets (sets
// with at least one terminal and one non-terminal member), and the
// evictable count must be within cap. Call only at points where the
// preceding operations preserve the cap (evicting operations, or
// operations that never add evictable terminals).
func assertRetentionInvariants(t *testing.T, state *MemoryState) {
	t.Helper()
	state.mu.Lock()
	defer state.mu.Unlock()

	terminalKeys := make(map[string]struct{})
	type setTally struct{ terminal, nonTerminal int }
	sets := make(map[string]*setTally)
	for key, lease := range state.leases {
		if isTerminalLease(lease) {
			terminalKeys[key] = struct{}{}
		}
		if lease.SetID == "" {
			continue
		}
		prefix, ok := leaseKeyPrefix(key, lease.LeaseID)
		require.True(t, ok, "set member key %q has no store prefix", key)
		setKey := prefix + lease.SetID
		tally := sets[setKey]
		if tally == nil {
			tally = &setTally{}
			sets[setKey] = tally
		}
		if isTerminalLease(lease) {
			tally.terminal++
		} else {
			tally.nonTerminal++
		}
	}

	require.Len(t, state.terminals.byKey, len(terminalKeys), "FIFO must hold exactly the terminal rows")
	for key := range terminalKeys {
		node, ok := state.terminals.byKey[key]
		require.True(t, ok, "terminal lease %q missing from retention FIFO", key)
		require.Equal(t, key, node.key)
	}
	fifoCount := 0
	fifoBad := ""
	for node := state.terminals.head; node != nil; node = node.next {
		fifoCount++
		if state.terminals.byKey[node.key] != node || (node.next != nil && node.next.prev != node) {
			fifoBad = node.key
			break
		}
	}
	require.Empty(t, fifoBad, "FIFO link disagrees with byKey at %q", fifoBad)
	require.Equal(t, len(terminalKeys), fifoCount, "FIFO chain length must match byKey")
	if state.terminals.head != nil {
		require.Nil(t, state.terminals.head.prev)
	}
	if state.terminals.tail != nil {
		require.Nil(t, state.terminals.tail.next)
	}

	wantBlocked := make(map[string]int)
	wantBlockedTotal := 0
	for setKey, tally := range sets {
		if tally.terminal > 0 && tally.nonTerminal > 0 {
			wantBlocked[setKey] = tally.terminal
			wantBlockedTotal += tally.terminal
		}
	}
	if len(wantBlocked) == 0 {
		require.Empty(t, state.blockedSets, "no mixed set may keep a blocked entry")
	} else {
		require.Equal(t, wantBlocked, state.blockedSets, "blockedSets must equal recomputed mixed-set terminal counts")
	}
	require.Equal(t, wantBlockedTotal, state.blockedTerminals)
	require.GreaterOrEqual(t, state.evictableTerminalsLocked(), 0)
	require.LessOrEqual(t, state.evictableTerminalsLocked(), maxRetainedTerminalLeases)
}

// Claim: retention bookkeeping stays exact under a seeded random mix of
// acquire/release/set/renew/uncertain operations, ID reuse, set-membership
// moves, clock advances past expiry, zero-clock releases, and churn bursts
// that repeatedly drive eviction (including blocked-member rotation).
func TestMemoryStore_RetentionInvariantsHoldUnderSeededRandomOps(t *testing.T) {
	state := NewMemoryState()
	stores := []*MemoryStore{
		NewMemory(MemoryConfig{StoreID: "retention-random-a", State: state}),
		NewMemory(MemoryConfig{StoreID: "retention-random-b", State: state}),
	}
	ctx := context.Background()
	rng := rand.New(rand.NewPCG(3181, 1024))
	now := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)

	leasePool := make([]string, 24)
	for i := range leasePool {
		leasePool[i] = fmt.Sprintf("rnd-%02d", i)
	}
	setPool := []string{"rnd-set-0", "rnd-set-1", "rnd-set-2", "rnd-set-3"}
	setRules := []string{"retention-rule-a", "retention-rule-b", "retention-rule-c"}
	setGen := make(map[string]int64)
	leaseGen := make(map[string]int64)
	seq := 0

	for op := 0; op < 700; op++ {
		s := stores[rng.IntN(len(stores))]
		now = now.Add([]time.Duration{0, 0, 5 * time.Second, 30 * time.Second, 75 * time.Second}[rng.IntN(5)])
		opNow := now
		if rng.IntN(12) == 0 {
			opNow = time.Time{}
		}
		seq++
		switch rng.IntN(12) {
		case 0, 1:
			id := leasePool[rng.IntN(len(leasePool))]
			lease := domain.NewLease(domain.NewLeaseParams{
				LeaseID: id, RuleID: setRules[rng.IntN(len(setRules))], RuleVersion: "v1",
				LogicalID: fmt.Sprintf("req-rnd-%d", seq), Namespace: "default",
				Dimensions: retentionDims(), Now: now, TTL: time.Minute,
			})
			res, err := s.Acquire(ctx, app.AcquireCommand{
				Lease: lease, RuleID: lease.RuleID, Dimensions: lease.Dimensions,
				Limit: 100000, Mode: domain.RuleModeStrict, Now: now,
			})
			require.NoError(t, err)
			if !res.CapacityExceeded && !res.Replayed {
				leaseGen[s.cfg.StoreID+"\x00"+id] = 1
			}
		case 2:
			_, _ = s.Release(ctx, app.ReleaseCommand{LeaseID: leasePool[rng.IntN(len(leasePool))], Now: opNow})
		case 3, 4:
			setID := setPool[rng.IntN(len(setPool))]
			members := make([]app.AcquireSetMember, 0, 3)
			used := make(map[int]bool)
			for m := 0; m < 1+rng.IntN(3); m++ {
				idx := rng.IntN(len(leasePool))
				if used[idx] {
					continue
				}
				used[idx] = true
				members = append(members, retentionSetMember(leasePool[idx], setRules[len(members)], now))
			}
			res, err := s.AcquireSet(ctx, app.AcquireSetCommand{
				SetID: setID, RequestID: fmt.Sprintf("req-rnd-%d", seq), Members: members,
				TTL: time.Minute, RenewBefore: 15 * time.Second, Now: now,
			})
			require.NoError(t, err)
			if !res.CapacityExceeded {
				setGen[s.cfg.StoreID+"\x00"+setID] = res.Set.Generation
				for _, m := range res.Set.Members {
					leaseGen[s.cfg.StoreID+"\x00"+m.LeaseID] = m.Generation
				}
			}
		case 5:
			_, _ = s.ReleaseSet(ctx, app.ReleaseSetCommand{SetID: setPool[rng.IntN(len(setPool))], Now: opNow})
		case 6:
			setID := setPool[rng.IntN(len(setPool))]
			gen, ok := setGen[s.cfg.StoreID+"\x00"+setID]
			if !ok {
				gen = 1
			}
			res, err := s.RenewSet(ctx, app.RenewSetCommand{
				SetID: setID, ExpectedGeneration: gen, TTL: time.Minute, RenewBefore: 15 * time.Second, Now: now,
			})
			if err == nil {
				setGen[s.cfg.StoreID+"\x00"+setID] = res.Set.Generation
				for _, m := range res.Set.Members {
					leaseGen[s.cfg.StoreID+"\x00"+m.LeaseID] = m.Generation
				}
			}
		case 7:
			_ = s.MarkSetUncertain(ctx, setPool[rng.IntN(len(setPool))], now)
		case 8:
			id := leasePool[rng.IntN(len(leasePool))]
			gen, ok := leaseGen[s.cfg.StoreID+"\x00"+id]
			if !ok {
				gen = 1
			}
			res, err := s.Renew(ctx, app.RenewCommand{LeaseID: id, ExpectedGeneration: gen, TTL: time.Minute, Now: now})
			if err == nil {
				leaseGen[s.cfg.StoreID+"\x00"+id] = res.Lease.Generation
			}
		default:
			for i := 0; i < 24; i++ {
				id := fmt.Sprintf("rnd-churn-%d-%02d", seq, i)
				retentionAcquireRule(t, s, id, "retention-rule", now, time.Minute, 100000)
				_, err := s.Release(ctx, app.ReleaseCommand{LeaseID: id, Now: opNow})
				require.NoError(t, err)
			}
		}
		assertRetentionInvariants(t, state)
		if op%50 == 0 {
			assertMemoryMembership(t, state)
		}
	}
	assertMemoryMembership(t, state)
}

// Claim: AcquireSet leaves the terminal queue within cap even when it
// errors mid-mutation (empty member lease ID) after moving a member out
// of a set and unblocking its terminal peer (mutant: the error return
// skips post-mutation eviction, leaving evictable over cap).
func TestMemoryStore_AcquireSetErrorAfterMoveOutStillEvicts(t *testing.T) {
	state := NewMemoryState()
	s := NewMemory(MemoryConfig{StoreID: "retention-move-out-error", State: state})
	ctx := context.Background()
	now := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)

	retentionAcquireSet(t, s, "err-s", "err", now)
	_, err := s.Release(ctx, app.ReleaseCommand{LeaseID: "err-a", Now: now})
	require.NoError(t, err)
	retentionChurnReleased(t, s, "err-churn", "retention-rule", retainedTerminalClaimCap+64, now)

	_, err = s.AcquireSet(ctx, app.AcquireSetCommand{
		SetID: "err-s2", RequestID: "req-err-s2",
		Members: []app.AcquireSetMember{
			retentionSetMember("err-b", "retention-rule-b", now),
			retentionSetMember("", "zz-rule", now),
		},
		TTL: time.Minute, RenewBefore: 15 * time.Second, Now: now,
	})
	require.ErrorContains(t, err, "empty member lease id")

	assertRetentionInvariants(t, state)
	assertMemoryMembership(t, state)
}
