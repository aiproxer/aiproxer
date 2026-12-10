package b2bua

import (
	"context"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/routeoverride"
)

// ALegDeadline computes metadata from a validated last-seen timestamp. It does
// not validate authority. A zero result means no finite owner-policy bound.
func (s *MemoryStore) ALegDeadline(lastSeen time.Time) time.Time {
	if s.ttl <= 0 {
		return time.Time{}
	}
	return lastSeen.Add(s.ttl)
}

// PeekALegRoute copies current continuity and override state without touching
// activity, evicting rows or notifying observers. An uncertain clock is a miss.
// This is an eligibility snapshot, not authorization for a session or route.
func (s *MemoryStore) PeekALegRoute(ctx context.Context, id string) (ALegRecord, routeoverride.State, error) {
	if err := ctx.Err(); err != nil {
		return ALegRecord{}, routeoverride.State{}, err
	}
	if s == nil || id == "" {
		return ALegRecord{}, routeoverride.State{}, ErrALegNotFound
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.legs[id]
	if !ok || (s.activityClock != activityClockWall && s.activityClock != activityClockMonotonic) {
		return ALegRecord{}, routeoverride.State{}, ErrALegNotFound
	}
	now := s.now()
	if hasMonotonicReading(now) != (s.activityClock == activityClockMonotonic) || s.legExpiredLocked(st, now) {
		return ALegRecord{}, routeoverride.State{}, ErrALegNotFound
	}
	override, err := copyOverride(id, st.override)
	if err != nil {
		return ALegRecord{}, routeoverride.State{}, err
	}
	return st.record, override, nil
}
