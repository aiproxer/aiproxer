package prefixreuse

import (
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
)

// Charges cover retained Go object sizes and independently allocated byte/string
// capacities, not Go allocator headers, size-class rounding or runtime stacks.
const (
	storeBytes     = int64(unsafe.Sizeof(Store{}))
	entryBytes     = int64(unsafe.Sizeof(entry{}))
	candidateBytes = int64(unsafe.Sizeof(Candidate{}))
	leaseBytes     = int64(unsafe.Sizeof(Lease{}))
	// Retained segment headers, per-entry pointer slots and the verified-base
	// pin are charged like other retained Go objects; allocator headers and
	// size-class rounding stay excluded.
	segmentBytes      = int64(unsafe.Sizeof(segment{}))
	segmentPtrBytes   = int64(unsafe.Sizeof((*segment)(nil)))
	verifiedBaseBytes = int64(unsafe.Sizeof(VerifiedBase{})) + maxSegments*segmentPtrBytes
)

var (
	errLimits = errors.New("prefix reuse: invalid limits or missing authority")
	errBudget = errors.New("prefix reuse: storage budget refused")
)

// BudgetRefused distinguishes advisory reservation refusal from invalid wiring.
func BudgetRefused(err error) bool { return errors.Is(err, errBudget) }

// Budget is owned by process composition and shared by overlapping generations.
// Zero byte or entry limits disable reservations. It owns no worker or storage.
type Budget struct {
	mu         sync.Mutex
	maxBytes   int64
	maxEntries int
	bytes      int64
	entries    int
	decisions  [DecisionLimit]atomic.Uint64
}

type BudgetStats struct {
	Bytes   int64
	Entries int
}

func NewBudget(bytes int64, entries int) (*Budget, error) {
	if bytes < 0 || entries < 0 {
		return nil, errLimits
	}
	return &Budget{maxBytes: bytes, maxEntries: entries}, nil
}

func (b *Budget) Stats() BudgetStats {
	b.mu.Lock()
	defer b.mu.Unlock()
	return BudgetStats{b.bytes, b.entries}
}

func checkedAdd(a, b int64) (int64, bool) {
	if a < 0 || b < 0 || a > math.MaxInt64-b {
		return 0, false
	}
	return a + b, true
}

func (b *Budget) reserve(n int64, entries int, headroom int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.maxBytes == 0 || b.maxEntries == 0 || n < 0 || entries < 0 || n > b.maxBytes-headroom-b.bytes || entries > b.maxEntries-b.entries {
		return false
	}
	b.bytes += n
	b.entries += entries
	return true
}

func (b *Budget) release(n int64, entries int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.bytes -= n
	b.entries -= entries
}

// All generation reservations take the store lock before the process budget
// lock. The process budget never calls back into a generation.
func (s *Store) reserve(n int64, entries int, now time.Time) bool {
	for n >= 0 && n <= s.cfg.Bytes-storeBytes && n <= s.budget.maxBytes-2*storeBytes && entries >= 0 && entries <= s.cfg.Entries && entries <= s.budget.maxEntries {
		// Data cannot consume the next candidate store's metadata headroom.
		if n <= s.cfg.Bytes-s.stats.Bytes && entries <= s.cfg.Entries-s.stats.Entries && s.budget.reserve(n, entries, storeBytes) {
			s.stats.Bytes += n
			s.stats.Entries += entries
			return true
		}
		entryPressure := entries > s.cfg.Entries-s.stats.Entries || entries > s.budget.maxEntries-s.budget.Stats().Entries
		oldestStage := s.oldestStage(now)
		var idle *entry
		for e := s.head; e != nil; e = e.next {
			removable := !e.watermark || oldestStage >= e.version
			if !e.indexed || e.refs != 0 || entryPressure && !removable || !removable && e.dataBytes == 0 {
				continue
			}
			if idle == nil || e.used.Before(idle.used) || e.used.Equal(idle.used) && e.version < idle.version {
				idle = e
			}
		}
		if idle == nil {
			break
		}
		idle.indexed = false
		s.stats.Evicted++
		s.RecordDecision(Evicted)
		s.collect(now)
	}
	s.stats.BudgetRefused++
	s.RecordDecision(BudgetDenied)
	return false
}

func (s *Store) release(n int64, entries int) {
	s.stats.Bytes -= n
	s.stats.Entries -= entries
	s.budget.release(n, entries)
	s.releaseBase()
}

func (s *Store) releaseBase() {
	if s.closed && s.joined && !s.baseReleased && s.stats.Bytes == storeBytes && s.stats.Entries == 0 {
		s.baseReleased = true
		s.stats.Bytes = 0
		s.budget.release(storeBytes, 0)
	}
}
