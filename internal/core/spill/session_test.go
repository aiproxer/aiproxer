package spill

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestBlobReaderAtDoesNotConsumeSequentialView(t *testing.T) {
	s := newTestSession(t, NewLedger())
	data := bytes.Repeat([]byte("abcdef"), Threshold/6+1)
	blob, err := aipapi.NewContentBlob(store(t, s, data))
	if err != nil {
		t.Fatal(err)
	}
	r, err := blob.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	at, ok := r.(io.ReaderAt)
	if !ok {
		t.Fatal("spill-backed content lacks repositionable reads")
	}
	buf := make([]byte, 15)
	if n, err := at.ReadAt(buf, 32766); err != nil || n != len(buf) || !bytes.Equal(buf, data[32766:32766+len(buf)]) {
		t.Fatalf("section read length=%d: %v", n, err)
	}
	if _, err := io.ReadFull(r, buf); err != nil || !bytes.Equal(buf, data[:len(buf)]) {
		t.Fatalf("random read consumed sequential view: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := at.ReadAt(buf, 0); !errors.Is(err, aipapi.ErrContentBlobRead) {
		t.Fatalf("read after close: %v", err)
	}
}

func TestSession_VerifiedDigestRequiresLiveCompleteExtent(t *testing.T) {
	ledger := NewLedger()
	s := newTestSession(t, ledger)
	payload := bytes.Repeat([]byte("q"), Threshold)
	src := store(t, s, payload)
	blob, err := aipapi.NewContentBlob(src)
	if err != nil {
		t.Fatal(err)
	}
	r, err := src.Open()
	if err != nil {
		t.Fatal(err)
	}
	reader, ok := r.(*fragmentReader)
	if !ok {
		t.Fatalf("unexpected reader %T", r)
	}
	proof, err := reader.VerifiedDigestProof()
	if err != nil || proof == nil || reader.remaining != int64(len(payload)) {
		t.Fatalf("proof did not preserve unread extent: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := blobread.Digest(blob); err != nil || got != sha256.Sum256(payload) {
		t.Fatalf("digest = %x, %v", got, err)
	}
	s.storage.shrinkTo(Threshold-1, s.ledger)
	if got, err := blobread.Digest(blob); !errors.Is(err, aipapi.ErrContentBlobRead) || got != ([32]byte{}) {
		t.Fatalf("truncated extent produced digest: %x %v", got, err)
	}
	s.Close()
	if _, err := blobread.Digest(blob); !errors.Is(err, aipapi.ErrContentBlobRead) {
		t.Fatalf("closed extent: %v", err)
	}
}

func TestSession_BorrowCaptureRangeUsesExistingCharge(t *testing.T) {
	ledger := NewLedger()
	s := newTestSession(t, ledger)
	a := bytes.Repeat([]byte("a"), Threshold)
	b := bytes.Repeat([]byte("b"), Threshold)
	for _, data := range [][]byte{a, b} {
		if block, err := s.StoreCapture(bytes.NewReader(data), int64(len(data))); err != nil || block == nil {
			t.Fatalf("capture: %v", err)
		}
	}
	const charge = 2 * int64(SlabSize)
	want := append(bytes.Clone(a[17:]), b[:19]...)
	src, err := s.BorrowCaptureRange(t.Context(), 17, int64(len(want)), nil)
	if err != nil || src == nil {
		t.Fatalf("borrow: %v", err)
	}
	assertPayload(t, src, want)
	if src.SHA256() != sha256.Sum256(want) || ledger.used != charge {
		t.Fatalf("unexpected backing charge %d or digest", ledger.used)
	}
	if src, err := s.BorrowCaptureRange(t.Context(), Threshold+1, Threshold, nil); err != nil || src != nil {
		t.Fatalf("out of capture: %v", err)
	}
	declined := errors.New("fixture declined")
	if got, err := s.BorrowCaptureRange(t.Context(), 17, int64(len(want)), func([]byte) error { return declined }); got != nil || !errors.Is(err, declined) || ledger.used != charge {
		t.Fatalf("declined borrow changed ownership: %v, charge=%d", err, ledger.used)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := s.BorrowCaptureRange(ctx, 17, int64(len(want)), nil); got != nil || !errors.Is(err, context.Canceled) || ledger.used != charge {
		t.Fatalf("canceled borrow changed ownership: %v, charge=%d", err, ledger.used)
	}
	store(t, s, a)
	if got, err := s.BorrowCaptureRange(t.Context(), 2*Threshold, Threshold, nil); got != nil || err != nil {
		t.Fatalf("non-capture extent was borrowed: %v", err)
	}
	s.Close()
	if _, err := src.Open(); !errors.Is(err, ErrSpillClosed) || ledger.used != 0 {
		t.Fatalf("borrow survived owner close: %v, charge=%d", err, ledger.used)
	}
}

func TestSession_RepeatedStoresReuseCopyScratch(t *testing.T) {
	ledger := NewLedger()
	s := newTestSession(t, ledger)
	// Size the arena for every measured store so the assertion covers only the
	// per-fragment cost, not amortised slab growth.
	s.storage = &arena{}
	if !s.storage.grow(ledger, 11*SlabSize) {
		t.Fatal("ledger did not admit the measured arena")
	}
	payload := bytes.Repeat([]byte("x"), Threshold)
	reader := bytes.NewReader(payload)
	var last aipapi.BlobSource
	allocs := testing.AllocsPerRun(10, func() {
		reader.Reset(payload)
		var err error
		last, err = s.Store(reader, Threshold)
		if err != nil || last == nil {
			t.Fatalf("store: %v", err)
		}
	})
	if allocs > 1 {
		t.Errorf("allocations per repeated store = %g, want at most one published fragment", allocs)
	}
	assertPayload(t, last, payload)
	if ledger.scratch == nil || *ledger.scratch != ([copyScratchSize]byte{}) {
		t.Fatal("idle scratch must not retain request bytes")
	}
}

type nestedStoreReader struct {
	io.Reader
	onRead func()
}

func (r *nestedStoreReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if r.onRead != nil {
		f := r.onRead
		r.onRead = nil
		f()
	}
	return n, err
}

func TestSession_CopyScratchExclusiveAndCleared(t *testing.T) {
	ledger := NewLedger()
	first, second := newTestSession(t, ledger), newTestSession(t, ledger)
	a := bytes.Repeat([]byte("a"), Threshold)
	b := bytes.Repeat([]byte("b"), Threshold)
	reader := &nestedStoreReader{Reader: bytes.NewReader(a), onRead: func() {
		assertPayload(t, store(t, second, b), b)
	}}
	src, err := first.Store(reader, Threshold)
	if err != nil || src == nil {
		t.Fatalf("outer store: %v", err)
	}
	assertPayload(t, src, a)
	if _, err := first.Store(bytes.NewReader(a[:Threshold-1]), Threshold); !errors.Is(err, ErrSpillInput) {
		t.Fatalf("incomplete input: %v", err)
	}
	if ledger.scratch == nil || *ledger.scratch != ([copyScratchSize]byte{}) {
		t.Fatal("idle scratch must not retain request bytes after failed copy")
	}
	assertPayload(t, store(t, second, b), b)
}

func TestSession_SpillsAtExactThreshold(t *testing.T) {
	t.Parallel()
	const threshold = 64 << 10
	a := bytes.Repeat([]byte("a"), threshold)
	b := bytes.Repeat([]byte("b"), threshold+1)
	ledger := NewLedger()
	s := newTestSession(t, ledger)

	small := bytes.NewReader(a[:threshold-1])
	if src, err := s.Store(small, threshold-1); src != nil || err != nil || small.Len() != threshold-1 {
		t.Fatalf("below threshold must leave input inline and unread: src=%v err=%v remaining=%d", src, err, small.Len())
	}
	first := store(t, s, a)
	second := store(t, s, b)
	other := newTestSession(t, ledger)
	_ = store(t, other, a)
	if ledger.used != 4*int64(SlabSize) {
		t.Fatalf("ledger used %d bytes, want four slabs for two sessions", ledger.used)
	}
	for _, tc := range []struct {
		src  aipapi.BlobSource
		want []byte
	}{{first, a}, {second, b}} {
		blob, err := aipapi.NewContentBlob(tc.src)
		if err != nil {
			t.Fatal(err)
		}
		if blob.Len() != int64(len(tc.want)) || blob.SHA256() != sha256.Sum256(tc.want) {
			t.Errorf("blob metadata does not describe the exact fragment")
		}
		assertPayload(t, tc.src, tc.want)
	}
	s.Close()
	if ledger.used != int64(SlabSize) {
		t.Fatalf("closing one session released %d bytes, want one slab retained", ledger.used)
	}
	other.Close()
	if ledger.used != 0 {
		t.Fatal("owner close did not release the arena")
	}
}

func TestSession_ShortCaptureRequiresQualifyingCapture(t *testing.T) {
	t.Parallel()
	const tail = "last extent"
	ledger := &Ledger{limit: 2 * SlabSize}
	s := newTestSession(t, ledger)
	refuse := func(p string) {
		t.Helper()
		r := strings.NewReader(p)
		if src, err := s.StoreCapture(r, int64(len(p))); src != nil || err != nil || r.Len() != len(p) {
			t.Fatalf("continuation refusal: src=%v err=%v remaining=%d", src, err, r.Len())
		}
	}
	refuse(tail)
	if _, err := s.StoreCapture(strings.NewReader(tail), Threshold); !errors.Is(err, ErrSpillInput) {
		t.Fatalf("incomplete threshold write: %v", err)
	}
	refuse(tail)

	prefix := bytes.Repeat([]byte("x"), Threshold)
	first, err := s.StoreCapture(bytes.NewReader(prefix), int64(len(prefix)))
	if err != nil || first == nil {
		t.Fatalf("qualifying capture: %v", err)
	}
	refuse("")
	assertDeclineUnread(t, s, []byte(tail))
	src, err := s.StoreCapture(strings.NewReader(tail), int64(len(tail)))
	if err != nil || src == nil {
		t.Fatalf("qualifying session did not store the short extent: %v", err)
	}
	assertPayload(t, src, []byte(tail))
	assertPayload(t, first, prefix)
	if ledger.used != ledger.limit {
		t.Fatalf("continuation did not consume its exact budget: used=%d", ledger.used)
	}
	s.Close()
	if ledger.used != 0 {
		t.Fatal("close retained the arena budget")
	}
}

func TestSession_BudgetRemainsChargedUntilLastReaderCloses(t *testing.T) {
	t.Parallel()
	p := bytes.Repeat([]byte("x"), SlabSize)
	ledger := &Ledger{limit: SlabSize}
	owner := newTestSession(t, ledger)
	src := store(t, owner, p)
	r, err := src.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	other := newTestSession(t, ledger)
	var logs bytes.Buffer
	other.logger = slog.New(slog.NewTextHandler(&logs, nil))
	assertDeclineUnread(t, other, p)
	owner.Close()
	assertDeclineUnread(t, other, p)
	if count := strings.Count(logs.String(), "reason=spill_budget_exhausted"); count != 1 {
		t.Errorf("wanted one fallback diagnostic, got %d: %s", count, &logs)
	}
	if ledger.used != SlabSize {
		t.Fatalf("owner close released a live reader's arena: used=%d", ledger.used)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if ledger.used != 0 {
		t.Fatal("last reader did not release the arena")
	}
	assertPayload(t, store(t, other, p), p)
}

func assertDeclineUnread(t *testing.T, s *Session, p []byte) {
	t.Helper()
	r := bytes.NewReader(p)
	if src, err := s.Store(r, int64(len(p))); src != nil || err != nil || r.Len() != len(p) {
		t.Fatalf("spill refusal should leave input inline and unread: src=%v err=%v remaining=%d", src, err, r.Len())
	}
}

func TestSession_IncompleteInputDoesNotPublishOrConsumeBudget(t *testing.T) {
	t.Parallel()
	p := bytes.Repeat([]byte("x"), SlabSize)
	s := newTestSession(t, &Ledger{limit: SlabSize})
	if src, err := s.Store(bytes.NewReader(p[:SlabSize-1]), SlabSize); src != nil || !errors.Is(err, ErrSpillInput) {
		t.Fatalf("short source returned src=%v err=%v, want ErrSpillInput without a handle", src, err)
	}
	assertPayload(t, store(t, s, p), p)
}

func TestSession_ExistingReadersFinishAfterOwnerClose(t *testing.T) {
	t.Parallel()
	p := bytes.Repeat([]byte("abcd"), 16<<10)
	s := newTestSession(t, NewLedger())
	src := store(t, s, p)
	first, err := src.Open()
	if err != nil {
		t.Fatal(err)
	}
	second, err := src.Open()
	if err != nil {
		_ = first.Close()
		t.Fatal(err)
	}
	for _, r := range []io.ReadCloser{first, second} {
		t.Cleanup(func() { _ = r.Close() })
	}
	s.Close()
	if late, err := src.Open(); !errors.Is(err, ErrSpillClosed) || late != nil {
		t.Errorf("late open returned reader=%v err=%v, want ErrSpillClosed", late, err)
		if late != nil {
			_ = late.Close()
		}
	}
	if got, err := io.ReadAll(first); err != nil || !bytes.Equal(got, p) {
		t.Errorf("reader failed after owner close: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Error(err)
	}
	if got, err := io.ReadAll(second); err != nil || !bytes.Equal(got, p) {
		t.Errorf("second reader failed after a peer released: %v", err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestSession_UnexpectedSpillEOFIsAReadFailure(t *testing.T) {
	t.Parallel()
	s := newTestSession(t, NewLedger())
	src := store(t, s, bytes.Repeat([]byte("x"), SlabSize))
	// Force a premature EOF at the storage boundary, not the end of the section.
	s.storage.shrinkTo(1, s.ledger)
	r, err := src.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if _, err := io.ReadAll(r); !errors.Is(err, ErrSpillRead) {
		t.Errorf("unexpected EOF returned %v, want ErrSpillRead", err)
	}
	blob, err := aipapi.NewContentBlob(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := blobread.WithText(blob, Threshold, func(string, []byte) error {
		t.Error("truncated spill exposed plaintext")
		return nil
	}); !errors.Is(err, aipapi.ErrContentBlobRead) {
		t.Errorf("truncated spill view returned %v, want content read error", err)
	}
}

func TestSessionBorrowedViewPinsOnlyTheRequestedExtent(t *testing.T) {
	t.Parallel()
	session := newTestSession(t, NewLedger())
	store(t, session, bytes.Repeat([]byte("p"), SlabSize))
	// Exactly one slab starting on a slab boundary: the zero-copy borrow path.
	expected := strings.Repeat("this field", SlabSize/10+1)[:SlabSize]
	source := store(t, session, []byte(expected))
	blob, err := aipapi.NewContentBlob(source)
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
	borrowed, err := borrow.WithReadOnlyText(func(view string) error {
		session.Close()
		if view != expected {
			t.Errorf("borrowed view did not cover the exact %d-byte fragment", len(expected))
		}
		return nil
	})
	if err != nil || !borrowed {
		t.Fatalf("borrowed read failed: borrowed=%t err=%v", borrowed, err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
}

func newTestSession(t *testing.T, ledger *Ledger) *Session {
	t.Helper()
	s := NewSession(ledger, nil)
	t.Cleanup(s.Close)
	return s
}

func store(t *testing.T, s *Session, p []byte) aipapi.BlobSource {
	t.Helper()
	src, err := s.Store(bytes.NewReader(p), int64(len(p)))
	if err != nil || src == nil {
		t.Fatalf("eligible payload of %d bytes did not spill: src=%v err=%v", len(p), src, err)
	}
	return src
}

func assertPayload(t *testing.T, src interface{ Open() (io.ReadCloser, error) }, want []byte) {
	t.Helper()
	r, err := src.Open()
	if err != nil {
		t.Fatal(err)
	}
	got, readErr := io.ReadAll(r)
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if readErr != nil || !bytes.Equal(got, want) {
		t.Errorf("bad replay: got %d bytes, want %d, err=%v", len(got), len(want), readErr)
	}
}
