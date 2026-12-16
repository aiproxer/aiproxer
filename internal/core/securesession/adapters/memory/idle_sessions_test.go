package memory

import "testing"

func TestEvictLeastRecentlyUsed_NoIdleSessionFailsClosed(t *testing.T) {
	s := New(Options{MaxSessions: 2, MaxItemsPerSession: 4})
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.evictLeastRecentlyUsedLocked() {
		t.Fatal("eviction claimed success with no idle session")
	}
}
