package memory

import (
	"container/heap"
	"time"
)

// idleSessionIndex holds each unpinned row once. Store.mu guards both heaps
// and the positions stored in the rows.
type idleSessionIndex struct {
	wall, monotonic idleSessionHeap
}

func (idx *idleSessionIndex) len() int {
	return len(idx.wall) + len(idx.monotonic)
}

func (idx *idleSessionIndex) heapFor(at time.Time) *idleSessionHeap {
	if at != at.Round(0) {
		return &idx.monotonic
	}
	return &idx.wall
}

func (idx *idleSessionIndex) add(row *sessionRow) {
	heap.Push(idx.heapFor(row.rec.LastActivityAt), row)
}

func (idx *idleSessionIndex) remove(row *sessionRow) {
	heap.Remove(idx.heapFor(row.rec.LastActivityAt), row.idleIndex)
}

func (idx *idleSessionIndex) touch(row *sessionRow, at time.Time) {
	previous := idx.heapFor(row.rec.LastActivityAt)
	next := idx.heapFor(at)
	if previous == next {
		row.rec.LastActivityAt = at
		heap.Fix(next, row.idleIndex)
		return
	}
	heap.Remove(previous, row.idleIndex)
	row.rec.LastActivityAt = at
	heap.Push(next, row)
}

func (s *Store) oldestIdleSessionLocked() *sessionRow {
	if len(s.idleSessions.wall) == 0 {
		if len(s.idleSessions.monotonic) == 0 {
			return nil
		}
		return s.idleSessions.monotonic[0]
	}
	if len(s.idleSessions.monotonic) == 0 {
		return s.idleSessions.wall[0]
	}

	// Mixed clock comparisons can be non-transitive after a wall clock step.
	// Keep the original scan while idle rows from both clocks coexist.
	var oldest *sessionRow
	for _, row := range s.byID {
		if row.activeTurns == 0 && (oldest == nil || idleSessionBefore(row, oldest)) {
			oldest = row
		}
	}
	return oldest
}

func idleSessionBefore(a, b *sessionRow) bool {
	if order := a.rec.LastActivityAt.Compare(b.rec.LastActivityAt); order != 0 {
		return order < 0
	}
	return a.rec.SessionID < b.rec.SessionID
}

type idleSessionHeap []*sessionRow

func (h idleSessionHeap) Len() int { return len(h) }

func (h idleSessionHeap) Less(i, j int) bool {
	return idleSessionBefore(h[i], h[j])
}

func (h idleSessionHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].idleIndex, h[j].idleIndex = i, j
}

func (h *idleSessionHeap) Push(value any) {
	row, ok := value.(*sessionRow)
	if !ok {
		panic("securesession memory: idle heap requires a session row")
	}
	row.idleIndex = len(*h)
	*h = append(*h, row)
}

func (h *idleSessionHeap) Pop() any {
	last := len(*h) - 1
	row := (*h)[last]
	(*h)[last] = nil
	*h = (*h)[:last]
	return row
}
