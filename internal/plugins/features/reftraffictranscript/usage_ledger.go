package reftraffictranscript

import (
	"context"
	"sync"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/usage"
)

// UsageLedger records [usage.Event] observations for proof tests (attempt lineage fields preserved).
type UsageLedger struct {
	mu   sync.Mutex
	ring boundedRing[usage.Event]
}

// NewUsageLedger returns an empty ledger.
func NewUsageLedger() *UsageLedger { return &UsageLedger{} }

// NewUsageLedgerWithLimits returns a ledger retaining at most maxRows
// events; a non-positive limit uses the default. Events are fixed-size
// records, so retention is bounded by count only.
func NewUsageLedgerWithLimits(maxRows int) *UsageLedger {
	return &UsageLedger{ring: newBoundedRing[usage.Event](maxRows, 0, nil)}
}

var _ usage.Observer = (*UsageLedger)(nil)

// EventsSnapshot returns a defensive copy of recorded events (may be empty).
func (u *UsageLedger) EventsSnapshot() []usage.Event {
	if u == nil {
		return nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.ring.snapshot()
}

// OnUsage implements [usage.Observer].
func (u *UsageLedger) OnUsage(_ context.Context, ev usage.Event) error {
	if u == nil {
		return nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.ring.append(ev)
	return nil
}
