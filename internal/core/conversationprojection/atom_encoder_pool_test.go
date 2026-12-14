package conversationprojection

import (
	"strings"
	"testing"
)

// TestAtomPartEncoderPoolDoesNotRetainOversizedBuffer pins that releasing an
// encoder whose buffer grew past maxPooledAtomBufCap does not return its
// megabyte backing array to the pool for indefinite per-P retention.
func TestAtomPartEncoderPoolDoesNotRetainOversizedBuffer(t *testing.T) {
	enc := acquireAtomPartEncoder()
	if _, err := enc.encode(NormalizedContent{Kind: ContentKindText, Text: strings.Repeat("x", 1<<20)}); err != nil {
		t.Fatal(err)
	}
	if enc.buf.Cap() <= maxPooledAtomBufCap {
		t.Fatalf("test precondition: buffer cap %d did not exceed pool cap %d", enc.buf.Cap(), maxPooledAtomBufCap)
	}
	releaseAtomPartEncoder(enc)

	again := acquireAtomPartEncoder()
	defer releaseAtomPartEncoder(again)
	if again.buf.Cap() > maxPooledAtomBufCap {
		t.Fatalf("reacquired encoder retains %d-byte buffer, want <= %d", again.buf.Cap(), maxPooledAtomBufCap)
	}
}
