package leasestore

import (
	"container/heap"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/concurrencyauthority/domain"
)

type expiryBucket struct {
	wall   expiryHeap
	mono   expiryHeap
	mirror expiryHeap
}

type expiryEntry struct {
	key      string
	deadline time.Time
}

type expiryHeap struct {
	entries   []expiryEntry
	positions map[string]int
	wallOrder bool
}

func expiryEligible(lease domain.Lease) bool {
	return !lease.ExpiresAt.IsZero() && lease.State != domain.LeaseStateReleased &&
		lease.State != domain.LeaseStateExpired && lease.SetState != domain.LeaseSetStateUncertain
}

func hasMonotonic(t time.Time) bool { return t != t.Round(0) }

// Before uses monotonic readings only if both operands have one. A wall caller
// needs the wall-ordered mirror of the monotonic deadlines, not the mono root.
func (b *expiryBucket) forNow(now time.Time) [2]*expiryHeap {
	if hasMonotonic(now) {
		return [2]*expiryHeap{&b.wall, &b.mono}
	}
	return [2]*expiryHeap{&b.wall, &b.mirror}
}

func (b *expiryBucket) add(entry expiryEntry) {
	if hasMonotonic(entry.deadline) {
		heap.Push(&b.mono, entry)
		heap.Push(&b.mirror, entry)
		return
	}
	heap.Push(&b.wall, entry)
}

func (b *expiryBucket) remove(key string, deadline time.Time) {
	if hasMonotonic(deadline) {
		b.mono.remove(key)
		b.mirror.remove(key)
		return
	}
	b.wall.remove(key)
}

func (state *MemoryState) replaceExpiryLocked(oldBucket, bucket leaseBucket, key string, old, next domain.Lease) {
	remove, add := expiryEligible(old), expiryEligible(next)
	if remove && add && oldBucket == bucket && hasMonotonic(old.ExpiresAt) == hasMonotonic(next.ExpiresAt) {
		if old.ExpiresAt != next.ExpiresAt {
			b := state.expiry[bucket]
			if hasMonotonic(next.ExpiresAt) {
				b.mono.fix(key, next.ExpiresAt)
				b.mirror.fix(key, next.ExpiresAt)
			} else {
				b.wall.fix(key, next.ExpiresAt)
			}
		}
		return
	}
	if remove {
		b := state.expiry[oldBucket]
		b.remove(key, old.ExpiresAt)
		if b.wall.Len()+b.mono.Len() == 0 {
			delete(state.expiry, oldBucket)
		}
	}
	if add {
		if state.expiry == nil {
			state.expiry = make(map[leaseBucket]*expiryBucket)
		}
		b := state.expiry[bucket]
		if b == nil {
			b = &expiryBucket{mirror: expiryHeap{wallOrder: true}}
			state.expiry[bucket] = b
		}
		b.add(expiryEntry{key: key, deadline: next.ExpiresAt})
	}
}

func (s *MemoryStore) reclaimDueLocked(bucket leaseBucket, now time.Time) {
	b := s.state.expiry[bucket]
	if b == nil {
		return
	}
	for _, view := range b.forNow(now) {
		for view.Len() != 0 {
			entry := view.entries[0]
			if now.Before(entry.deadline) {
				break
			}
			lease := s.state.leases[entry.key]
			lease.Expire(now)
			s.replaceLeaseLocked(entry.key, lease)
		}
	}
}

func (h *expiryHeap) Len() int { return len(h.entries) }

func (h *expiryHeap) Less(i, j int) bool {
	a, b := h.entries[i], h.entries[j]
	if h.wallOrder {
		a.deadline = a.deadline.Round(0)
	}
	if cmp := a.deadline.Compare(b.deadline); cmp != 0 {
		return cmp < 0
	}
	return a.key < b.key
}

func (h *expiryHeap) Swap(i, j int) {
	h.entries[i], h.entries[j] = h.entries[j], h.entries[i]
	h.positions[h.entries[i].key], h.positions[h.entries[j].key] = i, j
}

func (h *expiryHeap) Push(value any) {
	entry, ok := value.(expiryEntry)
	if !ok {
		panic("leasestore: expiry heap requires a lease deadline")
	}
	if h.positions == nil {
		h.positions = make(map[string]int)
	}
	h.positions[entry.key] = len(h.entries)
	h.entries = append(h.entries, entry)
}

func (h *expiryHeap) Pop() any {
	last := len(h.entries) - 1
	entry := h.entries[last]
	delete(h.positions, entry.key)
	h.entries[last] = expiryEntry{}
	h.entries = h.entries[:last]
	if last == 0 {
		h.entries, h.positions = nil, nil
	}
	return entry
}

func (h *expiryHeap) remove(key string) {
	heap.Remove(h, h.positions[key])
}

func (h *expiryHeap) fix(key string, deadline time.Time) {
	i := h.positions[key]
	h.entries[i].deadline = deadline
	heap.Fix(h, i)
}
