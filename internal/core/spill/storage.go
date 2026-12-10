package spill

import (
	"io"
	"unsafe"
)

// arena is a session-owned chain of fixed slabs addressed by logical byte
// offset. Only bytes below length were written by this session, so reads never
// expose a neighbour's payload.
type arena struct {
	slabs  []*slab
	length int64
}

func slabsFor(n int64) int64 { return (n + SlabSize - 1) / SlabSize }

// grow reserves every slab the arena needs to cover end. A refusal releases what
// it just acquired, so a declined fragment leaves the ledger unchanged.
// Fragments that fit a block carve one contiguous run; larger growth falls
// back to standalone slabs.
func (a *arena) grow(ledger *Ledger, end int64) bool {
	need := slabsFor(end) - int64(len(a.slabs))
	if need <= 0 {
		return true
	}
	if need <= blockSlabs {
		run, ok := ledger.acquireRun(need)
		if !ok {
			return false
		}
		a.slabs = append(a.slabs, run...)
		return true
	}
	start := len(a.slabs)
	for range need {
		s, ok := ledger.acquireSlab()
		if !ok {
			a.releaseAbove(start, ledger)
			return false
		}
		a.slabs = append(a.slabs, s)
	}
	return true
}

// shrinkTo releases the slabs that only covered discarded bytes.
func (a *arena) shrinkTo(n int64, ledger *Ledger) {
	if n >= a.length {
		return
	}
	a.length = n
	a.releaseAbove(int(slabsFor(n)), ledger)
}

func (a *arena) releaseAbove(keep int, ledger *Ledger) {
	for i := len(a.slabs) - 1; i >= keep; i-- {
		ledger.releaseSlab(a.slabs[i])
		a.slabs[i] = nil
	}
	a.slabs = a.slabs[:keep]
}

// release returns every slab to the ledger.
func (a *arena) release(ledger *Ledger) {
	a.releaseAbove(0, ledger)
	a.slabs, a.length = nil, 0
}

// writeAt copies p at off. Callers grow the arena first, so the copy always fits.
func (a *arena) writeAt(p []byte, off int64) error {
	end := off + int64(len(p))
	if off < 0 || end < off || end > int64(len(a.slabs))*SlabSize {
		return errSpillWrite
	}
	for done := 0; done < len(p); {
		cur := off + int64(done)
		done += copy(a.slabs[cur/SlabSize].buf[cur%SlabSize:], p[done:])
	}
	if end > a.length {
		a.length = end
	}
	return nil
}

// ReadAt satisfies io.ReaderAt over the published bytes.
func (a *arena) ReadAt(p []byte, off int64) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if off < 0 || off >= a.length {
		return 0, io.EOF
	}
	n := 0
	for n < len(p) {
		cur := off + int64(n)
		if cur >= a.length {
			break
		}
		n += copy(p[n:], a.slabs[cur/SlabSize].buf[cur%SlabSize:])
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// forEachSpan visits the slab-aligned spans of one published range without
// copying. The visitor must not retain the borrowed bytes.
func (a *arena) forEachSpan(off, size int64, visit func([]byte) error) error {
	end := off + size
	if off < 0 || size < 0 || end < off || end > a.length {
		return ErrSpillRead
	}
	for cur := off; cur < end; {
		span := a.slabs[cur/SlabSize].buf[cur%SlabSize:]
		if remaining := end - cur; remaining < int64(len(span)) {
			span = span[:remaining]
		}
		if err := visit(span); err != nil {
			return err
		}
		cur += int64(len(span))
	}
	return nil
}

// contiguousSpan returns the range as a borrowed view when its slabs are
// consecutive subslices of one block allocation.
func (a *arena) contiguousSpan(off, size int64) ([]byte, bool) {
	end := off + size
	if off < 0 || size <= 0 || end < off || end > a.length {
		return nil, false
	}
	first := off / SlabSize
	last := (end - 1) / SlabSize
	base := unsafe.Pointer(unsafe.SliceData(a.slabs[first].buf))
	for i := first + 1; i <= last; i++ {
		if unsafe.SliceData(a.slabs[i].buf) != (*byte)(unsafe.Add(base, int(i-first)*SlabSize)) {
			return nil, false
		}
	}
	start := off % SlabSize
	return unsafe.Slice((*byte)(unsafe.Add(base, start)), int(size)), true
}

// complete reports whether a published range still holds every byte its owner
// hashed.
func (a *arena) complete(off, size int64) (bool, error) {
	if off < 0 || size < 0 || off+size < off || off+size > a.length {
		return false, ErrSpillRead
	}
	return true, nil
}
