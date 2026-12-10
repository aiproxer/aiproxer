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
	"sync"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"golang.org/x/sync/errgroup"
)

const smallBody = 64 << 10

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
}

func (f Fragments) Measure() *LengthMeasure {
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
	spans := m.fragments.replacements(skeleton)
	length, err := m.measure(ctx, skeleton, spans)
	if err != nil {
		return nil, err
	}
	if len(spans) == 0 {
		return inlineEncodedBody(skeleton), nil
	}
	return &EncodedBody{write: m.fragments.encodeReplacements(skeleton, spans), length: length}, nil
}

func (m *LengthMeasure) measure(ctx context.Context, skeleton []byte, spans []replacement) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	length, cursor := int64(len(skeleton)), 0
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
			} else {
				w := countWriter{Writer: io.Discard}
				buf := bufio.NewWriterSize(&w, 32<<10)
				if err := slot.encode(ctx, buf, m.fragments.escapeHTML); err != nil {
					return 0, err
				}
				if err := buf.Flush(); err != nil {
					return 0, err
				}
				n = w.n
			}
			if m.lengths == nil {
				m.lengths = make(map[int]int64)
			}
			m.lengths[span.slot] = n
		}
		length -= int64(span.end - span.start)
		if n > math.MaxInt64-length {
			return 0, io.ErrShortBuffer
		}
		length += n
	}
	return length, nil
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
