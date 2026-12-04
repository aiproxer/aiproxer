package frontendpipe

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"strings"
	"sync"

	"github.com/aiproxer/aiproxer/internal/core/jsonshape"
	"github.com/aiproxer/aiproxer/internal/core/largebody"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/decodeqos"
)

// NativeResponsesCreateKind is the shared classification of a Responses create
// body for the native Responses delegate seam. An owner that has a delegate
// installed uses it to decide whether the request describes provider-owned
// background work before canonical decode.
type NativeResponsesCreateKind uint8

const (
	// NativeResponsesCreateOrdinary means the body carries no true `background`
	// control, or no classification was attempted. The owner proceeds exactly
	// as it would without the seam.
	NativeResponsesCreateOrdinary NativeResponsesCreateKind = iota
	// NativeResponsesCreateBackground means the body carries a top-level
	// `background: true`. The owner hands the request to the delegate.
	NativeResponsesCreateBackground
	// NativeResponsesCreateUnclassified means the body is unreadable, exceeds
	// the bound, uses a coding other than gzip, or is not strict JSON. The
	// owner's own path then decides, and no path turns it into a synchronous
	// call for `background=true`.
	NativeResponsesCreateUnclassified
)

// errNativeBackgroundFound stops the scan as soon as a top-level
// `background: true` is seen, so the probe never reads past the control that
// decides the request.
var errNativeBackgroundFound = errors.New("frontendpipe: background create found")

// nativeProbeChunk bounds one read of the request body. A background control in
// a normally shaped create appears well inside the first chunk.
const nativeProbeChunk = 8 << 10

// ServeNativeResponsesCreate probes the create body and calls serve only for
// background work. The caller must defer ReleaseNativeResponsesProbe across
// both the delegate and the ordinary request path.
func (c Config) ServeNativeResponsesCreate(w http.ResponseWriter, r *http.Request, serve func(*http.Request) bool) bool {
	kind := peekNativeResponsesCreate(r.Context(), r, c)
	if kind != NativeResponsesCreateBackground {
		return false
	}
	delegated := r.WithContext(r.Context())
	delegated.Body = http.MaxBytesReader(w, r.Body, c.maxBodyLimit())
	return serve(delegated)
}

// ReleaseNativeResponsesProbe releases any replay storage that the body reader
// did not close, including when a delegate returns without reading its body.
func ReleaseNativeResponsesProbe(r *http.Request) {
	if replay, ok := r.Body.(*nativeProbeReplay); ok {
		_ = replay.release()
	}
}

func peekNativeResponsesCreate(ctx context.Context, r *http.Request, cfg Config) NativeResponsesCreateKind {
	if r == nil || r.Body == nil {
		return NativeResponsesCreateUnclassified
	}
	limit := cfg.maxBodyLimit()
	encoding := coding(r.Header)
	// A declared length over the wire probe cap cannot yield a native handoff.
	if encoding == codingUnsupported || r.ContentLength > limit {
		return NativeResponsesCreateUnclassified
	}

	bound := min(limit, math.MaxInt64-1) + 1
	original := r.Body
	raw := &nativeProbeCapture{
		reader:     io.LimitedReader{R: original, N: bound},
		chunkSize:  nativeProbeChunk,
		saveMissed: !cfg.LargePayload.Enabled,
	}
	var mem *nativeProbeMemory
	var spill *largebody.SpillBuffer
	if cfg.LargePayload.Enabled {
		lp := cfg.LargePayload
		memory := min(lp.EffectiveMemorySpoolBytes(), limit)
		if r.ContentLength > 0 {
			memory = min(memory, r.ContentLength)
		}
		var reservation *largebody.SpoolReservation
		if lp.SpoolLedger != nil {
			var err error
			reservation, err = lp.SpoolLedger.Reserve(memory)
			if err != nil {
				return NativeResponsesCreateUnclassified
			}
		}
		var err error
		spill, err = largebody.NewSpillBuffer(largebody.SpillConfig{
			SpoolDir: lp.SpoolDir, MemorySpoolBytes: memory, Reservation: reservation,
			CopyBufferSize: nativeProbeChunk, OnRemovalFailure: spillRemovalNotice(ctx, cfg.Log),
		})
		if err != nil {
			reservation.Release()
			return NativeResponsesCreateUnclassified
		}
		raw.store = func(p []byte, _ bool) error {
			_, err := spill.Write(p)
			return err
		}
	} else if encoding == codingGzip {
		reservation, err := cfg.LargePayload.NativeGzipReplayLedger.BeginReservation()
		if err != nil {
			return NativeResponsesCreateUnclassified
		}
		encoded := &nativeProbeEncoded{reservation: reservation}
		raw.encoded = encoded
		raw.store = encoded.retain
		raw.fillChunks = true
	} else {
		mem = &nativeProbeMemory{}
		mem.limiter, _ = cfg.DecodeAdmission.(*decodeqos.Limiter)
		if mem.limiter != nil {
			raw.chunkSize = retainedBodyChunk
			raw.fillInitial = r.ContentLength <= 0 &&
				mem.limiter.ByteLimit()-int64(retainedByteLimit(limit)) < retainedBodyChunk
		}
		raw.store = func(p []byte, last bool) error {
			data, err := mem.appendChunk(ctx, mem.data, p, bound, r.ContentLength, last)
			if err == nil {
				mem.data = data
			}
			return err
		}
	}

	var source io.Reader = raw
	var gzr *gzip.Reader
	var err error
	if encoding == codingGzip {
		gzr, err = gzip.NewReader(raw)
		source = gzr
	}
	kind := NativeResponsesCreateUnclassified
	if err == nil {
		kind = scanNativeCreate(ctx, source, bound, encoding == codingGzip)
	}
	if gzr != nil {
		_ = gzr.Close()
	}
	if raw.reader.N == 0 || raw.failed() {
		kind = NativeResponsesCreateUnclassified
	}
	replay, err := raw.replay(original, mem, spill)
	r.Body = replay
	if err != nil {
		return NativeResponsesCreateUnclassified
	}
	return kind
}

func scanNativeCreate(ctx context.Context, source io.Reader, bound int64, compressed bool) NativeResponsesCreateKind {
	classifier := newNativeCreateClassifier(ctx, bound)
	reader := io.LimitedReader{R: source, N: bound}
	var chunk [nativeProbeChunk]byte
	background := false
	for {
		n, err := reader.Read(chunk[:])
		if reader.N == 0 || err != nil && err != io.EOF {
			return NativeResponsesCreateUnclassified
		}
		if n > 0 && !background {
			if feedErr := classifier.observe(chunk[:n]); feedErr != nil {
				if !errors.Is(feedErr, errNativeBackgroundFound) {
					return NativeResponsesCreateUnclassified
				}
				if !compressed {
					return NativeResponsesCreateBackground
				}
				// Validate the full decoded size and gzip checksum before handoff.
				background = true
			}
		}
		if err == io.EOF {
			if background {
				return NativeResponsesCreateBackground
			}
			return classifier.finish()
		}
	}
}

type nativeProbeCapture struct {
	reader      io.LimitedReader
	store       func([]byte, bool) error
	encoded     *nativeProbeEncoded
	chunkSize   int
	fillChunks  bool
	fillInitial bool
	readErr     error
	writeErr    error
	saveMissed  bool
	missed      []byte
}

func (c *nativeProbeCapture) Read(p []byte) (int, error) {
	if c.readErr != nil {
		return 0, c.readErr
	}
	if c.writeErr != nil {
		return 0, c.writeErr
	}
	if c.reader.N == 0 {
		// Exhausting the probe's bound does not end the underlying body.
		return 0, io.EOF
	}
	p = p[:min(int64(min(len(p), c.chunkSize)), c.reader.N)]
	var n int
	var err error
	if c.fillChunks || c.fillInitial {
		n, err = readInitialChunk(&c.reader, p)
		c.fillInitial = false
	} else {
		n, err = c.reader.Read(p)
	}
	c.readErr = err
	if n > 0 {
		if c.writeErr = c.store(p[:n], err == io.EOF); c.writeErr != nil {
			if c.saveMissed {
				c.missed = bytes.Clone(p[:n])
			}
			return 0, c.writeErr
		}
	}
	return n, err
}

func (c *nativeProbeCapture) failed() bool {
	return c.writeErr != nil || c.readErr != nil && c.readErr != io.EOF
}

func (c *nativeProbeCapture) replay(original io.ReadCloser, mem *nativeProbeMemory, spill *largebody.SpillBuffer) (*nativeProbeReplay, error) {
	tail := io.Reader(original)
	if c.readErr != nil {
		tail = &nativeProbeTail{Reader: original, err: c.readErr}
	}
	replay := &nativeProbeReplay{Closer: original}
	if spill == nil {
		var prefix io.Reader = mem
		if c.encoded != nil {
			replay.prefix = c.encoded
			prefix = c.encoded
		}
		if len(c.missed) > 0 {
			tail = io.MultiReader(bytes.NewReader(c.missed), tail)
		}
		replay.Reader = io.MultiReader(prefix, tail)
		replay.memory = mem
		replay.tail = tail
		return replay, nil
	}
	prefix, err := spill.Open()
	if err != nil {
		_ = spill.Close()
		replay.Reader = &nativeProbeTail{Reader: tail, err: err}
		return replay, err
	}
	replay.Reader = io.MultiReader(prefix, bytes.NewReader(spill.TakeUnwrittenSuffix()), tail)
	replay.prefix = prefix
	replay.spill = spill
	replay.tail = tail
	replay.captureErr = c.writeErr
	return replay, nil
}

// nativeProbeTail replays the original read error at the end of the captured
// prefix. EOF is terminal and other errors are emitted exactly once.
type nativeProbeTail struct {
	io.Reader
	err error
}

func (t *nativeProbeTail) Read(p []byte) (int, error) {
	if t.err == nil {
		return t.Reader.Read(p)
	}
	err := t.err
	if err != io.EOF {
		t.err = nil
	}
	return 0, err
}

type nativeProbeMemory struct {
	mu sync.Mutex
	retainedBody
	data []byte
}

type nativeProbeEncoded struct {
	mu          sync.Mutex
	chunks      net.Buffers
	reservation *largebody.SpoolReservation
}

func (m *nativeProbeEncoded) retain(p []byte, _ bool) error {
	if err := m.reservation.ReserveMore(int64(len(p))); err != nil {
		return err
	}
	m.chunks = append(m.chunks, bytes.Clone(p))
	return nil
}

func (m *nativeProbeEncoded) Read(p []byte) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, err := m.chunks.Read(p)
	if len(m.chunks) == 0 {
		_ = m.reservation.Release()
	}
	return n, err
}

func (m *nativeProbeEncoded) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.chunks = nil
	m.reservation.Release()
	return nil
}

func (m *nativeProbeMemory) Read(p []byte) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, m.data)
	m.data = m.data[n:]
	if len(m.data) == 0 {
		m.data = nil
		m.close()
	}
	return n, nil
}

func (m *nativeProbeMemory) discard() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data = nil
	m.close()
}

func (m *nativeProbeMemory) take(owner *retainedBody) []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	data := m.data
	owner.release = m.release
	m.data, m.release = nil, nil
	return data
}

type nativeProbeReplay struct {
	io.Reader
	io.Closer
	memory     *nativeProbeMemory
	prefix     io.ReadCloser
	spill      *largebody.SpillBuffer
	tail       io.Reader
	captureErr error
}

func (r *nativeProbeReplay) Close() error {
	return errors.Join(r.Closer.Close(), r.release())
}

func (r *nativeProbeReplay) release() error {
	if r.memory != nil {
		r.memory.discard()
	}
	var err error
	if r.prefix != nil {
		err = r.prefix.Close()
	}
	if r.spill != nil {
		err = errors.Join(err, r.spill.Close())
	}
	return err
}

// takeRetained transfers the already-accounted identity prefix to canonical capture.
func (r *nativeProbeReplay) takeRetained(owner *retainedBody) ([]byte, io.ReadCloser) {
	return r.memory.take(owner), &nativeProbeReplay{Reader: r.tail, Closer: r.Closer}
}

// takeCapture transfers the spool to ordinary capture, which continues
// reading from the remaining body without reserving or writing the prefix again.
func (r *nativeProbeReplay) takeCapture() (*largebody.SpillBuffer, io.ReadCloser) {
	spill := r.spill
	_ = r.prefix.Close()
	r.spill = nil
	return spill, &nativeProbeReplay{Reader: r.tail, Closer: r.Closer}
}

// nativeCreateClassifier streams JSON events from the scanner and records the
// top-level `background` value.
type nativeCreateClassifier struct {
	unsupported bool
	scanner     *jsonshape.Scanner
}

func newNativeCreateClassifier(ctx context.Context, maxBodyBytes int64) *nativeCreateClassifier {
	c := &nativeCreateClassifier{}
	handler := jsonshape.EventHandlerFunc(func(e jsonshape.Event) error {
		if !e.TopLevel || e.Key != "background" || e.Type == jsonshape.EventKey {
			return nil
		}
		switch e.Type {
		case jsonshape.EventTrue:
			return errNativeBackgroundFound
		case jsonshape.EventFalse, jsonshape.EventNull:
			return nil
		default:
			// A boolean control typed any other way is refused by the owner's
			// decode; the probe declines it rather than guessing.
			c.unsupported = true
			return nil
		}
	})
	limits := jsonshape.RequestEnvelopeLimits()
	limits.MaxBytes = maxBodyBytes
	limits.RejectDuplicateNames = true
	c.scanner = jsonshape.NewScanner(ctx, limits, jsonshape.WithEventHandler(handler))
	return c
}

func (c *nativeCreateClassifier) observe(chunk []byte) error {
	return c.scanner.Feed(chunk)
}

// finish closes the stream and reports the verdict for a body that was fed to
// the end without resolving `background`. Malformed JSON, trailing data, a
// truncated body and a non-boolean control all decline.
func (c *nativeCreateClassifier) finish() NativeResponsesCreateKind {
	if _, err := c.scanner.Finish(); err != nil {
		return NativeResponsesCreateUnclassified
	}
	if c.unsupported {
		return NativeResponsesCreateUnclassified
	}
	return NativeResponsesCreateOrdinary
}

// coding reduces the request's Content-Encoding to the one form the probe can
// read. Identity or an absent header stays uncoded; exactly one gzip token is
// decompressible; anything else, including stacked codings, is unsupported.
type contentCodingKind uint8

const (
	codingIdentity contentCodingKind = iota
	codingGzip
	codingUnsupported
)

func coding(h http.Header) contentCodingKind {
	seen := codingIdentity
	for _, value := range h.Values("Content-Encoding") {
		for part := range strings.SplitSeq(value, ",") {
			switch strings.ToLower(strings.TrimSpace(part)) {
			case "", "identity":
				continue
			case "gzip":
				if seen == codingGzip {
					return codingUnsupported
				}
				seen = codingGzip
			default:
				return codingUnsupported
			}
		}
	}
	return seen
}
