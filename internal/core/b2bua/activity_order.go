package b2bua

import (
	"container/heap"
	"time"
)

type activityClock uint8

const (
	activityClockUnset activityClock = iota
	activityClockWall
	activityClockMonotonic
	activityClockMixed
)

func hasMonotonicReading(t time.Time) bool {
	return t != t.Round(0)
}

func (s *MemoryStore) addLegLocked(st *legState) {
	id := st.record.ALegID
	if s.activityClock == activityClockMixed {
		s.legs[id] = st
		return
	}
	if previous := s.legs[id]; previous != nil {
		heap.Remove(&s.activity, previous.activityIndex)
	}
	s.legs[id] = st
	heap.Push(&s.activity, st)
}

func (s *MemoryStore) touchLegLocked(st *legState, now time.Time) {
	st.record.LastSeenAt = now
	if s.activityClock != activityClockMixed {
		heap.Fix(&s.activity, st.activityIndex)
	}
}

// legActivityHeap orders live map entries by activity and the capacity tie-break.
// MemoryStore.mu guards the heap and each row's position.
type legActivityHeap []*legState

func (h legActivityHeap) Len() int { return len(h) }

func (h legActivityHeap) Less(i, j int) bool {
	a, b := h[i].record, h[j].record
	if order := a.LastSeenAt.Compare(b.LastSeenAt); order != 0 {
		return order < 0
	}
	return a.ALegID < b.ALegID
}

func (h legActivityHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].activityIndex, h[j].activityIndex = i, j
}

func (h *legActivityHeap) Push(value any) {
	st, ok := value.(*legState)
	if !ok {
		panic("b2bua: activity heap requires *legState")
	}
	st.activityIndex = len(*h)
	*h = append(*h, st)
}

func (h *legActivityHeap) Pop() any {
	last := len(*h) - 1
	st := (*h)[last]
	(*h)[last] = nil
	*h = (*h)[:last]
	st.activityIndex = -1
	return st
}
