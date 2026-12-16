package spill

import (
	"context"
	"errors"
	"io"
	"math"
	"sync"
	"unsafe"
)

var (
	// ErrRetainedRefused means the slab pool could not admit the group run.
	// A refused group charges nothing.
	ErrRetainedRefused = errors.New("spill: retained extent refused")
	// ErrRetainedSealed means a write was attempted on an immutable group.
	ErrRetainedSealed = errors.New("spill: retained extent sealed")
	// ErrRetainedClosed means the group reached its terminal close.
	ErrRetainedClosed = errors.New("spill: retained extent closed")
)

// RetainedGroup is a cache-owned immutable extent group over slab-pool runs.
// The staging owner writes its spans, seals it exactly once after complete
// write success, and closes it exactly once when the last pinned consumer
// drains. It never retains a request [Session] handle and never writes
// outside process memory. Reads borrow slab spans; visitors must not retain
// the slices handed to them.
type RetainedGroup struct {
	mu       sync.Mutex
	arena    arena
	ledger   *Ledger
	size     int64
	charge   int64
	sealed   bool
	closed   bool
	released bool
	readers  int
}

// RetainedGroupCharge reports the bytes a group of size bills against the
// retained sub-ceiling: slab-rounded payload plus group and per-slab
// metadata. It reports false for negative or overflowing sizes.
func RetainedGroupCharge(size int64) (int64, bool) {
	if size < 0 || size > math.MaxInt64-SlabSize {
		return 0, false
	}
	slabs := slabsFor(size)
	return slabs*SlabSize + retainedOverhead(slabs), true
}

func retainedOverhead(slabs int64) int64 {
	// The group struct, its slab-pointer slice and one slab header per slab
	// are retained heap metadata charged alongside the slab payload.
	return int64(unsafe.Sizeof(RetainedGroup{})) +
		slabs*int64(unsafe.Sizeof(slab{})) +
		slabs*int64(unsafe.Sizeof((*slab)(nil)))
}

// NewRetainedGroup acquires the slab run for one group of size bytes upfront.
// Where the run fits a block it carves one contiguous block allocation; a
// declined run leaves the ledger unchanged.
func NewRetainedGroup(ledger *Ledger, size int64) (*RetainedGroup, error) {
	if ledger == nil || size < 0 {
		return nil, ErrSpillInput
	}
	charge, ok := RetainedGroupCharge(size)
	if !ok {
		return nil, ErrSpillInput
	}
	g := &RetainedGroup{ledger: ledger, size: size, charge: charge}
	if !g.arena.grow(ledger, size) {
		return nil, ErrRetainedRefused
	}
	if cap(g.arena.slabs) > len(g.arena.slabs) {
		// Trim append growth so the charged pointer slice is exact.
		g.arena.slabs = append([]*slab(nil), g.arena.slabs...)
	}
	g.arena.length = size
	return g, nil
}

// Len returns the group's logical byte length.
func (g *RetainedGroup) Len() int64 { return g.size }

// Bytes returns the group's retained charge.
func (g *RetainedGroup) Bytes() int64 { return g.charge }

// pin retains the group's slabs across one borrowed operation. The caller
// must call releaseReader when the operation finishes, including on panic.
func (g *RetainedGroup) pin() (arena, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed || g.released {
		return arena{}, ErrRetainedClosed
	}
	g.readers++
	return g.arena, nil
}

// pinWritable is pin for staging operations that reject sealed groups.
func (g *RetainedGroup) pinWritable() (arena, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed || g.released {
		return arena{}, ErrRetainedClosed
	}
	if g.sealed {
		return arena{}, ErrRetainedSealed
	}
	g.readers++
	return g.arena, nil
}

// WriteAt copies p at off. It is valid only while staging, before Seal.
func (g *RetainedGroup) WriteAt(p []byte, off int64) (int, error) {
	arena, err := g.pinWritable()
	if err != nil {
		return 0, err
	}
	defer g.releaseReader()
	if off < 0 || off > g.size || int64(len(p)) > g.size-off {
		return 0, ErrSpillInput
	}
	if err := arena.writeAt(p, off); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Seal freezes the group after complete write success. Sealing is idempotent.
func (g *RetainedGroup) Seal() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed || g.released {
		return ErrRetainedClosed
	}
	g.sealed = true
	return nil
}

// ReadAt satisfies io.ReaderAt over the group's logical bytes.
func (g *RetainedGroup) ReadAt(p []byte, off int64) (int, error) {
	arena, err := g.pin()
	if err != nil {
		return 0, err
	}
	defer g.releaseReader()
	return arena.ReadAt(p, off)
}

// WithSpan visits the borrowed slab spans of [off, off+length) without
// copying. The visitor must not retain the spans.
func (g *RetainedGroup) WithSpan(off, length int64, visit func([]byte) error) error {
	arena, err := g.pin()
	if err != nil {
		return err
	}
	defer g.releaseReader()
	return arena.forEachSpan(off, length, visit)
}

// WithWritableSpan visits the staging spans a writer fills in place. It is
// valid only before Seal; a concurrent Close is safe because the visit holds
// a pin until it returns.
func (g *RetainedGroup) WithWritableSpan(off, length int64, visit func([]byte) error) error {
	arena, err := g.pinWritable()
	if err != nil {
		return err
	}
	defer g.releaseReader()
	return arena.forEachSpan(off, length, visit)
}

// OpenRange opens a pinned reader over one range. The reader keeps the slabs
// alive until it closes, even if the group reaches its terminal Close first.
func (g *RetainedGroup) OpenRange(ctx context.Context, off, length int64) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if off < 0 || length < 0 || off > g.size || length > g.size-off {
		return nil, ErrSpillInput
	}
	g.mu.Lock()
	if g.closed || g.released {
		g.mu.Unlock()
		return nil, ErrRetainedClosed
	}
	g.readers++
	arena := g.arena
	g.mu.Unlock()
	return &retainedRangeReader{group: g, arena: arena, off: off, length: length}, nil
}

// Close is the one terminal close releasing the group's slabs exactly once,
// after the last pinned range reader drains. Later calls are no-ops.
func (g *RetainedGroup) Close() error {
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return nil
	}
	g.closed = true
	if g.readers > 0 {
		g.mu.Unlock()
		return nil
	}
	g.released = true
	arena, ledger := g.arena, g.ledger
	g.mu.Unlock()
	arena.release(ledger)
	return nil
}

func (g *RetainedGroup) releaseReader() {
	g.mu.Lock()
	g.readers--
	if !g.closed || g.released || g.readers > 0 {
		g.mu.Unlock()
		return
	}
	g.released = true
	arena, ledger := g.arena, g.ledger
	g.mu.Unlock()
	arena.release(ledger)
}

type retainedRangeReader struct {
	mu     sync.Mutex
	group  *RetainedGroup
	arena  arena
	off    int64
	length int64
	pos    int64
}

func (r *retainedRangeReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.group == nil {
		return 0, ErrRetainedClosed
	}
	if r.pos >= r.length {
		return 0, io.EOF
	}
	n := min(int64(len(p)), r.length-r.pos)
	got, err := r.arena.ReadAt(p[:n], r.off+r.pos)
	r.pos += int64(got)
	if got == 0 && err == io.EOF {
		return 0, io.EOF
	}
	return got, err
}

func (r *retainedRangeReader) Close() error {
	r.mu.Lock()
	g := r.group
	r.group, r.arena.slabs = nil, nil
	r.mu.Unlock()
	if g != nil {
		g.releaseReader()
	}
	return nil
}
