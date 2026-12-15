package journalstore_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/aiproxer/aiproxer/internal/infra/metering/journalstore"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

func retentionListIDs(t *testing.T, s *journalstore.MemoryStore, streamID string) []string {
	t.Helper()
	ctx := context.Background()
	var ids []string
	cursor := ""
	for {
		page, err := s.List(ctx, metering.Query{StreamID: streamID, Limit: 10, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range page.Facts {
			ids = append(ids, f.FactID)
		}
		if page.NextCursor == "" {
			return ids
		}
		cursor = page.NextCursor
	}
}

func appendRetentionFacts(t *testing.T, s *journalstore.MemoryStore, streamID string, from, to int) {
	t.Helper()
	ctx := context.Background()
	for i := from; i <= to; i++ {
		if err := s.Append(ctx, validFact(fmt.Sprintf("fact-%02d", i), streamID, int64(i))); err != nil {
			t.Fatalf("append %s fact-%02d: %v", streamID, i, err)
		}
	}
}

// TestMemoryStore_RetainedFactsBoundedAndRecentSupersessionWorks claims that
// overflow evicts the oldest facts down to the half-cap compaction floor
// (cap 16, 40 appends retain exactly fact-28..fact-40) while index-backed
// operations on rows whose slice positions shifted during compaction —
// idempotent replay and a correction superseding the oldest retained row —
// keep working, and a correction superseding an evicted fact fails closed
// with ErrSupersessionTarget.
//
// Source: bounded-retention fix for the append-only memory journal.
// Mutants: drop the eviction call (count exceeds cap); delete the index
// rebuild in evictOldestLocked (replay of fact-28 duplicates it); keep=1
// instead of cap/2 (retained count drops below 13).
func TestMemoryStore_RetainedFactsBoundedAndRecentSupersessionWorks(t *testing.T) {
	t.Parallel()
	const capFacts = 16
	s, err := journalstore.NewMemoryStore(journalstore.MemoryConfig{
		StoreID:          "mem-retention",
		MaxRetainedFacts: capFacts,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	appendRetentionFacts(t, s, "stream-ret", 1, 40)

	ids := retentionListIDs(t, s, "stream-ret")
	if len(ids) != 13 || ids[0] != "fact-28" || ids[12] != "fact-40" {
		t.Fatalf("retained = %v, want [fact-28..fact-40] (13)", ids)
	}

	// Idempotent replay of the oldest retained row (shifted to index 0 by
	// the last compaction) stays a no-op.
	if err := s.Append(ctx, validFact("fact-28", "stream-ret", 28)); err != nil {
		t.Fatalf("replay retained fact-28: %v", err)
	}
	if got := retentionListIDs(t, s, "stream-ret"); len(got) != 13 {
		t.Fatalf("retained count after replay = %d (%v), want 13", len(got), got)
	}

	// Identity collision on a retained row is still detected.
	collide := validFact("fact-40", "stream-ret", 40)
	collide.Sequence = 99
	if err := s.Append(ctx, collide); !errors.Is(err, journalstore.ErrIdentityCollision) {
		t.Fatalf("collision on retained fact-40 got %v, want ErrIdentityCollision", err)
	}

	// A correction superseding the oldest retained row still validates
	// against the rebuilt byFactID index.
	corr := validFact("corr-recent", "stream-ret", 41)
	corr.Kind = metering.FactKindCorrection
	corr.Supersedes = []string{"fact-28"}
	if err := s.Append(ctx, corr); err != nil {
		t.Fatalf("correction of retained fact-28: %v", err)
	}

	// A correction superseding an evicted fact fails closed.
	corrOld := validFact("corr-evicted", "stream-ret", 42)
	corrOld.Kind = metering.FactKindCorrection
	corrOld.Supersedes = []string{"fact-27"}
	if err := s.Append(ctx, corrOld); !errors.Is(err, journalstore.ErrSupersessionTarget) {
		t.Fatalf("correction of evicted fact-27 got %v, want ErrSupersessionTarget", err)
	}
}

// TestMemoryStore_EvictionPreservesSeededIdentityIndex claims that a row
// seeded under an explicit source key (reachable only through the identity
// index) stays replay- and collision-checked after compaction shifts its
// slice position.
//
// Source: identity index first-row semantics must survive eviction rebuilds
// (memory.go byIdentity).
// Mutant: delete the byIdentity rebuild in evictOldestLocked -> replay
// appends a duplicate instead of no-op.
func TestMemoryStore_EvictionPreservesSeededIdentityIndex(t *testing.T) {
	t.Parallel()
	s, err := journalstore.NewMemoryStore(journalstore.MemoryConfig{
		StoreID:          "mem-retention-seeded",
		MaxRetainedFacts: 16,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	appendRetentionFacts(t, s, "stream-seeded", 1, 9)
	if err := s.SeedSourceKeyForTest("seed-custom", validFact("fact-seed", "stream-seeded", 10)); err != nil {
		t.Fatal(err)
	}
	appendRetentionFacts(t, s, "stream-seeded", 11, 17)

	ids := retentionListIDs(t, s, "stream-seeded")
	if len(ids) != 8 || ids[0] != "fact-seed" {
		t.Fatalf("retained = %v, want fact-seed first of 8", ids)
	}

	// Same content via Append: source-key lookups miss (seeded under a
	// custom key), so only the rebuilt identity index can find the row.
	if err := s.Append(ctx, validFact("fact-seed", "stream-seeded", 10)); err != nil {
		t.Fatalf("replay seeded fact-seed: %v", err)
	}
	if got := retentionListIDs(t, s, "stream-seeded"); len(got) != 8 {
		t.Fatalf("count after seeded replay = %d (%v), want 8", len(got), got)
	}

	collide := validFact("fact-seed", "stream-seeded", 10)
	collide.Sequence = 99
	if err := s.Append(ctx, collide); !errors.Is(err, journalstore.ErrIdentityCollision) {
		t.Fatalf("seeded collision got %v, want ErrIdentityCollision", err)
	}
}

// TestMemoryStore_EvictionPreservesSourceKeyIndex claims that the source-key
// uniqueness index is rebuilt after compaction: a retained source event rejects
// a different FactID carrying the same SourceEventRef with
// ErrIdentityCollision, even though the identity index cannot match it.
//
// Source: MemoryConfig.MaxRetainedFacts window semantics and SourceEventRef
// uniqueness (D6); evictOldestLocked must rebuild bySource.
// Mutant: skip the bySource rebuild in evictOldestLocked -> the conflicting
// append is stored instead of rejected.
func TestMemoryStore_EvictionPreservesSourceKeyIndex(t *testing.T) {
	t.Parallel()
	s, err := journalstore.NewMemoryStore(journalstore.MemoryConfig{
		StoreID:          "mem-retention-source-key",
		MaxRetainedFacts: 16,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	appendRetentionFacts(t, s, "stream-source", 1, 9)
	original := validFact("fact-source-a", "stream-source", 10)
	original.IdentityVersion = metering.IdentityVersionV1
	original.SourceEventKind = "usage-event"
	original.SourceID = "shared-source-id"
	original.SourceRevision = 1
	if err := s.Append(ctx, original); err != nil {
		t.Fatal(err)
	}
	appendRetentionFacts(t, s, "stream-source", 11, 17)

	ids := retentionListIDs(t, s, "stream-source")
	if len(ids) != 8 || ids[0] != "fact-source-a" {
		t.Fatalf("retained = %v, want fact-source-a first of 8", ids)
	}

	conflict := validFact("fact-source-b", "stream-source", 18)
	conflict.IdentityVersion = original.IdentityVersion
	conflict.SourceEventKind = original.SourceEventKind
	conflict.SourceID = original.SourceID
	conflict.SourceRevision = original.SourceRevision
	if err := s.Append(ctx, conflict); !errors.Is(err, journalstore.ErrIdentityCollision) {
		t.Fatalf("same source event with different FactID got %v, want ErrIdentityCollision", err)
	}
	if got := retentionListIDs(t, s, "stream-source"); len(got) != 8 {
		t.Fatalf("retained count after source-key collision = %d (%v), want 8", len(got), got)
	}
}

// TestMemoryStore_EvictionPreservesSupersessionChain claims that when a
// correction survives eviction but its superseded target does not, new
// corrections superseding the surviving correction still validate, cycle
// detection still traverses the surviving edge, and corrections targeting
// the evicted fact fail closed.
//
// Source: window semantics documented on MemoryConfig.MaxRetainedFacts
// (evicted facts leave every index).
// Mutants: delete the supersessionEdges rebuild (cycle through the
// surviving correction is accepted); delete the byFactID rebuild
// (correction of the surviving fact fails with ErrSupersessionTarget).
func TestMemoryStore_EvictionPreservesSupersessionChain(t *testing.T) {
	t.Parallel()
	s, err := journalstore.NewMemoryStore(journalstore.MemoryConfig{
		StoreID:          "mem-retention-chain",
		MaxRetainedFacts: 16,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	appendCorrection := func(factID string, seq int64, targets ...string) error {
		f := validFact(factID, "stream-chain", seq)
		f.Kind = metering.FactKindCorrection
		f.Supersedes = targets
		return s.Append(ctx, f)
	}
	if err := s.Append(ctx, validFact("fact-a", "stream-chain", 1)); err != nil {
		t.Fatal(err)
	}
	appendRetentionFacts(t, s, "stream-chain", 2, 9)
	if err := appendCorrection("fact-b", 10, "fact-a"); err != nil {
		t.Fatal(err)
	}
	appendRetentionFacts(t, s, "stream-chain", 11, 17)

	ids := retentionListIDs(t, s, "stream-chain")
	if len(ids) != 8 || ids[0] != "fact-b" {
		t.Fatalf("retained = %v, want fact-b first of 8 (fact-a evicted)", ids)
	}

	if err := appendCorrection("fact-c2", 18, "fact-b"); err != nil {
		t.Fatalf("correction superseding surviving fact-b: %v", err)
	}
	if err := appendCorrection("fact-d", 19, "fact-a"); !errors.Is(err, journalstore.ErrSupersessionTarget) {
		t.Fatalf("correction superseding evicted fact-a got %v, want ErrSupersessionTarget", err)
	}
	if err := appendCorrection("fact-a", 20, "fact-b"); !errors.Is(err, journalstore.ErrSupersessionCycle) {
		t.Fatalf("reborn fact-a superseding fact-b got %v, want ErrSupersessionCycle", err)
	}
}

// TestMemoryStore_RetainedCorrectionReplayAfterTargetEviction claims that
// an exact replay of a retained correction remains an idempotent no-op
// after its superseded target was evicted. A conflicting reuse of the
// retained correction's FactID still fails supersession validation.
//
// Source: MemoryStore.Append SameFactReplay no-op rule; MemoryConfig
// window semantics evict only the target, not the retained correction.
// Mutant: validate supersession before replay detection -> replay fails
// with ErrSupersessionTarget; move collision rejection ahead of
// supersession validation -> conflicting reuse returns
// ErrIdentityCollision instead of ErrSupersessionTarget.
func TestMemoryStore_RetainedCorrectionReplayAfterTargetEviction(t *testing.T) {
	t.Parallel()
	s, err := journalstore.NewMemoryStore(journalstore.MemoryConfig{
		StoreID:          "mem-retention-corr-replay",
		MaxRetainedFacts: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	correctionB := func(seq int64) metering.Fact {
		f := validFact("fact-b", "stream-corr-replay", seq)
		f.Kind = metering.FactKindCorrection
		f.Supersedes = []string{"fact-a"}
		return f
	}
	if err := s.Append(ctx, validFact("fact-a", "stream-corr-replay", 1)); err != nil {
		t.Fatal(err)
	}
	if err := s.Append(ctx, correctionB(2)); err != nil {
		t.Fatal(err)
	}
	if ids := retentionListIDs(t, s, "stream-corr-replay"); len(ids) != 1 || ids[0] != "fact-b" {
		t.Fatalf("retained = %v, want [fact-b] (fact-a evicted)", ids)
	}

	if err := s.Append(ctx, correctionB(2)); err != nil {
		t.Fatalf("replay retained correction fact-b: %v", err)
	}
	if ids := retentionListIDs(t, s, "stream-corr-replay"); len(ids) != 1 || ids[0] != "fact-b" {
		t.Fatalf("retained after replay = %v, want [fact-b]", ids)
	}

	if err := s.Append(ctx, correctionB(99)); !errors.Is(err, journalstore.ErrSupersessionTarget) {
		t.Fatalf("conflicting reuse of fact-b got %v, want ErrSupersessionTarget", err)
	}
}

// TestMemoryStore_EvictedFactReplayStoredAsNew claims that replaying an
// evicted fact stores it as new under the documented retention-window
// semantics, evicting the currently retained oldest fact at cap 1.
//
// Source: MemoryConfig.MaxRetainedFacts ("a replay of an evicted fact is
// stored as new"); docs/operations-limits.md metering retention row.
// Mutant: retain identity tombstones past eviction -> replay is a no-op
// and fact-b stays retained instead of fact-a.
func TestMemoryStore_EvictedFactReplayStoredAsNew(t *testing.T) {
	t.Parallel()
	s, err := journalstore.NewMemoryStore(journalstore.MemoryConfig{
		StoreID:          "mem-retention-evicted-replay",
		MaxRetainedFacts: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := s.Append(ctx, validFact("fact-a", "stream-evicted-replay", 1)); err != nil {
		t.Fatal(err)
	}
	if err := s.Append(ctx, validFact("fact-b", "stream-evicted-replay", 2)); err != nil {
		t.Fatal(err)
	}
	if err := s.Append(ctx, validFact("fact-a", "stream-evicted-replay", 1)); err != nil {
		t.Fatalf("replay evicted fact-a: %v", err)
	}
	if ids := retentionListIDs(t, s, "stream-evicted-replay"); len(ids) != 1 || ids[0] != "fact-a" {
		t.Fatalf("retained = %v, want [fact-a] stored as new", ids)
	}
}

// TestMemoryStore_ListCursorSurvivesEviction claims that a List cursor
// obtained before eviction resumes at the first retained unseen fact
// instead of skipping retained facts whose offsets shifted.
//
// Source: MaxRetainedFacts window semantics — eviction must not silently
// skip retained, unseen facts during pagination.
// Mutant: offset-based cursor (pre-fix List) resumes at fact-33, skipping
// retained fact-28..fact-32.
func TestMemoryStore_ListCursorSurvivesEviction(t *testing.T) {
	t.Parallel()
	s, err := journalstore.NewMemoryStore(journalstore.MemoryConfig{
		StoreID:          "mem-retention-cursor",
		MaxRetainedFacts: 16,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	appendRetentionFacts(t, s, "stream-cursor", 1, 13)

	page1, err := s.List(ctx, metering.Query{StreamID: "stream-cursor", Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(page1.Facts) != 5 || page1.NextCursor == "" {
		t.Fatalf("page1 len=%d cursor=%q", len(page1.Facts), page1.NextCursor)
	}
	appendRetentionFacts(t, s, "stream-cursor", 14, 40)

	page2, err := s.List(ctx, metering.Query{StreamID: "stream-cursor", Limit: 100, Cursor: page1.NextCursor})
	if err != nil {
		t.Fatal(err)
	}
	if len(page2.Facts) == 0 || page2.Facts[0].FactID != "fact-28" {
		var first string
		if len(page2.Facts) > 0 {
			first = page2.Facts[0].FactID
		}
		t.Fatalf("first unseen retained fact = %q, want fact-28", first)
	}
}

// TestMemoryStore_OnEvictReportsDroppedFacts claims that the configured
// OnEvict hook fires synchronously after each compaction-triggering
// append (via Append and via SeedSourceKeyForTest), once per compaction,
// with the number of facts dropped, and does not fire otherwise.
//
// Source: VISION.md — no hidden degradation; eviction must be observable.
// Mutant: drop the notifyEvict calls -> no events recorded.
func TestMemoryStore_OnEvictReportsDroppedFacts(t *testing.T) {
	t.Parallel()
	var events []int
	collect := func(evicted int) { events = append(events, evicted) }
	s, err := journalstore.NewMemoryStore(journalstore.MemoryConfig{
		StoreID:          "mem-retention-evict-hook",
		MaxRetainedFacts: 16,
		OnEvict:          collect,
	})
	if err != nil {
		t.Fatal(err)
	}
	appendRetentionFacts(t, s, "stream-evict", 1, 40)
	// Compactions at appends 17, 26 and 35, each dropping 17-8=9 facts.
	want := []int{9, 9, 9}
	if len(events) != len(want) {
		t.Fatalf("OnEvict events = %v, want %v", events, want)
	}
	for i := range want {
		if events[i] != want[i] {
			t.Fatalf("OnEvict events = %v, want %v", events, want)
		}
	}

	// Seeding past the cap reports through the same hook.
	seeded, err := journalstore.NewMemoryStore(journalstore.MemoryConfig{
		StoreID:          "mem-retention-evict-seed",
		MaxRetainedFacts: 16,
		OnEvict:          collect,
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 17; i++ {
		factID := fmt.Sprintf("fact-%02d", i)
		if err := seeded.SeedSourceKeyForTest("seed-"+factID, validFact(factID, "stream-evict-seed", int64(i))); err != nil {
			t.Fatal(err)
		}
	}
	if len(events) != 4 || events[3] != 9 {
		t.Fatalf("OnEvict events after seeding = %v, want %v plus one 9", events, want)
	}
}

// TestMemoryStore_DefaultRetentionCapBoundsFacts claims that omitting
// MaxRetainedFacts retains the default 10,000-fact cap and compacts to half the
// cap on the first overflow (append 10,001 retains fact-05002..fact-10001).
//
// Source: MemoryConfig.MaxRetainedFacts zero-defaults to defaultMaxRetainedFacts.
// Mutant: drop the <=0 default assignment -> the first append evicts to keep=1.
func TestMemoryStore_DefaultRetentionCapBoundsFacts(t *testing.T) {
	t.Parallel()
	s, err := journalstore.NewMemoryStore(journalstore.MemoryConfig{StoreID: "mem-retention-default"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for i := 1; i <= 10_001; i++ {
		if err := s.Append(ctx, validFact(fmt.Sprintf("fact-%05d", i), "stream-default", int64(i))); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
	var ids []string
	cursor := ""
	for {
		page, err := s.List(ctx, metering.Query{StreamID: "stream-default", Limit: 500, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range page.Facts {
			ids = append(ids, f.FactID)
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	if len(ids) != 5_000 || ids[0] != "fact-05002" || ids[len(ids)-1] != "fact-10001" {
		t.Fatalf("default retention = %d facts, want 5000 [fact-05002..fact-10001]", len(ids))
	}
}
