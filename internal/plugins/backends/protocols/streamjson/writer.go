// Package streamjson delivers provider JSON without buffering spill-backed payloads.
package streamjson

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"golang.org/x/sync/errgroup"
)

const smallBody = 64 << 10

// maxInlineMiddlewareBody bounds the encode-once Middleware fast path.
// Above it, all-inline bodies keep the streaming Prepare path: #2893
// deliberately streams slots whose escaped forms exceed the 64 KiB
// measure cache instead of retaining a duplicate of the whole body.
// Measured with BenchmarkEgressTypicalChain on this host: the ~600 KiB
// typical/plain shape wins by avoiding the pipe goroutine, while the
// 4.2 MiB max/plain shape gains no CPU and the 2.2 MiB bigparts shape
// trades 42% CPU for +252% allocated bytes when buffered eagerly.
const maxInlineMiddlewareBody = 1 << 20

var inlineBuffers sync.Pool

func acquireInline() *bytes.Buffer {
	if b, ok := inlineBuffers.Get().(*bytes.Buffer); ok {
		return b
	}
	return new(bytes.Buffer)
}

// EncodedBody owns either the pooled inline body or a replayable spill encoder.
// The send owner calls Close after all attempts have returned.
type EncodedBody struct {
	inline *bytes.Buffer
	write  func(context.Context, io.Writer) error
	length int64
}

// Prepare measures the replay body without computing an unused digest.
func Prepare(ctx context.Context, skeleton []byte, fragments Fragments) (*EncodedBody, error) {
	return fragments.Measure().Prepare(ctx, skeleton)
}

// PrepareDigested also commits to the exact provider bytes for prepared sends.
func PrepareDigested(ctx context.Context, skeleton []byte, fragments Fragments) (*EncodedBody, [32]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, [32]byte{}, err
	}
	write := fragments.encoder(skeleton)
	if write == nil {
		return inlineEncodedBody(skeleton), sha256.Sum256(skeleton), nil
	}
	h := sha256.New()
	w := countWriter{Writer: h}
	if err := write(ctx, &w); err != nil {
		return nil, [32]byte{}, err
	}
	var digest [32]byte
	h.Sum(digest[:0])
	return &EncodedBody{write: write, length: w.n}, digest, nil
}

func inlineEncodedBody(skeleton []byte) *EncodedBody {
	body := &EncodedBody{length: int64(len(skeleton))}
	if len(skeleton) < smallBody {
		body.inline = acquireInline()
		body.inline.Write(skeleton)
	} else {
		body.inline = bytes.NewBuffer(skeleton)
	}
	return body
}

// LengthMeasure is owned by one body preparation. Item ceilings and the
// enclosing request use the same exact escaped-length measurements.
type LengthMeasure struct {
	fragments Fragments
	lengths   map[int]int64
	encoded   [][]byte
	cache     bool
}

// Measure returns f's LengthMeasure, backfilling escaped markers for
// custom (non-"__aip_") slots that lack one. Project slots arrive
// ready (blank markers precomputed, normal markers never need one),
// so the common path copies nothing; the clone happens only when a
// literal-built slot actually needs a fill, and the caller's slots
// are never mutated.
func (f Fragments) Measure() *LengthMeasure {
	var slots []fragment
	for i := range f.slots {
		slot := &f.slots[i]
		if slot.escapedMarker == nil && slot.marker != "" && !strings.HasPrefix(slot.marker, "__aip_") {
			if slots == nil {
				slots = slices.Clone(f.slots)
			}
			slots[i].escapedMarker = escapedMarkerBytes(slot.marker)
		}
	}
	if slots != nil {
		f.slots = slots
	}
	return &LengthMeasure{fragments: f}
}

func (m *LengthMeasure) EncodedLen(ctx context.Context, skeleton []byte) (int, error) {
	length, err := m.measure(ctx, skeleton, m.fragments.replacements(skeleton))
	if err != nil {
		return 0, err
	}
	if length > math.MaxInt {
		return 0, io.ErrShortBuffer
	}
	return int(length), nil
}

func (m *LengthMeasure) Prepare(ctx context.Context, skeleton []byte) (*EncodedBody, error) {
	m.cache = true
	spans := m.fragments.replacements(skeleton)
	length, err := m.measure(ctx, skeleton, spans)
	if err != nil {
		return nil, err
	}
	if len(spans) == 0 {
		return inlineEncodedBody(skeleton), nil
	}
	return &EncodedBody{write: m.fragments.encodeReplacementsCached(skeleton, spans, m.encoded), length: length}, nil
}

func (m *LengthMeasure) measure(ctx context.Context, skeleton []byte, spans []replacement) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if len(spans) == 0 {
		return int64(len(skeleton)), nil
	}
	length, cursor := int64(len(skeleton)), 0
	var w *countWriter
	var buf *bufio.Writer
	var scratchBuf *[]byte
	var reader *bufio.Reader
	defer func() {
		releaseFragmentWriter(buf)
		releaseFragmentBuf(scratchBuf)
		releaseFragmentReader(reader)
	}()
	for _, span := range spans {
		if span.start < cursor {
			return 0, aipapi.ErrInvalidContentBlob
		}
		cursor = span.end
		n, ok := m.lengths[span.slot]
		if !ok {
			slot := m.fragments.slots[span.slot]
			if text, verbatim := slot.verbatimText(); verbatim {
				if err := ctx.Err(); err != nil {
					return 0, err
				}
				n = int64(len(text))
			} else if text, ok := slot.inlineText(); ok {
				if m.cache && len(text) <= 64<<10 {
					var err error
					if n, err = m.cacheInlineSlot(ctx, span.slot, text); err != nil {
						return 0, err
					}
				} else {
					if scratchBuf == nil {
						scratchBuf = acquireFragmentBuf()
					}
					dst, err := slot.appendEncodedInline(ctx, (*scratchBuf)[:0], text, m.fragments.escapeHTML)
					*scratchBuf = dst
					if err != nil {
						return 0, err
					}
					n = int64(len(dst))
				}
			} else {
				if buf == nil {
					if w == nil {
						w = &countWriter{Writer: io.Discard}
					}
					buf = acquireFragmentWriter(w)
				} else {
					buf.Reset(w)
				}
				if reader == nil {
					reader = acquireFragmentReader()
				}
				before := w.n
				if err := slot.encodeBlob(ctx, buf, m.fragments.escapeHTML, reader); err != nil {
					return 0, err
				}
				if err := buf.Flush(); err != nil {
					return 0, err
				}
				n = w.n - before
			}
			if m.lengths == nil {
				m.lengths = make(map[int]int64)
			}
			m.lengths[span.slot] = n
		} else if m.cache {
			// Lengths may have been populated by EncodedLen before
			// Prepare (openresponsescompat per-item ceilings). Populate
			// the fused encode cache now so send does not re-encode.
			slot := m.fragments.slots[span.slot]
			if text, ok := slot.inlineText(); ok && len(text) <= 64<<10 && (m.encoded == nil || m.encoded[span.slot] == nil) {
				if _, err := m.cacheInlineSlot(ctx, span.slot, text); err != nil {
					return 0, err
				}
			}
		}
		length -= int64(span.end - span.start)
		if n > math.MaxInt64-length {
			return 0, io.ErrShortBuffer
		}
		length += n
	}
	return length, nil
}

// cacheInlineSlot encodes an inline slot's text once into the fused
// measure/encode cache and returns its encoded length, so Prepare's
// send writes the cached bytes instead of encoding again.
func (m *LengthMeasure) cacheInlineSlot(ctx context.Context, slotIdx int, text string) (int64, error) {
	slot := m.fragments.slots[slotIdx]
	dst, err := slot.appendEncodedInline(ctx, make([]byte, 0, len(text)+64), text, m.fragments.escapeHTML)
	if err != nil {
		return 0, err
	}
	if m.encoded == nil {
		m.encoded = make([][]byte, len(m.fragments.slots))
	}
	m.encoded[slotIdx] = dst
	return int64(len(dst)), nil
}

// Capture adds no new payload owner: it is for consumers with an existing
// fixed snapshot size limit. An oversized result is never retained.
func (f Fragments) Capture(ctx context.Context, skeleton []byte, limit int) ([]byte, error) {
	out := boundedBuffer{limit: limit}
	write := f.encoder(skeleton)
	if write == nil {
		if len(skeleton) == 0 {
			return nil, nil
		}
		_, err := out.Write(skeleton)
		return out.Bytes(), err
	}
	if err := write(ctx, &out); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

type boundedBuffer struct {
	bytes.Buffer
	limit int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.Len() {
		return 0, io.ErrShortBuffer
	}
	return b.Buffer.Write(p)
}

type countWriter struct {
	io.Writer
	n int64
}

func (w *countWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	w.n += int64(n)
	return n, err
}

func (b *EncodedBody) Len() int64 { return b.length }

func (b *EncodedBody) Close() {
	if b.inline != nil && b.length < smallBody {
		releaseInline(b.inline)
	}
	b.inline = nil
	b.write = nil
}

func releaseInline(b *bytes.Buffer) {
	if b.Cap() <= smallBody {
		clear(b.Bytes())
		b.Reset()
		inlineBuffers.Put(b)
	}
}

// Middleware takes the SDK's final JSON template, including its body options.
// It leaves a large inline-only body alone (the no-spill fallback).
func (f Fragments) Middleware(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
	if req.Body == nil || req.Body == http.NoBody || (!f.Present() && req.ContentLength >= smallBody) {
		return next(req)
	}
	var buf *bytes.Buffer
	if f.Present() {
		// The upload can still read the template after Middleware returns.
		buf = new(bytes.Buffer)
		if req.ContentLength > 0 && req.ContentLength <= int64(math.MaxInt-bytes.MinRead) {
			buf.Grow(int(req.ContentLength) + bytes.MinRead)
		}
	} else {
		buf = acquireInline()
		defer releaseInline(buf)
	}
	_, err := buf.ReadFrom(req.Body)
	if err := errors.Join(err, req.Body.Close()); err != nil {
		return nil, err
	}
	if !f.Present() {
		return (&EncodedBody{inline: buf, length: int64(buf.Len())}).Send(req, next)
	}
	if f.allInline() && int64(len(buf.Bytes()))+int64(f.inlinePayloadLen()) <= maxInlineMiddlewareBody {
		// Every slot payload already lives in memory as a string, so a
		// bounded final body can be encoded exactly once into a presized
		// buffer: no measure pass, no pipe goroutine, no second escape
		// scan. The measured length is simply the buffer length afterwards.
		// Larger bodies fall through to the streaming Prepare path.
		skeleton := buf.Bytes()
		spans := f.replacements(skeleton)
		if len(spans) == 0 {
			return (&EncodedBody{inline: buf, length: int64(buf.Len())}).Send(req, next)
		}
		estimated := int64(len(skeleton))
		for _, span := range spans {
			estimated += f.slots[span.slot].length - int64(span.end-span.start)
		}
		if estimated <= maxInlineMiddlewareBody {
			out := new(bytes.Buffer)
			out.Grow(int(estimated))
			if err := f.encodeReplacements(skeleton, spans)(req.Context(), out); err != nil {
				return nil, err
			}
			body := &EncodedBody{inline: out, length: int64(out.Len())}
			defer body.Close()
			return body.Send(req, next)
		}
	}
	b, err := Prepare(req.Context(), buf.Bytes(), f)
	if err != nil {
		return nil, err
	}
	defer b.Close()
	return b.Send(req, next)
}

// Send isolates the replay factory from the SDK template. A successful response
// owns cleanup of any upload that continues after its headers arrive.
func (b *EncodedBody) Send(req *http.Request, next func(*http.Request) (*http.Response, error)) (resp *http.Response, err error) {
	ctx := req.Context()
	req = req.WithContext(ctx)
	var mu sync.Mutex
	var bodies []io.ReadCloser
	plan := b
	req.ContentLength = b.length
	req.GetBody = func() (io.ReadCloser, error) {
		mu.Lock()
		defer mu.Unlock()
		if plan == nil {
			return nil, io.ErrClosedPipe
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var r io.ReadCloser
		if plan.inline != nil {
			r = &inlineBody{reader: *bytes.NewReader(plan.inline.Bytes())}
		} else {
			r = newPipeBody(ctx, plan.write)
		}
		bodies = append(bodies, r)
		return r, nil
	}
	defer func() {
		mu.Lock()
		plan = nil
		uploads := bodies
		bodies = nil
		mu.Unlock()
		if err != nil || resp == nil || resp.Body == nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
			closeUploads(uploads)
			return
		}
		if b.inline == nil {
			resp.Body = &uploadResponseBody{ReadCloser: resp.Body, uploads: uploads}
			return
		}
		// The send owner can recycle pooled buffers as soon as Send returns.
		if b.inline.Cap() <= smallBody {
			for _, r := range uploads {
				if inline, ok := r.(*inlineBody); ok {
					inline.detach()
				}
			}
		}
	}()
	req.Body, err = req.GetBody()
	if err != nil {
		return nil, err
	}
	return next(req)
}

type uploadResponseBody struct {
	io.ReadCloser
	uploads []io.ReadCloser
}

func (b *uploadResponseBody) Close() error {
	closeUploads(b.uploads)
	return b.ReadCloser.Close()
}

func closeUploads(uploads []io.ReadCloser) {
	for _, r := range uploads {
		_ = r.Close()
	}
}

type inlineBody struct {
	mu     sync.Mutex
	reader bytes.Reader
}

func (b *inlineBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n, err := b.reader.Read(p)
	if b.reader.Len() == 0 {
		b.reader.Reset(nil)
	}
	return n, err
}

func (b *inlineBody) detach() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n := b.reader.Len(); n != 0 {
		p := make([]byte, n)
		_, _ = b.reader.Read(p)
		b.reader.Reset(p)
	}
}

func (b *inlineBody) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reader.Reset(nil)
	return nil
}

type pipeBody struct {
	reader  *io.PipeReader
	ctx     context.Context
	start   sync.Once
	run     func(*errgroup.Group)
	workers errgroup.Group
}

func newPipeBody(ctx context.Context, write func(context.Context, io.Writer) error) *pipeBody {
	r, w := io.Pipe()
	return &pipeBody{reader: r, ctx: ctx, run: func(workers *errgroup.Group) {
		done := make(chan struct{})
		if canceled := ctx.Done(); canceled != nil {
			workers.Go(func() error {
				return safety.Call(safety.BoundaryWorker, "streamjson_cancel_upload", func() error {
					select {
					case <-canceled:
						return r.CloseWithError(ctx.Err())
					case <-done:
						return nil
					}
				})
			})
		}
		workers.Go(func() error {
			return safety.Call(safety.BoundaryWorker, "streamjson_encode_upload", func() error {
				defer func() {
					_ = w.Close()
					close(done)
				}()
				return write(ctx, w)
			})
		})
	}}
}

func (b *pipeBody) Read(p []byte) (int, error) {
	b.start.Do(func() { b.run(&b.workers); b.run = nil })
	n, err := b.reader.Read(p)
	if err == io.ErrClosedPipe && b.ctx.Err() != nil {
		return n, b.ctx.Err()
	}
	// The producer closes the pipe even on panic. Its terminal error, if any,
	// is published by the group rather than by the pipe.
	if err == io.EOF {
		if producerErr := b.workers.Wait(); producerErr != nil {
			return n, producerErr
		}
	}
	return n, err
}

func (b *pipeBody) Close() error {
	b.start.Do(func() { b.run = nil })
	err := b.reader.Close()
	_ = b.workers.Wait()
	return err
}
