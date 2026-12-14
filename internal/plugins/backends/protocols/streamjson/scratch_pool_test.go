package streamjson

import (
	"bytes"
	"testing"
)

// An escape buffer that grew past the pool cap is shed, not retained:
// reset reports it unpooled so release drops it instead of Put-ing it.
func TestResetFragmentBufShedsOversizedBuf(t *testing.T) {
	buf, pooled := resetFragmentBuf(make([]byte, 0, maxPooledScratchBufCap+1))
	if pooled {
		t.Fatal("oversized escape buffer pooled, want shed")
	}
	if buf != nil {
		t.Fatalf("oversized reset returned buf with cap %d, want nil", cap(buf))
	}
}

// A retained escape buffer comes back empty and zeroed, so no bytes
// from a previous encode survive into the next borrower.
func TestResetFragmentBufClearsRetainedBuf(t *testing.T) {
	buf, pooled := resetFragmentBuf(bytes.Repeat([]byte{0xFF}, 128))
	if !pooled {
		t.Fatal("retained-size escape buffer reported unpooled, want pooled")
	}
	if len(buf) != 0 || cap(buf) != 128 {
		t.Fatalf("reset retained buf len=%d cap=%d, want len 0 cap 128", len(buf), cap(buf))
	}
	if n := bytes.Count(buf[:cap(buf)], []byte{0xFF}); n != 0 {
		t.Fatalf("reset left %d sentinel bytes in the retained buffer", n)
	}
}
