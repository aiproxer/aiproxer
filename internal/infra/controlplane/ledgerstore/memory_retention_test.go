package ledgerstore

import (
	"context"
	"fmt"
	"slices"
	"testing"

	cp "github.com/aiproxer/aiproxer/pkg/aipsdk/controlplane"
)

// TestMemoryStore_RetainedEventsBoundedAndRecentDedupeWorks claims that
// overflow evicts the oldest events (retained count stays within the cap and
// the newest event remains queryable) while source-key dedupe on a retained
// event keeps returning its original identity and recorded-at after the
// evictions shifted slice positions, and a replay of an evicted
// source-event key is stored as a new event (the documented degradation of
// the bounded memory window).
//
// Source: the append-only memory store grew one row per recorded event for
// the life of the process; sibling memory stores (metering journalstore,
// concurrency leasestore) bound retained rows the same way. Deployments that
// must keep full history use the durable store.
// Mutant: drop the eviction call in Append -> retained count exceeds the cap
// and the oldest event stays queryable; skip rebuilding bySource during
// eviction -> replaying a retained rebuild-dependent key inserts a duplicate.
func TestMemoryStore_RetainedEventsBoundedAndRecentDedupeWorks(t *testing.T) {
	t.Parallel()
	const capEvents = 16
	s, err := NewMemoryStore(MemoryConfig{StoreID: "mem-retention", MaxRetainedEvents: capEvents})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()

	const total = 40
	var newest cp.RecordResult
	captured := map[int]cp.RecordResult{}
	for i := 1; i <= total; i++ {
		res, err := s.Append(ctx, contractEventAt(i))
		if err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
		if i == total {
			newest = res
		}
		if i == 28 || i == 35 {
			captured[i] = res
		}
	}

	countRetained := func() (int, map[string]bool) {
		keys := map[string]bool{}
		cursor := cp.Cursor{}
		for {
			page, err := s.Events(ctx, cp.EventQuery{Limit: 10, Cursor: cursor})
			if err != nil {
				t.Fatal(err)
			}
			for _, ev := range page.Items {
				keys[ev.SourceEventKey] = true
			}
			if page.Next.Token == "" {
				return len(keys), keys
			}
			cursor = page.Next
		}
	}

	count, keys := countRetained()
	// Exact window: evictions at appends 17/26/35 (keep 8), then seq36-40
	// append after the last eviction, so precisely seq28-40 (13 events with
	// distinct keys) are retained. Pins keep/trigger arithmetic mutants.
	if count != 13 {
		t.Fatalf("retained events = %d, want exact window seq28-40 (%d)", count, 13)
	}
	for seq := 28; seq <= total; seq++ {
		if !keys[fmt.Sprintf("auth:fixture:%d", seq)] {
			t.Fatalf("seq %d must be retained in exact window", seq)
		}
	}
	if keys["auth:fixture:27"] {
		t.Fatalf("seq 27 must be evicted (outside exact window)")
	}
	if keys["auth:fixture:1"] {
		t.Fatalf("oldest event auth:fixture:1 still retained after overflow (count=%d)", count)
	}
	newestKey := fmt.Sprintf("auth:fixture:%d", total)
	if !keys[newestKey] {
		t.Fatalf("newest event %s not retained after overflow (count=%d)", newestKey, count)
	}

	// Rebuild-dependent dedupe: seq28 (first retained after the last
	// eviction) and seq35 (appended by the triggering append itself) exist
	// in bySource only because evictOldestLocked rebuilt the index. A
	// clear-only mutant (no rebuild) loses both.
	for _, seq := range []int{35, 28} {
		rebuilt, err := s.Append(ctx, contractEventAt(seq))
		if err != nil {
			t.Fatalf("replay rebuild-dependent seq %d: %v", seq, err)
		}
		want := captured[seq]
		if rebuilt.Dedupe != cp.DedupeDuplicate || rebuilt.ID != want.ID || !rebuilt.RecordedAt.Equal(want.RecordedAt) {
			t.Fatalf("rebuild-dependent replay seq %d = %+v, want duplicate of %+v", seq, rebuilt, want)
		}
	}

	// Dedupe of a retained event still returns its original identity and
	// recorded-at even though evictions shifted its slice position.
	replay, err := s.Append(ctx, contractEventAt(total))
	if err != nil {
		t.Fatalf("replay retained %s: %v", newestKey, err)
	}
	if replay.Dedupe != cp.DedupeDuplicate {
		t.Fatalf("replay retained dedupe = %q, want duplicate", replay.Dedupe)
	}
	if replay.ID != newest.ID {
		t.Fatalf("replay retained ID = %#v, want %#v", replay.ID, newest.ID)
	}
	if !replay.RecordedAt.Equal(newest.RecordedAt) {
		t.Fatalf("replay retained RecordedAt = %v, want %v", replay.RecordedAt, newest.RecordedAt)
	}
	if got, _ := countRetained(); got != count {
		t.Fatalf("retained count after retained replay = %d, want %d", got, count)
	}

	// A replay of an evicted source-event key is stored as new: the bounded
	// window forgot it, which is the documented degradation.
	revived, err := s.Append(ctx, contractEventAt(1))
	if err != nil {
		t.Fatalf("replay evicted auth:fixture:1: %v", err)
	}
	if revived.Dedupe != cp.DedupeInserted {
		t.Fatalf("replay evicted dedupe = %q, want inserted", revived.Dedupe)
	}
	if revived.ID.Sequence <= newest.ID.Sequence {
		t.Fatalf("replay evicted sequence = %d, want > %d", revived.ID.Sequence, newest.ID.Sequence)
	}
	if got, _ := countRetained(); got > capEvents {
		t.Fatalf("retained count after evicted replay = %d, want <= cap %d", got, capEvents)
	}
}

// TestMemoryStore_OnEvictReportsDroppedEvents claims that the configured
// OnEvict hook fires synchronously after each compaction-triggering append
// with the number of dropped events, and does not fire on a dedupe replay
// that appends nothing.
//
// Source: MemoryConfig.OnEvict contract (reports every retention compaction
// so eviction is observable instead of silent).
// Mutant: drop the evicted count from evictOldestLocked -> hook reports 0;
// fire the hook on duplicate replay -> extra callback entry.
func TestMemoryStore_OnEvictReportsDroppedEvents(t *testing.T) {
	t.Parallel()
	var evicted []int
	s, err := NewMemoryStore(MemoryConfig{
		StoreID:           "mem-retention-hook",
		MaxRetainedEvents: 16,
		OnEvict:           func(n int) { evicted = append(evicted, n) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()
	for i := 1; i <= 35; i++ {
		if _, err := s.Append(ctx, contractEventAt(i)); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
	want := []int{9, 9, 9}
	if !slices.Equal(evicted, want) {
		t.Fatalf("evicted = %v, want %v", evicted, want)
	}
	if _, err := s.Append(ctx, contractEventAt(35)); err != nil {
		t.Fatalf("replay retained 35: %v", err)
	}
	if !slices.Equal(evicted, want) {
		t.Fatalf("evicted after duplicate replay = %v, want unchanged %v", evicted, want)
	}
}

// TestMemoryStore_RetentionCapOneKeepsNewestOnly pins the keep>=1 clamp:
// with cap 1 the newest event is retained and dedupes, the previous is
// evicted and replays as inserted.
func TestMemoryStore_RetentionCapOneKeepsNewestOnly(t *testing.T) {
	t.Parallel()
	s, err := NewMemoryStore(MemoryConfig{StoreID: "mem-retention-cap1", MaxRetainedEvents: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()
	if _, err := s.Append(ctx, contractEventAt(1)); err != nil {
		t.Fatal(err)
	}
	second, err := s.Append(ctx, contractEventAt(2))
	if err != nil {
		t.Fatal(err)
	}
	replay, err := s.Append(ctx, contractEventAt(2))
	if err != nil {
		t.Fatal(err)
	}
	if replay.Dedupe != cp.DedupeDuplicate || replay.ID != second.ID {
		t.Fatalf("cap=1 newest replay = %+v, want duplicate of %+v", replay, second)
	}
	revived, err := s.Append(ctx, contractEventAt(1))
	if err != nil {
		t.Fatal(err)
	}
	if revived.Dedupe != cp.DedupeInserted {
		t.Fatalf("cap=1 evicted replay dedupe = %q, want inserted", revived.Dedupe)
	}
}
