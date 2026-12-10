package spill

import (
	"bytes"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestSpillNeverTouchesTheFilesystem(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	t.Setenv("TEMP", dir)
	t.Setenv("TMP", dir)

	ledger := NewLedger()
	s := newTestSession(t, ledger)
	payload := bytes.Repeat([]byte("disk-free"), SlabSize/9+1)[:SlabSize]
	src := store(t, s, payload)
	if src.Len() != int64(len(payload)) {
		t.Fatalf("stored length = %d, want %d", src.Len(), len(payload))
	}
	capture := newTestSession(t, ledger)
	if block, err := capture.StoreCapture(bytes.NewReader(payload), int64(len(payload))); err != nil || block == nil {
		t.Fatalf("capture: block=%v err=%v", block, err)
	}
	if _, err := capture.BorrowCaptureRange(t.Context(), 0, int64(len(payload)), nil); err != nil {
		t.Fatalf("borrow: %v", err)
	}
	capture.Close()
	blob, err := aipapi.NewContentBlob(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := blobread.WithText(blob, Threshold, func(text string, raw []byte) error {
		if !bytes.Equal(raw, payload) {
			t.Error("borrowed view did not match the stored payload")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("spill created %d filesystem entries in TMPDIR", len(entries))
	}
}

func TestLedgerReusesClearedSlabsAcrossSessions(t *testing.T) {
	ledger := NewLedger()
	first := newTestSession(t, ledger)
	store(t, first, bytes.Repeat([]byte("first-request"), SlabSize/13+1)[:SlabSize])
	if ledger.used != SlabSize || len(ledger.idle) != 0 || len(ledger.idleBlocks) != 0 {
		t.Fatalf("first session used=%d idle=%d idleBlocks=%d", ledger.used, len(ledger.idle), len(ledger.idleBlocks))
	}
	first.Close()
	if ledger.used != 0 || len(ledger.idleBlocks) != 1 {
		t.Fatalf("close left used=%d idleBlocks=%d", ledger.used, len(ledger.idleBlocks))
	}
	block := ledger.idleBlocks[0]
	if got := block.data[:SlabSize]; !bytes.Equal(got, make([]byte, SlabSize)) {
		t.Fatal("released slab retained request bytes")
	}

	second := newTestSession(t, ledger)
	store(t, second, bytes.Repeat([]byte("s"), SlabSize))
	if len(ledger.idleBlocks) != 0 || ledger.curBlock != block {
		t.Fatal("second session did not reuse the idle block")
	}
	second.Close()
	if len(ledger.idleBlocks) != 1 || ledger.used != 0 {
		t.Fatalf("second close left used=%d idleBlocks=%d", ledger.used, len(ledger.idleBlocks))
	}
	if bytes.Contains(block.data[:SlabSize], []byte("first")) {
		t.Fatal("idle pool retained the first request's payload")
	}
}

func TestSessionBudgetIsSlabGranular(t *testing.T) {
	ledger := &Ledger{limit: 2 * SlabSize}
	s := newTestSession(t, ledger)
	store(t, s, bytes.Repeat([]byte("a"), SlabSize))
	if ledger.used != SlabSize {
		t.Fatalf("one slab fragment charged %d bytes", ledger.used)
	}
	store(t, s, bytes.Repeat([]byte("b"), SlabSize))
	if ledger.used != 2*SlabSize {
		t.Fatalf("two slab fragment charged %d bytes", ledger.used)
	}
	assertDeclineUnread(t, s, bytes.Repeat([]byte("c"), 1))
	if ledger.used != 2*SlabSize {
		t.Fatalf("declined fragment changed the charge to %d bytes", ledger.used)
	}
}

func TestSessionBorrowedViewSpansContiguousSlabs(t *testing.T) {
	ledger := NewLedger()
	s := newTestSession(t, ledger)
	store(t, s, bytes.Repeat([]byte("prefix"), SlabSize/6+1))
	expected := strings.Repeat("spanning", 9000) // 72,000 bytes: crosses one slab boundary
	src := store(t, s, []byte(expected))
	blob, err := aipapi.NewContentBlob(src)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := blob.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	borrow, ok := reader.(interface {
		WithReadOnlyText(func(string) error) (bool, error)
	})
	if !ok {
		t.Fatal("spill reader did not expose a borrowed view")
	}
	if borrowed, err := borrow.WithReadOnlyText(func(view string) error {
		if view != expected {
			t.Errorf("borrowed view mismatch: %d bytes", len(view))
		}
		return nil
	}); !borrowed || err != nil {
		t.Fatalf("contiguous cross-slab borrow returned borrowed=%t err=%v", borrowed, err)
	}
	if err := blobread.WithText(blob, 1<<20, func(text string, raw []byte) error {
		if text != expected || !bytes.Equal(raw, []byte(expected)) {
			t.Errorf("fallback read lost bytes: %d", len(text))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSessionBorrowedViewFallsBackBeyondBlockRun(t *testing.T) {
	ledger := NewLedger()
	s := newTestSession(t, ledger)
	expected := bytes.Repeat([]byte("oversized-"), (blockSlabs*SlabSize)/10+2)
	src := store(t, s, expected)
	blob, err := aipapi.NewContentBlob(src)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := blob.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	borrow, ok := reader.(interface {
		WithReadOnlyText(func(string) error) (bool, error)
	})
	if !ok {
		t.Fatal("spill reader did not expose a borrowed view")
	}
	if borrowed, err := borrow.WithReadOnlyText(func(view string) error {
		t.Errorf("oversized extent borrowed %d bytes", len(view))
		return nil
	}); borrowed || err != nil {
		t.Fatalf("oversized borrow returned borrowed=%t err=%v", borrowed, err)
	}
	if err := blobread.WithText(blob, len(expected)+SlabSize, func(text string, raw []byte) error {
		if !bytes.Equal(raw, expected) {
			t.Errorf("fallback read lost bytes: %d", len(text))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSessionReaderNeverExposesBytesBeyondItsExtent(t *testing.T) {
	ledger := NewLedger()
	s := newTestSession(t, ledger)
	store(t, s, bytes.Repeat([]byte("a"), SlabSize))
	second := bytes.Repeat([]byte("b"), SlabSize+1000)
	src, err := s.Store(bytes.NewReader(second), int64(len(second)))
	if err != nil || src == nil {
		t.Fatalf("store: src=%v err=%v", src, err)
	}
	r, err := src.Open()
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r)
	if closeErr := r.Close(); err != nil || closeErr != nil {
		t.Fatalf("read=%v close=%v", err, closeErr)
	}
	if len(got) != len(second) || !bytes.Equal(got, second) {
		t.Fatalf("reader crossed its extent: got %d bytes", len(got))
	}
}

func TestLedgerCountsBudgetRefusals(t *testing.T) {
	ledger := &Ledger{limit: SlabSize}
	s := newTestSession(t, ledger)
	store(t, s, bytes.Repeat([]byte("a"), SlabSize))
	payload := bytes.Repeat([]byte("b"), SlabSize)
	assertDeclineUnread(t, s, payload)
	assertDeclineUnread(t, s, payload)
	if got := ledger.BudgetRefusals(); got != 2 {
		t.Fatalf("refusals = %d, want 2", got)
	}
	used, idle, refusals := ledger.Stats()
	if used != SlabSize || idle != 0 || refusals != 2 {
		t.Fatalf("stats = %d used, %d idle, %d refusals", used, idle, refusals)
	}
	s.Close()
	used, idle, refusals = ledger.Stats()
	// The released slab's block returns to the pool at full capacity.
	if used != 0 || idle != blockSlabs || refusals != 2 {
		t.Fatalf("after close: %d used, %d idle, %d refusals", used, idle, refusals)
	}
}
