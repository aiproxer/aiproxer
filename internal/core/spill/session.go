package spill

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"log/slog"
	"sync"
	"unsafe"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// Threshold is the smallest decoded fragment eligible for spill storage. It is
// also the default for sessions whose ledger does not configure one.
const Threshold = 64 << 10

var (
	// ErrSpillClosed means the session no longer admits new writes or readers.
	ErrSpillClosed = errors.New("spill: session closed")
	// ErrSpillInput means the input could not provide the declared fragment.
	ErrSpillInput = errors.New("spill: invalid or incomplete fragment input")
	// ErrSpillRead means a published spill fragment could not be read.
	ErrSpillRead = errors.New("spill: fragment read failed")

	errSpillWrite = errors.New("spill: fragment write failed")
)

// Session owns at most one slab arena for a request. One lexical owner writes
// and closes it, without overlap. Blob sources and their readers may be used
// concurrently, including while the owner closes the session.
type Session struct {
	ledger    *Ledger
	logger    *slog.Logger
	threshold int64

	// Only the lexical owner writes the arena or updates the charge. Once
	// published, the arena is detached under mu only after Close and the last
	// reader release. Published ranges are never overwritten.
	storage        *arena
	charged        int64
	captured       int64
	budgetReported bool
	writeReported  bool

	mu      sync.Mutex
	closed  bool
	readers int
}

// NewSession borrows the shared ledger. The ledger's immutable threshold policy
// selects the inline threshold; an absent policy falls back to [Threshold]. Slab
// allocation is lazy. A nil ledger disables storage; a nil logger uses
// slog.Default.
func NewSession(ledger *Ledger, logger *slog.Logger) *Session {
	if logger == nil {
		logger = slog.Default()
	}
	threshold := int64(Threshold)
	if ledger != nil && ledger.threshold > 0 {
		threshold = ledger.threshold
	}
	return &Session{ledger: ledger, logger: logger, threshold: threshold}
}

// ThresholdBytes returns the minimum eligible decoded fragment size for this session.
func (s *Session) ThresholdBytes() int64 { return s.threshold }

// Store tries to spill exactly size bytes, publishing an immutable source only
// after the full fragment is written. A nil source and nil error means the
// caller should keep the fragment inline under its existing admission limits.
// Threshold and budget refusals leave src unread. The caller must be able to
// replay src if a copy fails after reading starts.
func (s *Session) Store(src io.Reader, size int64) (aipapi.BlobSource, error) {
	f, err := s.store(src, size, false, true)
	if f == nil {
		return nil, err
	}
	return f, err
}

// StoreCapture stores a provisional replay extent, not a canonical blob.
// A short extent requires an existing qualifying capture.
func (s *Session) StoreCapture(src io.Reader, size int64) (*Extent, error) {
	if s.closed {
		return nil, ErrSpillClosed
	}
	if s.charged != s.captured {
		return nil, ErrSpillInput
	}
	f, err := s.store(src, size, size < s.threshold && size >= 0, false)
	if f == nil {
		return nil, err
	}
	s.captured += size
	return &f.Extent, err
}

// BorrowCaptureRange publishes a canonical fragment from an existing immutable
// range of the captured request. A range that includes an inline tail or is
// below the session threshold is not eligible. The already charged backing stays
// owned by the session; readers have the same lifetime as ordinary stored
// fragments. The optional inspector may reject the range, but must not retain
// the borrowed span.
func (s *Session) BorrowCaptureRange(ctx context.Context, off, size int64, inspect func([]byte) error) (aipapi.BlobSource, error) {
	if off < 0 || size < 0 {
		return nil, ErrSpillInput
	}
	if size < s.threshold || off > s.captured || size > s.captured-off {
		return nil, nil
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ErrSpillClosed
	}
	s.readers++
	s.mu.Unlock()
	defer s.releaseReader()

	f := &fragment{Extent: Extent{session: s, off: off, size: size}}
	h := sha256.New()
	err := s.storage.forEachSpan(off, size, func(span []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, _ = h.Write(span)
		if inspect != nil {
			return inspect(span)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	h.Sum(f.digest[:0])
	return f, nil
}

func (s *Session) store(src io.Reader, size int64, continuation, digestRequired bool) (*fragment, error) {
	switch {
	case s.closed:
		return nil, ErrSpillClosed
	case size < 0:
		return nil, ErrSpillInput
	case continuation:
		if size == 0 || size >= s.threshold || s.charged < s.threshold {
			return nil, nil
		}
	case size < s.threshold:
		return nil, nil
	}
	if src == nil {
		return nil, ErrSpillInput
	}
	off := s.charged
	end := off + size
	if end < off {
		return nil, ErrSpillInput
	}
	if s.storage == nil {
		s.storage = &arena{}
	}
	if !s.storage.grow(s.ledger, end) {
		s.ledger.noteRefusal()
		s.reportFallback("spill_budget_exhausted", &s.budgetReported)
		return nil, nil
	}

	digest, err := s.copyFragment(off, size, src, digestRequired)
	if err != nil {
		// Discard every unpublished byte and its slabs; published ranges stay.
		s.storage.shrinkTo(off, s.ledger)
		if !errors.Is(err, ErrSpillInput) {
			s.reportFallback("spill_write_failed", &s.writeReported)
			return nil, nil
		}
		return nil, err
	}
	s.charged = end
	return &fragment{Extent: Extent{session: s, off: off, size: size}, digest: digest}, nil
}

const copyScratchSize = 32 << 10

func (s *Session) copyFragment(off, size int64, src io.Reader, digestRequired bool) ([32]byte, error) {
	buf := s.ledger.takeScratch()
	defer s.ledger.returnScratch(buf)
	h := sha256.New()
	for written := int64(0); written < size; {
		chunk := buf[:min(int64(len(buf)), size-written)]
		if _, err := io.ReadFull(src, chunk); err != nil {
			return [32]byte{}, ErrSpillInput
		}
		if err := s.storage.writeAt(chunk, off+written); err != nil {
			return [32]byte{}, err
		}
		written += int64(len(chunk))
		if digestRequired {
			_, _ = h.Write(chunk)
		}
	}
	var digest [32]byte
	if digestRequired {
		h.Sum(digest[:0])
	}
	return digest, nil
}

func (s *Session) reportFallback(reason string, reported *bool) {
	if !*reported {
		*reported = true
		s.logger.Warn("request spill unavailable; keeping fragments inline", "reason", reason)
	}
}

// Close stops admitting readers. It releases the slabs immediately if no
// readers are open; otherwise the last reader releases them.
func (s *Session) Close() {
	s.mu.Lock()
	s.closed = true
	storage := s.detachIdleStorage()
	s.mu.Unlock()
	s.cleanup(storage)
}

func (s *Session) releaseReader() {
	s.mu.Lock()
	s.readers--
	storage := s.detachIdleStorage()
	s.mu.Unlock()
	s.cleanup(storage)
}

func (s *Session) detachIdleStorage() *arena {
	if !s.closed || s.readers != 0 {
		return nil
	}
	storage := s.storage
	s.storage, s.charged = nil, 0
	return storage
}

func (s *Session) cleanup(storage *arena) {
	if storage == nil {
		return
	}
	storage.release(s.ledger)
}

func (*Session) String() string   { return "spill.Session" }
func (*Session) GoString() string { return "spill.Session" }

type fragment struct {
	Extent
	digest [32]byte
}

func (f *fragment) SHA256() [32]byte { return f.digest }

func (f *fragment) Open() (io.ReadCloser, error) {
	return f.open(&f.digest)
}

// Extent is an immutable provisional replay section owned by a Session.
// It cannot be used as a canonical BlobSource.
type Extent struct {
	session *Session
	off     int64
	size    int64
}

func (f *Extent) Len() int64 { return f.size }

func (f *Extent) Open() (io.ReadCloser, error) {
	return f.open(nil)
}

func (f *Extent) open(digest *[32]byte) (io.ReadCloser, error) {
	s := f.session
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrSpillClosed
	}
	s.readers++
	r := &fragmentReader{
		session:   s,
		view:      io.NewSectionReader(s.storage, f.off, f.size),
		remaining: f.size,
		digest:    digest,
	}
	return r, nil
}

func (fragment) String() string   { return "spill.fragment" }
func (fragment) GoString() string { return "spill.fragment" }
func (Extent) String() string     { return "spill.Extent" }
func (Extent) GoString() string   { return "spill.Extent" }

type fragmentReader struct {
	mu        sync.Mutex
	session   *Session
	view      *io.SectionReader
	remaining int64
	digest    *[32]byte
}

// VerifiedDigestProof is available only for a live, unread canonical extent
// whose owner hashed the published immutable plaintext. Provisional captures
// require a real read.
func (r *fragmentReader) VerifiedDigestProof() (any, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.session == nil {
		return nil, ErrSpillClosed
	}
	_, off, size := r.view.Outer()
	if r.digest == nil || r.remaining != size {
		return nil, nil
	}
	complete, err := r.session.storage.complete(off, size)
	if !complete || err != nil {
		return nil, err
	}
	return blobread.VerifiedDigestProof(r, size, *r.digest), nil
}

func (r *fragmentReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.session == nil {
		return 0, ErrSpillClosed
	}
	n, err := r.view.Read(p)
	r.remaining -= int64(n)
	if err != nil && (err != io.EOF || r.remaining != 0) {
		return n, ErrSpillRead
	}
	return n, err
}

func (r *fragmentReader) ReadAt(p []byte, off int64) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.session == nil {
		return 0, ErrSpillClosed
	}
	n, err := r.view.ReadAt(p, off)
	if err != nil && err != io.EOF {
		return n, ErrSpillRead
	}
	return n, err
}

// WithReadOnlyText borrows a contiguous view for a synchronous consumer.
// Ranges whose slabs are not consecutive slices of one block ask the
// caller to fall back to an ordinary read.
func (r *fragmentReader) WithReadOnlyText(visit func(string) error) (used bool, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.session == nil {
		return false, ErrSpillClosed
	}
	storage, off, size := r.view.Outer()
	got, ok := storage.(*arena)
	if !ok {
		return false, nil
	}
	span, ok := got.contiguousSpan(off, size)
	if !ok {
		return false, nil
	}
	return true, visit(unsafe.String(unsafe.SliceData(span), len(span)))
}

func (r *fragmentReader) Close() error {
	r.mu.Lock()
	s := r.session
	r.session, r.view, r.digest = nil, nil, nil
	r.mu.Unlock()
	if s != nil {
		s.releaseReader()
	}
	return nil
}

func (*fragmentReader) String() string   { return "spill.fragmentReader" }
func (*fragmentReader) GoString() string { return "spill.fragmentReader" }
