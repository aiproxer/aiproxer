//go:build !race

package streamjson

import (
	"bufio"
	"bytes"
	"math"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// pinFragmentScratchPool makes sync.Pool reuse assertions meaningful for
// the duration of a test. This file carries a !race build constraint
// because sync.Pool.Put randomly drops one in four items under the race
// detector by design (runtime_randn(4) == 0 in sync.Pool.Put), so no
// Put/Get retention assertion can hold there; scheduled remote race
// scans run the untagged pure tests in scratch_pool_test.go instead.
//
// GOMAXPROCS(1), not LockOSThread: locking a goroutine to its M does not
// keep M on the same P — when the goroutine stops, the scheduler hands M
// a new P on wake — so a stranded per-P private slot can still be
// invisible to a later Get. One P makes pool occupancy exact, and no
// other goroutine contributes to ReadMemStats totals. GC is then
// disabled so pool contents are not swept, and the global settings are
// restored afterwards. Matches the allocation measurement idiom in
// internal/plugins/features/secretguard, plus the single-P pin.
func pinFragmentScratchPool(t *testing.T) {
	t.Helper()
	previousProcs := runtime.GOMAXPROCS(1)
	t.Cleanup(func() { runtime.GOMAXPROCS(previousProcs) })
	// Two GCs drain sync.Pool fully: the first moves primary caches to
	// victim caches, the second drops the victims. A single GC leaves
	// every pooled item still reachable through the victim cache.
	runtime.GC()
	runtime.GC()
	previousLimit := debug.SetMemoryLimit(math.MaxInt64)
	previousPercent := debug.SetGCPercent(-1)
	t.Cleanup(func() {
		debug.SetMemoryLimit(previousLimit)
		debug.SetGCPercent(previousPercent)
	})
}

// seedPooledBuf places buf in the pool's per-P private slot. The pool
// was drained by pinFragmentScratchPool and only one P runs, so a plain
// Put lands in the private slot and the next Get returns it. Call only
// after pinFragmentScratchPool.
func seedPooledBuf(t *testing.T, buf []byte) *[]byte {
	t.Helper()
	p := &buf
	fragmentBufPool.Put(p)
	return p
}

// seedPooledReader is seedPooledBuf for the reader pool.
func seedPooledReader(t *testing.T, br *bufio.Reader) *bufio.Reader {
	t.Helper()
	fragmentReaderPool.Put(br)
	return br
}

// assertReaderUntouched fails unless br still yields its seeded byte. A
// borrower that Reset the reader on release leaves it attached to nil,
// and reading it then panics; recover that into a test failure.
func assertReaderUntouched(t *testing.T, br *bufio.Reader, want byte) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("pooled reader was reset by a path that never used it: %v", r)
		}
	}()
	b, err := br.ReadByte()
	if err != nil || b != want {
		t.Fatalf("pooled reader after encode: byte %q, err %v; want untouched %q", b, err, want)
	}
}

// seedBufAndReader pools a sentinel escape buffer and reader and
// returns both, for tests asserting an encode path borrows neither.
func seedBufAndReader(t *testing.T) (*[]byte, *bufio.Reader) {
	t.Helper()
	buf := seedPooledBuf(t, bytes.Repeat([]byte{0xFF}, 200<<10))
	reader := seedPooledReader(t, bufio.NewReaderSize(strings.NewReader("seed"), 32<<10))
	return buf, reader
}

func assertBufUntouched(t *testing.T, seed *[]byte) {
	t.Helper()
	got := acquireFragmentBuf()
	if got != seed {
		t.Fatal("encode replaced the pooled fragment escape buffer")
	}
	if len(*got) != 200<<10 || (*got)[0] != 0xFF {
		t.Fatalf("encode cleared a %d-byte pooled escape buffer it never wrote to (len=%d)", cap(*got), len(*got))
	}
}

func assertReaderPooledUntouched(t *testing.T, seed *bufio.Reader) {
	t.Helper()
	got := acquireFragmentReader()
	if got != seed {
		t.Fatal("encode replaced the pooled fragment reader")
	}
	assertReaderUntouched(t, got, 's')
}

// Measuring a blob-backed slot is the path that needs the pooled
// reader's 32 KiB buffer, so a warmed measure must reuse it instead of
// allocating a fresh reader per call (the pre-pool behaviour measured
// 33,475 B/op). Asserted on allocated bytes, not pool identity:
// sync.Pool may return any item or none.
func TestMeasureBlobSlotStaysWithinAllocationBudget(t *testing.T) {
	pinFragmentScratchPool(t)
	blob, err := aipapi.NewContentBlob(boundedSource(strings.Repeat("abc ", 4<<10)))
	if err != nil {
		t.Fatal(err)
	}
	fragments := Fragments{slots: []fragment{{marker: "slot", blob: blob, length: blob.Len()}}}
	skeleton := []byte(`{"text":"slot"}`)
	wantLen := len(skeleton) - len("slot") + int(blob.Len())

	// Warm the pools: the first measure creates the reader and writer
	// and releases them back to their pools.
	if got, err := fragments.Measure().EncodedLen(t.Context(), skeleton); err != nil || got != wantLen {
		t.Fatalf("warmup EncodedLen = %d, %v; want %d", got, err, wantLen)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if got, err := fragments.Measure().EncodedLen(t.Context(), skeleton); err != nil || got != wantLen {
		t.Fatalf("EncodedLen = %d, %v; want %d", got, err, wantLen)
	}
	runtime.ReadMemStats(&after)
	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("warm blob measure allocated %d bytes", allocated)
	if allocated > 8<<10 {
		t.Fatalf("warm blob-slot measure allocated %d bytes, want under %d: it allocated a fresh 32 KiB reader instead of reusing the pooled reader", allocated, 8<<10)
	}
}

// An encode served entirely from the fused inline cache borrows neither
// pooled resource. Popping the escape buffer anyway costs a
// full-capacity clear on release: measured 2.2-3.0 us/op with an empty
// pool against 9.8-10.7 us/op when the pool holds a 200 KiB buffer, a
// 3.5-4x regression on the cached hot path. Both pooled items must come
// back untouched.
func TestCachedOnlyEncodeLeavesPooledBufUntouched(t *testing.T) {
	pinFragmentScratchPool(t)
	text := strings.Repeat("a", 40<<10)
	fragments := Fragments{slots: []fragment{inlineSlot("slot", text, false)}}
	seedBuf, seedReader := seedBufAndReader(t)

	body, err := fragments.Measure().Prepare(t.Context(), []byte(`{"text":"slot"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	var out bytes.Buffer
	if err := body.write(t.Context(), &out); err != nil {
		t.Fatal(err)
	}
	if want := `{"text":"` + text + `"}`; out.String() != want {
		t.Fatalf("cached-only encode output mismatch: got %d bytes, want %d", out.Len(), len(want))
	}
	assertBufUntouched(t, seedBuf)
	assertReaderPooledUntouched(t, seedReader)
}

// A verbatim-only encode borrows neither pooled resource: the certified
// string is copied directly. Borrowing the escape buffer anyway costs a
// full-capacity clear of whatever buffer the pool happens to hold on
// release. Both pooled items must come back untouched, and the encoded
// output must be exact.
func TestVerbatimOnlyEncodeLeavesPooledBufUntouched(t *testing.T) {
	pinFragmentScratchPool(t)
	text := strings.Repeat("a", 40<<10)
	fragments := Fragments{slots: []fragment{inlineSlot("slot", text, true)}}
	seedBuf, seedReader := seedBufAndReader(t)

	body, err := fragments.Measure().Prepare(t.Context(), []byte(`{"text":"slot"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	var out bytes.Buffer
	if err := body.write(t.Context(), &out); err != nil {
		t.Fatal(err)
	}
	if want := `{"text":"` + text + `"}`; out.String() != want {
		t.Fatalf("verbatim-only encode output mismatch: got %d bytes, want %d", out.Len(), len(want))
	}
	assertBufUntouched(t, seedBuf)
	assertReaderPooledUntouched(t, seedReader)
}

// A blob-only encode uses only the pooled reader, never the escape
// buffer. Borrowing the buffer anyway pays a full-capacity clear on
// release for bytes the blob path never wrote. The pooled buffer must
// come back untouched, and the encoded output must be exact.
func TestBlobOnlyEncodeLeavesPooledBufUntouched(t *testing.T) {
	pinFragmentScratchPool(t)
	payload := strings.Repeat("abc ", 4<<10)
	blob, err := aipapi.NewContentBlob(boundedSource(payload))
	if err != nil {
		t.Fatal(err)
	}
	fragments := Fragments{slots: []fragment{{marker: "slot", blob: blob, length: blob.Len()}}}
	seedBuf := seedPooledBuf(t, bytes.Repeat([]byte{0xFF}, 200<<10))

	body, err := fragments.Measure().Prepare(t.Context(), []byte(`{"text":"slot"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	var out bytes.Buffer
	if err := body.write(t.Context(), &out); err != nil {
		t.Fatal(err)
	}
	if want := `{"text":"` + payload + `"}`; out.String() != want {
		t.Fatalf("blob-only encode output mismatch: got %d bytes, want %d", out.Len(), len(want))
	}
	assertBufUntouched(t, seedBuf)
}

// An inline-only (uncached) encode uses only the escape buffer, never
// the pooled reader. Borrowing the reader anyway pins a 32 KiB buffer
// the inline path cannot use; the pooled reader must come back
// untouched, and the encoded output must be exact.
func TestInlineOnlyEncodeLeavesPooledReaderUntouched(t *testing.T) {
	pinFragmentScratchPool(t)
	text := strings.Repeat("a", 80<<10)
	fragments := Fragments{slots: []fragment{inlineSlot("slot", text, false)}}
	seedReader := seedPooledReader(t, bufio.NewReaderSize(strings.NewReader("seed"), 32<<10))

	body, err := fragments.Measure().Prepare(t.Context(), []byte(`{"text":"slot"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	var out bytes.Buffer
	if err := body.write(t.Context(), &out); err != nil {
		t.Fatal(err)
	}
	if want := `{"text":"` + text + `"}`; out.String() != want {
		t.Fatalf("inline-only encode output mismatch: got %d bytes, want %d", out.Len(), len(want))
	}
	assertReaderPooledUntouched(t, seedReader)
}

// An encode into a caller-owned *bufio.Writer must not take ownership
// of it. On a cold pool, bufio.NewWriterSize(dst, 32<<10) returns dst
// itself when dst is already a *bufio.Writer at least that large, so
// the deferred release would Reset(nil) and pool the caller's writer;
// the caller's next Flush then panics on a nil underlying writer. The
// pool is drained by the pin, so the acquire takes the miss path. The
// caller's writer must still accept and flush its own suffix after
// the encode, and the combined bytes must be exact.
func TestCallerOwnedBufioWriterSurvivesEncodeRelease(t *testing.T) {
	pinFragmentScratchPool(t)
	text := strings.Repeat("a", 40<<10)
	fragments := Fragments{slots: []fragment{inlineSlot("slot", text, true)}}

	body, err := fragments.Measure().Prepare(t.Context(), []byte(`{"text":"slot"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	var out bytes.Buffer
	bw := bufio.NewWriterSize(&out, 64<<10)
	if err := body.write(t.Context(), bw); err != nil {
		t.Fatal(err)
	}
	if _, err := bw.WriteString("TAIL"); err != nil {
		t.Fatal(err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatal(err)
	}
	if want := `{"text":"` + text + `"}TAIL`; out.String() != want {
		t.Fatalf("encode into caller writer plus suffix mismatch: got %d bytes, want %d", out.Len(), len(want))
	}
}
