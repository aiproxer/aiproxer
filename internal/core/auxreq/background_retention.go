package auxreq

import (
	"container/heap"
	"time"
)

type retainedResultIndex struct {
	wall, monotonic, wallMirror, unset resultHeap
}

func (idx *retainedResultIndex) len() int {
	return idx.wall.Len() + idx.monotonic.Len() + idx.unset.Len()
}

func (idx *retainedResultIndex) add(job *backgroundJob) {
	switch {
	case job.completedAt.IsZero():
		heap.Push(&idx.unset, job)
	case hasMonotonic(job.completedAt):
		heap.Push(&idx.monotonic, job)
		idx.wallMirror.wallOrder = true
		heap.Push(&idx.wallMirror, job)
	default:
		heap.Push(&idx.wall, job)
	}
}

func (idx *retainedResultIndex) remove(job *backgroundJob) {
	switch {
	case job.completedAt.IsZero():
		heap.Remove(&idx.unset, job.resultPosition)
	case hasMonotonic(job.completedAt):
		heap.Remove(&idx.monotonic, job.resultPosition)
		heap.Remove(&idx.wallMirror, job.resultMirrorPosition)
	default:
		heap.Remove(&idx.wall, job.resultPosition)
	}
}

// Go compares monotonic readings only when both timestamps have one. The wall
// mirror gives a wall-only observer the same expiration decisions as time.Sub.
func (idx *retainedResultIndex) expiryViews(now time.Time) [2]*resultHeap {
	if hasMonotonic(now) {
		return [2]*resultHeap{&idx.wall, &idx.monotonic}
	}
	return [2]*resultHeap{&idx.wall, &idx.wallMirror}
}

func (s *BackgroundScheduler) oldestRetainedLocked() *backgroundJob {
	idx := &s.retained
	if idx.monotonic.Len() == 0 || (idx.wall.Len() == 0 && idx.unset.Len() == 0) {
		return idx.oldestHomogeneous()
	}

	// Wall and monotonic ordering can diverge after a clock step. Keep the
	// original scan for capacity eviction when both clock domains coexist.
	var oldest *backgroundJob
	for _, job := range s.jobs {
		if job.finished && !job.forgotten && (oldest == nil || resultCompletedBefore(job, oldest, false)) {
			oldest = job
		}
	}
	return oldest
}

func (idx *retainedResultIndex) oldestHomogeneous() *backgroundJob {
	var oldest *backgroundJob
	for _, view := range [3]*resultHeap{&idx.wall, &idx.monotonic, &idx.unset} {
		if job := view.first(); job != nil && (oldest == nil || resultCompletedBefore(job, oldest, false)) {
			oldest = job
		}
	}
	return oldest
}

func hasMonotonic(t time.Time) bool {
	return t != t.Round(0)
}

func resultCompletedBefore(a, b *backgroundJob, wallOrder bool) bool {
	at := a.completedAt
	if wallOrder {
		at = at.Round(0)
	}
	if order := at.Compare(b.completedAt); order != 0 {
		return order < 0
	}
	return a.completedOrder < b.completedOrder
}

type resultHeap struct {
	jobs      []*backgroundJob
	wallOrder bool
}

func (h *resultHeap) first() *backgroundJob {
	if len(h.jobs) == 0 {
		return nil
	}
	return h.jobs[0]
}

func (h *resultHeap) Len() int {
	return len(h.jobs)
}

func (h *resultHeap) Less(i, j int) bool {
	return resultCompletedBefore(h.jobs[i], h.jobs[j], h.wallOrder)
}

func (h *resultHeap) Swap(i, j int) {
	h.jobs[i], h.jobs[j] = h.jobs[j], h.jobs[i]
	h.setPosition(i)
	h.setPosition(j)
}

func (h *resultHeap) Push(value any) {
	job, ok := value.(*backgroundJob)
	if !ok {
		panic("auxreq: result heap requires a background job")
	}
	h.jobs = append(h.jobs, job)
	h.setPosition(len(h.jobs) - 1)
}

func (h *resultHeap) Pop() any {
	last := len(h.jobs) - 1
	job := h.jobs[last]
	h.jobs[last] = nil
	h.jobs = h.jobs[:last]
	return job
}

func (h *resultHeap) setPosition(i int) {
	if h.wallOrder {
		h.jobs[i].resultMirrorPosition = i
	} else {
		h.jobs[i].resultPosition = i
	}
}
