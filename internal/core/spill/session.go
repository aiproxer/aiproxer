package spill

import (
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// Threshold is the smallest decoded fragment eligible for spill storage.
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

// Session owns at most one spill file for a request. One lexical owner calls
// Store and Close, without overlap. Blob sources and their readers may be used
// concurrently, including while the owner closes the session.
type Session struct {
	ledger *Ledger
	logger *slog.Logger
	create func() (spillFile, error)
	remove func(string) error

	// Only the lexical owner writes the file or updates the charge. Once
	// published, the file is detached under mu only after Close and the last
	// reader release. Published sections are never overwritten.
	file            spillFile
	charged         int64
	rollbackFailed  bool
	budgetReported  bool
	storageReported bool

	mu      sync.Mutex
	closed  bool
	readers int
}

type spillFile interface {
	io.ReaderAt
	io.WriterAt
	Name() string
	Truncate(int64) error
	Close() error
}

// NewSession borrows the shared ledger. File creation is lazy and uses the OS
// temporary directory. A nil ledger disables storage; a nil logger uses slog.Default.
func NewSession(ledger *Ledger, logger *slog.Logger) *Session {
	if logger == nil {
		logger = slog.Default()
	}
	return &Session{
		ledger: ledger,
		logger: logger,
		create: func() (spillFile, error) { return createSpillFile(os.TempDir()) },
		remove: os.Remove,
	}
}

func createSpillFile(dir string) (spillFile, error) {
	for range 3 {
		path := filepath.Join(dir, "aip_spill_"+rand.Text()+".tmp")
		f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if !errors.Is(err, os.ErrExist) {
			return f, err
		}
	}
	return nil, os.ErrExist
}

// Store tries to spill exactly size bytes, publishing an immutable source only
// after the full fragment is written. A nil source and nil error means the
// caller should keep the fragment inline under its existing admission limits.
// Threshold, budget, and allocation refusals leave src unread. The caller
// must be able to replay src if a write fails after copying starts.
func (s *Session) Store(src io.Reader, size int64) (aipapi.BlobSource, error) {
	if s.closed {
		return nil, ErrSpillClosed
	}
	if size < 0 {
		return nil, ErrSpillInput
	}
	if size < Threshold || s.rollbackFailed {
		return nil, nil
	}
	if src == nil {
		return nil, ErrSpillInput
	}
	if !s.ledger.reserve(size) {
		s.reportFallback("spill_budget_exhausted", &s.budgetReported)
		return nil, nil
	}
	if s.file == nil {
		file, err := s.create()
		if err != nil {
			s.ledger.release(size)
			s.reportFallback("spill_storage_unavailable", &s.storageReported)
			return nil, nil
		}
		s.file = file
	}

	off := s.charged
	written, digest, err := copyFragment(s.file, off, size, src)
	if err != nil {
		s.rollback(size, written)
		if errors.Is(err, errSpillWrite) {
			s.reportFallback("spill_storage_unavailable", &s.storageReported)
			return nil, nil
		}
		return nil, err
	}
	s.charged += size
	return &fragment{session: s, off: off, size: size, digest: digest}, nil
}

func copyFragment(file spillFile, off, size int64, src io.Reader) (int64, [32]byte, error) {
	var buf [32 << 10]byte
	h := sha256.New()
	var written int64
	for written < size {
		chunk := buf[:min(int64(len(buf)), size-written)]
		if _, err := io.ReadFull(src, chunk); err != nil {
			return written, [32]byte{}, ErrSpillInput
		}
		n, err := file.WriteAt(chunk, off+written)
		written += int64(n)
		if err != nil || n != len(chunk) {
			return written, [32]byte{}, errSpillWrite
		}
		_, _ = h.Write(chunk)
	}
	var digest [32]byte
	h.Sum(digest[:0])
	return written, digest, nil
}

func (s *Session) rollback(reserved, written int64) {
	if written == 0 || s.file.Truncate(s.charged) == nil {
		s.ledger.release(reserved)
		return
	}
	// The failed append's bytes still occupy disk, but no reader can see them.
	// Keep the charge and refuse new writes until the owner closes the file.
	s.rollbackFailed = true
	s.charged += written
	s.ledger.release(reserved - written)
	s.reportFallback("spill_storage_unavailable", &s.storageReported)
}

func (s *Session) reportFallback(reason string, reported *bool) {
	if !*reported {
		*reported = true
		s.logger.Warn("request spill unavailable; keeping fragments inline", "reason", reason)
	}
}

// Close stops admitting readers. It cleans up immediately if no readers are
// open; otherwise the last reader cleans up after closing its view. Cleanup
// failures are diagnostic only and never change the request outcome.
func (s *Session) Close() {
	s.mu.Lock()
	s.closed = true
	file, charge := s.detachIdleFile()
	s.mu.Unlock()
	s.cleanup(file, charge)
}

func (s *Session) releaseReader() {
	s.mu.Lock()
	s.readers--
	file, charge := s.detachIdleFile()
	s.mu.Unlock()
	s.cleanup(file, charge)
}

func (s *Session) detachIdleFile() (spillFile, int64) {
	if !s.closed || s.readers != 0 {
		return nil, 0
	}
	file, charge := s.file, s.charged
	s.file, s.charged = nil, 0
	return file, charge
}

func (s *Session) cleanup(file spillFile, charge int64) {
	if file == nil {
		return
	}
	path := file.Name()
	closeErr := file.Close()
	removeErr := s.remove(path)
	s.ledger.release(charge)
	if closeErr != nil {
		s.logger.Error("request spill cleanup failed", "reason", "spill_close_failed")
	}
	if removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		s.logger.Error("request spill cleanup failed", "reason", "spill_remove_failed")
	}
}

func (*Session) String() string   { return "spill.Session" }
func (*Session) GoString() string { return "spill.Session" }

type fragment struct {
	session *Session
	off     int64
	size    int64
	digest  [32]byte
}

func (f *fragment) Len() int64       { return f.size }
func (f *fragment) SHA256() [32]byte { return f.digest }

func (f *fragment) Open() (io.ReadCloser, error) {
	s := f.session
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrSpillClosed
	}
	s.readers++
	return &fragmentReader{
		session:   s,
		view:      io.NewSectionReader(s.file, f.off, f.size),
		remaining: f.size,
	}, nil
}

func (fragment) String() string   { return "spill.fragment" }
func (fragment) GoString() string { return "spill.fragment" }

type fragmentReader struct {
	mu        sync.Mutex
	session   *Session
	view      *io.SectionReader
	remaining int64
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

func (r *fragmentReader) Close() error {
	r.mu.Lock()
	s := r.session
	r.session, r.view = nil, nil
	r.mu.Unlock()
	if s != nil {
		s.releaseReader()
	}
	return nil
}

func (*fragmentReader) String() string   { return "spill.fragmentReader" }
func (*fragmentReader) GoString() string { return "spill.fragmentReader" }
