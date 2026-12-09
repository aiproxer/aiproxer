package spill

import (
	"fmt"
	"sync"
	"sync/atomic"
)

// DefaultBudget is the built-in process-wide spill budget (256 MiB).
const DefaultBudget = 256 << 20

// SlabSize is the fixed backing unit of request spill storage, and the
// granularity at which the ledger admits bytes. Slabs are pointer-free so the
// collector never scans resident payload bytes.
const SlabSize = 64 << 10

type slab struct {
	buf []byte // len SlabSize; a subslice of one block allocation, or standalone
	// block is the contiguous allocation this slab was carved from, or nil
	// for a standalone slab allocated outside a block run.
	block *slabBlock
}

// blockSlabs is the number of slabs carved from one contiguous block
// allocation. Arena growth reserves fragments as runs from a single block
// whenever they fit, so multi-slab extents usually borrow a contiguous view
// instead of falling back to a whole-fragment copy (#2701). Runs larger
// than a block use standalone slabs and keep the bounded-copy fallback.
const blockSlabs = 256

type slabBlock struct {
	data   []byte // capacity*SlabSize bytes, carved into slab-sized subslices
	carved int
	live   int
}

// Ledger bounds the total slab bytes held by live spill sessions. The process
// owns one ledger and shares it across request sessions. Its zero value
// disables spilling.
type Ledger struct {
	mu        sync.Mutex
	limit     int64
	used      int64
	threshold int64
	// idle holds cleared standalone slabs released by finished sessions.
	// It can never exceed limit/SlabSize because a slab is only created for a
	// reservation.
	idle []*slab
	// idleBlocks holds fully released blocks available for carving again;
	// every slab in them was cleared on release.
	idleBlocks []*slabBlock
	// curBlock is the block currently being carved by runs, if any.
	curBlock *slabBlock
	// refusals counts fragments declined because the budget could not admit
	// their slabs. It is the operator-visible signal for silent inline fallback.
	refusals atomic.Uint64
	// At most one idle copy buffer; concurrent writers borrow exclusive buffers.
	scratch *[copyScratchSize]byte
}

// Options tunes the process-wide spill budget and the inline threshold that
// request sessions inherit from the ledger. The zero value selects the built-in
// 256 MiB budget and the 64 KiB inline threshold.
type Options struct {
	// BudgetBytes bounds the total slab bytes held by live spill sessions. Zero
	// selects [DefaultBudget]; negative values are rejected.
	BudgetBytes int64
	// ThresholdBytes is the smallest decoded fragment eligible for spill. Zero
	// selects [Threshold]; negative values are rejected.
	ThresholdBytes int64
}

// NewLedger creates a ledger with the built-in 256 MiB budget.
func NewLedger() *Ledger { return newLedger(Options{}) }

// NewLedgerWithOptions creates a ledger with the given process-wide policy.
// Invalid options fail closed instead of producing a ledger that silently
// degrades storage.
func NewLedgerWithOptions(opts Options) (*Ledger, error) {
	if opts.BudgetBytes < 0 {
		return nil, fmt.Errorf("spill: budget bytes must be >= 0")
	}
	if opts.BudgetBytes > 0 && opts.BudgetBytes < SlabSize {
		return nil, fmt.Errorf("spill: budget bytes must admit at least one %d-byte slab", SlabSize)
	}
	if opts.ThresholdBytes < 0 {
		return nil, fmt.Errorf("spill: threshold bytes must be >= 0")
	}
	return newLedger(opts), nil
}

func newLedger(opts Options) *Ledger {
	budget := opts.BudgetBytes
	if budget == 0 {
		budget = DefaultBudget
	}
	threshold := opts.ThresholdBytes
	if threshold == 0 {
		threshold = Threshold
	}
	return &Ledger{limit: budget, threshold: threshold}
}

func (l *Ledger) reserve(n int64) bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if n > l.limit-l.used {
		return false
	}
	l.used += n
	return true
}

func (l *Ledger) takeScratch() *[copyScratchSize]byte {
	l.mu.Lock()
	buf := l.scratch
	l.scratch = nil
	l.mu.Unlock()
	if buf == nil {
		buf = new([copyScratchSize]byte)
	}
	return buf
}

func (l *Ledger) returnScratch(buf *[copyScratchSize]byte) {
	clear(buf[:])
	l.mu.Lock()
	if l.scratch == nil {
		l.scratch = buf
	}
	l.mu.Unlock()
}

func (l *Ledger) release(n int64) {
	l.mu.Lock()
	l.used -= n
	l.mu.Unlock()
}

// acquireSlab reserves one slab-sized share of the budget and returns a private
// slab. It fails closed when the budget cannot admit another slab.
func (l *Ledger) acquireSlab() (*slab, bool) {
	if l == nil {
		return nil, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if SlabSize > l.limit-l.used {
		return nil, false
	}
	l.used += SlabSize
	if n := len(l.idle); n > 0 {
		s := l.idle[n-1]
		l.idle[n-1] = nil
		l.idle = l.idle[:n-1]
		return s, true
	}
	return &slab{buf: make([]byte, SlabSize)}, true
}

// acquireRun reserves n slabs carved consecutively from one block, so the
// returned slabs are contiguous in memory. It fails closed when the budget
// cannot admit the whole run; a declined run charges nothing.
func (l *Ledger) acquireRun(n int64) ([]*slab, bool) {
	if l == nil || n <= 0 {
		return nil, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if n*SlabSize > l.limit-l.used {
		return nil, false
	}
	b := l.curBlock
	if b == nil || int64(len(b.data)/SlabSize-b.carved) < n {
		b = nil
		for i, candidate := range l.idleBlocks {
			if int64(len(candidate.data)/SlabSize) >= n {
				b = candidate
				last := len(l.idleBlocks) - 1
				l.idleBlocks[i] = l.idleBlocks[last]
				l.idleBlocks[last] = nil
				l.idleBlocks = l.idleBlocks[:last]
				break
			}
		}
		if b == nil {
			capacity := int64(blockSlabs)
			if n > capacity {
				capacity = n
			}
			b = &slabBlock{data: make([]byte, capacity*SlabSize)}
		}
		l.curBlock = b
	}
	run := make([]*slab, n)
	for i := range run {
		s := &slab{buf: b.data[b.carved*SlabSize : (b.carved+1)*SlabSize], block: b}
		b.carved++
		b.live++
		run[i] = s
	}
	l.used += n * SlabSize
	return run, true
}

// releaseSlab clears the slab before returning it to the pool, so a later
// session can never observe bytes another request wrote. Block slabs return
// to their block instead of the standalone idle list; a block whose slabs
// are all released becomes carvable again.
func (l *Ledger) releaseSlab(s *slab) {
	clear(s.buf[:])
	l.mu.Lock()
	l.used -= SlabSize
	if b := s.block; b != nil {
		s.block = nil
		b.live--
		if b.live == 0 {
			b.carved = 0
			l.idleBlocks = append(l.idleBlocks, b)
			if l.curBlock == b {
				l.curBlock = nil
			}
		}
	} else {
		l.idle = append(l.idle, s)
	}
	l.mu.Unlock()
}

// noteRefusal records one fragment that fell back inline for lack of budget.
func (l *Ledger) noteRefusal() {
	if l == nil {
		return
	}
	l.refusals.Add(1)
}

// BudgetRefusals reports how many fragments fell back inline because the
// process budget could not admit their slabs.
func (l *Ledger) BudgetRefusals() uint64 {
	if l == nil {
		return 0
	}
	return l.refusals.Load()
}

// Stats reports residency, cleared pool depth in slabs and budget refusals.
// Block pool depth counts the full capacity of idle blocks, since every
// carved slab in them is available again.
func (l *Ledger) Stats() (usedBytes int64, idleSlabs int, refusals uint64) {
	if l == nil {
		return 0, 0, 0
	}
	l.mu.Lock()
	usedBytes, idleSlabs = l.used, len(l.idle)
	for _, b := range l.idleBlocks {
		idleSlabs += len(b.data) / SlabSize
	}
	l.mu.Unlock()
	return usedBytes, idleSlabs, l.refusals.Load()
}

// UsedBytes reports the residency currently charged to live sessions.
func (l *Ledger) UsedBytes() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.used
}
