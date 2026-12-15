package codex

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// newAffinityTestStore builds a managed-OAuth account store over a temp dir
// holding one seeded account, with selection_strategy=session-affinity.
func newAffinityTestStore(t *testing.T, ttl time.Duration, maxEntries int) *accountStore {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "account.json"), []byte(managedAccountBody), 0o600); err != nil {
		t.Fatalf("seed managed account: %v", err)
	}
	store, err := newAccountStore(Config{
		ManagedOAuthEnabled:                   true,
		ManagedOAuthStoragePath:               dir,
		ManagedOAuthSelectionStrategy:         selectionSessionAffinity,
		ManagedOAuthSessionAffinityTTL:        ttl,
		ManagedOAuthSessionAffinityMaxEntries: maxEntries,
	})
	if err != nil {
		t.Fatalf("newAccountStore: %v", err)
	}
	return store
}

func bindSession(t *testing.T, store *accountStore, session string) {
	t.Helper()
	if _, err := store.selectAccountForSession(session); err != nil {
		t.Fatalf("selectAccountForSession(%q): %v", session, err)
	}
}

// TestAccountStore_SessionAffinityZeroBoundsStayBoundedAndExpire proves that
// enabling session-affinity without explicit TTL/MaxEntries does not create
// an immortal, unbounded affinity map: entries are capped at the default
// maximum (1024, mirroring sessionTurnMaxEntries) and expire after the
// default TTL (1h, mirroring sessionTurnTTL).
func TestAccountStore_SessionAffinityZeroBoundsStayBoundedAndExpire(t *testing.T) {
	t.Parallel()
	store := newAffinityTestStore(t, 0, 0)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return now }

	// Boundedness: 1029 distinct conversations must not all be retained.
	for i := range 1029 {
		bindSession(t, store, fmt.Sprintf("session-%d", i))
	}
	if got := len(store.affinity); got != 1024 {
		t.Fatalf("affinity entries with zero MaxEntries = %d, want bounded at default 1024", got)
	}
	if got := len(store.affinityOrder); got != 1024 {
		t.Fatalf("affinity order entries with zero MaxEntries = %d, want bounded at default 1024", got)
	}

	// Expiry: an entry bound at t0 survives just inside the default TTL and
	// is evicted once the clock passes it.
	store2 := newAffinityTestStore(t, 0, 0)
	now2 := now
	store2.now = func() time.Time { return now2 }
	bindSession(t, store2, "pinned")
	now2 = now.Add(59 * time.Minute)
	bindSession(t, store2, "probe-inside-ttl")
	if _, ok := store2.affinity["pinned"]; !ok {
		t.Fatal("affinity entry evicted before default TTL of 1h elapsed")
	}
	now2 = now.Add(61 * time.Minute)
	bindSession(t, store2, "probe-past-ttl")
	if _, ok := store2.affinity["pinned"]; ok {
		t.Fatal("affinity entry retained past default TTL of 1h; zero TTL must not mean immortal")
	}
	if _, ok := store2.affinity["probe-inside-ttl"]; !ok {
		t.Fatal("fresh affinity entry evicted when an older entry expired")
	}
	if len(store2.affinity) != len(store2.affinityOrder) {
		t.Fatalf("affinity map/order drifted: map=%d order=%d", len(store2.affinity), len(store2.affinityOrder))
	}
}

// TestAccountStore_SessionAffinityExplicitBoundsWin proves explicit operator
// TTL/MaxEntries values are kept verbatim and enforced, not replaced by the
// defaults (plain int/duration config: only <=0 means unset).
func TestAccountStore_SessionAffinityExplicitBoundsWin(t *testing.T) {
	t.Parallel()
	store := newAffinityTestStore(t, 10*time.Minute, 7)
	if store.affinityTTL != 10*time.Minute {
		t.Fatalf("affinityTTL = %v, want explicit 10m0s", store.affinityTTL)
	}
	if store.affinityMax != 7 {
		t.Fatalf("affinityMax = %d, want explicit 7", store.affinityMax)
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return now }
	for i := range 20 {
		bindSession(t, store, fmt.Sprintf("session-%d", i))
	}
	if got := len(store.affinity); got != 7 {
		t.Fatalf("affinity entries with explicit MaxEntries=7 = %d, want 7", got)
	}
	if got := len(store.affinityOrder); got != 7 {
		t.Fatalf("affinity order entries with explicit MaxEntries=7 = %d, want 7", got)
	}
	now = now.Add(11 * time.Minute)
	bindSession(t, store, "fresh")
	if _, ok := store.affinity["session-19"]; ok {
		t.Fatal("affinity entry retained past explicit TTL of 10m")
	}
}

// TestAccountStore_SessionAffinityEvictionClearsOrderSlots proves evicted
// session IDs are not left behind in the affinityOrder backing array: a stale
// header keeps the session string alive even after the map entry and slice
// length are gone.
func TestAccountStore_SessionAffinityEvictionClearsOrderSlots(t *testing.T) {
	t.Parallel()
	store := newAffinityTestStore(t, time.Hour, 2)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return now }

	bindSession(t, store, "session-a")
	bindSession(t, store, "session-b")
	beforeCapEvict := store.affinityOrder
	bindSession(t, store, "session-c")
	if _, ok := store.affinity["session-a"]; ok {
		t.Fatal("oldest affinity entry not evicted at cap")
	}
	if got := beforeCapEvict[0]; got != "" {
		t.Fatalf("cap-evicted session retained in affinityOrder backing array: %q", got)
	}

	store.mu.Lock()
	delete(store.affinity, "session-b")
	store.removeAffinityOrderLocked("session-b")
	store.mu.Unlock()
	if len(store.affinityOrder) != 1 || store.affinityOrder[0] != "session-c" {
		t.Fatalf("affinityOrder after removal = %q, want [session-c]", store.affinityOrder)
	}
	if cap(store.affinityOrder) > len(store.affinityOrder) {
		if got := store.affinityOrder[:len(store.affinityOrder)+1][len(store.affinityOrder)]; got != "" {
			t.Fatalf("removed session retained in affinityOrder backing array: %q", got)
		}
	}
}
