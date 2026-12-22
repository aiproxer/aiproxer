package reasoningpreservation_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/plugins/features/reasoningpreservation"
)

// fillSession appends turns turns of 256 bytes to the named session, each
// one second after the previous, starting at start.
func fillSession(t *testing.T, st reasoningpreservation.TurnStore, name string, turns int, start time.Time) {
	t.Helper()
	for i := range turns {
		artifact := sampleArtifact(fmt.Sprintf("%s-t%d", name, i), "r", 256)
		artifact.CreatedAt = start.Add(time.Duration(i) * time.Second)
		sum, err := st.Append(context.Background(), reasoningpreservation.NewSessionPartition(name), artifact)
		if err != nil {
			t.Fatalf("Append %s/%d: %v", name, i, err)
		}
		if sum.EvictedTurns != 0 {
			t.Fatalf("fixture append %s/%d evicted %+v", name, i, sum)
		}
	}
}

func retainedTurns(t *testing.T, st reasoningpreservation.TurnStore, name string) int {
	t.Helper()
	snap, err := st.Snapshot(context.Background(), reasoningpreservation.NewSessionPartition(name))
	if err != nil {
		t.Fatalf("Snapshot %s: %v", name, err)
	}
	return len(snap)
}

// Claim: retained reasoning is bounded process-wide, not only per
// session: an append that would push the store over MaxTotalBytes evicts
// the least recently active other sessions (reported as evicted) and
// retains the new turn.
// Source: maxRetainedSessions bounds session count but not bytes, so the
// standard catalog-only defaults (32 MiB/session) allow ~32 GiB retained
// per process (#3410 review finding).
// Mutant: no store-wide byte check -> session-a retained, total 2304 > 2048.
func TestMemoryTurnStore_TotalBytesBoundEvictsLeastRecentSessions(t *testing.T) {
	t.Parallel()
	base := time.Unix(1_700_000_000, 0).UTC()
	now, _ := newTestClock(base.Add(time.Minute))
	opts := defaultStoreOptions(now)
	opts.MaxTotalBytes = 2048
	st := newMemoryStore(t, opts)
	fillSession(t, st, "session-a", 4, base)
	fillSession(t, st, "session-b", 4, base.Add(10*time.Second))

	artifact := sampleArtifact("c-t0", "r", 256)
	artifact.CreatedAt = base.Add(20 * time.Second)
	sum, err := st.Append(context.Background(), reasoningpreservation.NewSessionPartition("session-c"), artifact)
	if err != nil {
		t.Fatal(err)
	}
	if sum.EvictedTurns != 4 || sum.EvictedBytes != 1024 {
		t.Fatalf("eviction summary = %+v, want the least recent session (4 turns, 1024 bytes)", sum)
	}
	if got := retainedTurns(t, st, "session-a"); got != 0 {
		t.Fatalf("least recent session retained %d turns, want evicted", got)
	}
	if got := retainedTurns(t, st, "session-b"); got != 4 {
		t.Fatalf("more recent session retained %d turns, want 4", got)
	}
	if got := retainedTurns(t, st, "session-c"); got != 1 {
		t.Fatalf("new session retained %d turns, want 1", got)
	}
}

// Claim: the store-wide total follows every removal path, so turns
// removed by Delete or TTL expiry stop counting and never cause
// collateral eviction of a live session.
// Mutant: skip the total update on Delete or expiry -> session-b evicted.
func TestMemoryTurnStore_TotalBytesTracksDeleteAndExpiry(t *testing.T) {
	t.Parallel()
	base := time.Unix(1_700_000_000, 0).UTC()
	for name, release := range map[string]func(t *testing.T, st reasoningpreservation.TurnStore, advance func(time.Duration)){
		"delete": func(t *testing.T, st reasoningpreservation.TurnStore, _ func(time.Duration)) {
			ids := []string{"session-a-t0", "session-a-t1", "session-a-t2", "session-a-t3"}
			if err := st.Delete(context.Background(), reasoningpreservation.NewSessionPartition("session-a"), ids...); err != nil {
				t.Fatal(err)
			}
		},
		"expiry": func(t *testing.T, st reasoningpreservation.TurnStore, advance func(time.Duration)) {
			// session-a turns cross the 1h TTL; session-b's do not.
			advance(time.Hour - 5*time.Second)
			if got := retainedTurns(t, st, "session-a"); got != 0 {
				t.Fatalf("expired session retained %d turns", got)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			now, advance := newTestClock(base.Add(30 * time.Second))
			opts := defaultStoreOptions(now)
			opts.MaxTotalBytes = 2048
			st := newMemoryStore(t, opts)
			fillSession(t, st, "session-a", 4, base)
			fillSession(t, st, "session-b", 4, base.Add(30*time.Minute))
			release(t, st, advance)

			artifact := sampleArtifact("c-t0", "r", 256)
			artifact.CreatedAt = now()
			sum, err := st.Append(context.Background(), reasoningpreservation.NewSessionPartition("session-c"), artifact)
			if err != nil {
				t.Fatal(err)
			}
			if sum.EvictedTurns != 0 {
				t.Fatalf("released bytes must not count toward the total, got eviction %+v", sum)
			}
			if got := retainedTurns(t, st, "session-b"); got != 4 {
				t.Fatalf("live session retained %d turns, want 4", got)
			}
		})
	}
}

// Claim: when an append would exceed MaxTotalBytes, stale turns in other
// sessions expire first (counted as expired) and only then are live
// sessions evicted least-recently-active first. Expiry is driven by the
// append itself, with no Snapshot poke on the stale session.
// Mutant: evictForTotalLocked evicts without expiring other sessions ->
// live session-b is evicted while expired session-a turns stay counted
// (mixed-age case), and a wholly expired session is reported evicted
// instead of expired.
func TestMemoryTurnStore_TotalBoundExpiresBeforeEvicting(t *testing.T) {
	t.Parallel()
	base := time.Unix(1_700_000_000, 0).UTC()

	t.Run("mixed-age stale session frees live session", func(t *testing.T) {
		t.Parallel()
		now, advance := newTestClock(base)
		opts := defaultStoreOptions(now)
		opts.MaxTotalBytes = 2048
		st := newMemoryStore(t, opts)
		// session-a: 3 turns at base, 1 turn at base+50m (mixed age).
		fillSession(t, st, "session-a", 3, base)
		advance(40 * time.Minute)
		fillSession(t, st, "session-b", 4, base.Add(40*time.Minute))
		advance(10 * time.Minute)
		late := sampleArtifact("session-a-t3", "r", 256)
		late.CreatedAt = base.Add(50 * time.Minute)
		sum, err := st.Append(context.Background(), reasoningpreservation.NewSessionPartition("session-a"), late)
		if err != nil {
			t.Fatal(err)
		}
		if sum.EvictedTurns != 0 || sum.ExpiredTurns != 0 {
			t.Fatalf("fixture late append evicted/expired %+v", sum)
		}
		// At base+65m session-a's first 3 turns are past the 1h TTL, its
		// last turn and all of session-b live. session-b is the least
		// recently active by last turn, so counting expired bytes as live
		// would evict session-b instead.
		advance(15 * time.Minute)
		artifact := sampleArtifact("session-c-t0", "r", 256)
		artifact.CreatedAt = now()
		sum, err = st.Append(context.Background(), reasoningpreservation.NewSessionPartition("session-c"), artifact)
		if err != nil {
			t.Fatal(err)
		}
		if sum.ExpiredTurns != 3 || sum.ExpiredBytes != 768 || sum.EvictedTurns != 0 {
			t.Fatalf("append must expire stale session-a turns first, got %+v", sum)
		}
		if got := retainedTurns(t, st, "session-b"); got != 4 {
			t.Fatalf("live session-b retained %d turns, want 4", got)
		}
		if got := retainedTurns(t, st, "session-a"); got != 1 {
			t.Fatalf("session-a retained %d turns, want its 1 live turn", got)
		}
	})

	t.Run("wholly expired idle session counts as expired", func(t *testing.T) {
		t.Parallel()
		now, advance := newTestClock(base)
		opts := defaultStoreOptions(now)
		opts.MaxTotalBytes = 2048
		st := newMemoryStore(t, opts)
		fillSession(t, st, "session-a", 4, base)
		advance(30 * time.Minute)
		fillSession(t, st, "session-b", 4, base.Add(30*time.Minute))
		// At base+85m session-a is fully expired and session-b is not;
		// session-a is never queried, so only the append can expire it.
		advance(55 * time.Minute)
		artifact := sampleArtifact("session-c-t0", "r", 256)
		artifact.CreatedAt = now()
		sum, err := st.Append(context.Background(), reasoningpreservation.NewSessionPartition("session-c"), artifact)
		if err != nil {
			t.Fatal(err)
		}
		if sum.ExpiredTurns != 4 || sum.ExpiredBytes != 1024 || sum.EvictedTurns != 0 {
			t.Fatalf("append must count wholly expired session-a as expired, got %+v", sum)
		}
		if got := retainedTurns(t, st, "session-b"); got != 4 {
			t.Fatalf("live session-b retained %d turns, want 4", got)
		}
	})
}

// Claim: an explicit store-wide bound below the per-session bound is an
// invalid configuration (one full session could never fit).
// Mutant: accept MaxTotalBytes < MaxSessionBytes -> FAIL.
func TestNewMemoryTurnStore_RejectsTotalBelowSessionBound(t *testing.T) {
	t.Parallel()
	opts := defaultStoreOptions(time.Now)
	opts.MaxTotalBytes = opts.MaxSessionBytes - 1
	if _, err := reasoningpreservation.NewMemoryTurnStore(opts); err == nil {
		t.Fatal("MaxTotalBytes below MaxSessionBytes must be rejected")
	}
}
