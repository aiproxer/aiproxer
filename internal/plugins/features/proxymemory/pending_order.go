package proxymemory

import (
	"container/heap"
	"time"
)

type pendingAge struct {
	key string
	at  time.Time
}

// pendingOrder indexes the map's keys, not its capture payloads. Capture.mu
// owns both; mutations through Capture keep one position per live key.
type pendingOrder struct {
	items     []pendingAge
	positions map[string]int
	monotonic bool
	scanOnly  bool
}

func (o *pendingOrder) prepare(at, cutoff time.Time) {
	if o.scanOnly {
		return
	}
	monotonic := at != at.Round(0)
	// Before compares mixed clock metadata by wall time and monotonic pairs
	// by monotonic time. They need not form one heap order. Fall back before
	// comparing the cutoff or choosing a victim, without changing the samples.
	if monotonic != (cutoff != cutoff.Round(0)) || (len(o.items) != 0 && monotonic != o.monotonic) {
		*o = pendingOrder{scanOnly: true}
		return
	}
	o.monotonic = monotonic
}

func (o *pendingOrder) put(key string, at time.Time) {
	if o.scanOnly {
		return
	}
	if i, ok := o.positions[key]; ok {
		if o.items[i].at != at {
			o.items[i].at = at
			heap.Fix(o, i)
		}
		return
	}
	heap.Push(o, pendingAge{key: key, at: at})
}

func (o *pendingOrder) remove(key string) {
	if i, ok := o.positions[key]; ok {
		heap.Remove(o, i)
	}
}

func (o *pendingOrder) Len() int           { return len(o.items) }
func (o *pendingOrder) Less(i, j int) bool { return o.items[i].at.Before(o.items[j].at) }

func (o *pendingOrder) Swap(i, j int) {
	o.items[i], o.items[j] = o.items[j], o.items[i]
	o.positions[o.items[i].key], o.positions[o.items[j].key] = i, j
}

func (o *pendingOrder) Push(value any) {
	entry, ok := value.(pendingAge)
	if !ok {
		panic("proxymemory: pending heap requires a key and timestamp")
	}
	if o.positions == nil {
		o.positions = make(map[string]int)
	}
	o.positions[entry.key] = len(o.items)
	o.items = append(o.items, entry)
}

func (o *pendingOrder) Pop() any {
	i := len(o.items) - 1
	entry := o.items[i]
	o.items[i] = pendingAge{}
	o.items = o.items[:i]
	delete(o.positions, entry.key)
	return entry
}
