package leasestore

import (
	"slices"
	"strings"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/concurrencyauthority/domain"
)

type leaseCapacityBucket struct {
	total leaseOccupancy
	byID  map[string]leaseIDOccupancy
}

type leaseIDOccupancy struct {
	single string
	many   *leaseOccupancy
}

type leaseOccupancy struct {
	permanent  int
	wall       *leaseRankNode
	mono       *leaseRankNode
	wallMirror *leaseRankNode
}

func (state *MemoryState) replaceCapacityLocked(oldBucket, bucket leaseBucket, key string, previous, next domain.Lease, exists bool) {
	oldDeadline, oldOccupies := previous.OccupancyDeadline()
	deadline, occupies := next.OccupancyDeadline()
	oldID, id := strings.TrimSpace(previous.LeaseID), strings.TrimSpace(next.LeaseID)
	if exists && oldBucket == bucket && oldOccupies == occupies && oldID == id && sameOccupancyDeadline(oldDeadline, deadline) {
		return
	}
	if exists && oldOccupies {
		b := state.capacity[oldBucket]
		b.total.remove(key, oldDeadline)
		alias := b.byID[oldID]
		if alias.many != nil {
			alias.many.remove(key, oldDeadline)
		}
		if alias.many == nil || alias.many.len() == 0 {
			delete(b.byID, oldID)
		}
		if b.total.len() == 0 && (!occupies || oldBucket != bucket) {
			delete(state.capacity, oldBucket)
		}
	}
	if occupies {
		if state.capacity == nil {
			state.capacity = make(map[leaseBucket]*leaseCapacityBucket)
		}
		b := state.capacity[bucket]
		if b == nil {
			b = &leaseCapacityBucket{byID: make(map[string]leaseIDOccupancy)}
			state.capacity[bucket] = b
		}
		b.total.add(key, deadline)
		alias := b.byID[id]
		switch {
		case alias.many != nil:
			alias.many.add(key, deadline)
		case alias.single != "":
			prior, _ := state.leases[alias.single].OccupancyDeadline()
			alias.many = &leaseOccupancy{}
			alias.many.add(alias.single, prior)
			alias.many.add(key, deadline)
			alias.single = ""
		default:
			alias.single = key
		}
		b.byID[id] = alias
	}
}

func sameOccupancyDeadline(a, b time.Time) bool {
	return a.Equal(b) && hasMonotonic(a) == hasMonotonic(b) && a.Round(0).Equal(b.Round(0))
}

func (state *MemoryState) countCapacityLocked(key leaseBucket, now time.Time, exclude []string) int {
	b := state.capacity[key]
	if b == nil {
		return 0
	}
	live := b.total.count(now)
	for i, id := range exclude {
		if slices.Contains(exclude[:i], id) {
			continue
		}
		alias := b.byID[id]
		switch {
		case alias.many != nil:
			live -= alias.many.count(now)
		case alias.single != "" && state.leases[alias.single].IsLive(now):
			live--
		}
	}
	return live
}

func (o *leaseOccupancy) len() int {
	return o.permanent + rankSize(o.wall) + rankSize(o.mono)
}

func (o *leaseOccupancy) count(now time.Time) int {
	current := o.mono
	if !hasMonotonic(now) {
		current = o.wallMirror
	}
	return o.permanent + countFuture(o.wall, now) + countFuture(current, now)
}

func (o *leaseOccupancy) add(key string, deadline time.Time) {
	entry := expiryEntry{key: key, deadline: deadline}
	switch {
	case deadline.IsZero():
		o.permanent++
	case hasMonotonic(deadline):
		o.mono = insertRank(o.mono, entry, false)
		o.wallMirror = insertRank(o.wallMirror, entry, true)
	default:
		o.wall = insertRank(o.wall, entry, false)
	}
}

func (o *leaseOccupancy) remove(key string, deadline time.Time) {
	entry := expiryEntry{key: key, deadline: deadline}
	switch {
	case deadline.IsZero():
		o.permanent--
	case hasMonotonic(deadline):
		o.mono = removeRank(o.mono, entry, false)
		o.wallMirror = removeRank(o.wallMirror, entry, true)
	default:
		o.wall = removeRank(o.wall, entry, false)
	}
}
