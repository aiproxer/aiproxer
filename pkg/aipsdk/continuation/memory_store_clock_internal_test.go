package continuation

import (
	"testing"
	"time"
)

func TestMemoryStore_SetClockNilKeepsCallableClock(t *testing.T) {
	s := NewMemoryStore()
	fixed := time.Unix(1_700_000_000, 0).UTC()
	s.SetClock(func() time.Time { return fixed })
	s.SetClock(nil)
	s.mu.Lock()
	got := s.now()
	s.mu.Unlock()
	if !got.Equal(fixed) {
		t.Fatalf("now() = %v, want retained %v", got, fixed)
	}
}
