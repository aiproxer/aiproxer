package frontendpipe

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"sync"

	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/core/jsonshape"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/decodeqos"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/reqbody"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type retainedBody struct {
	limiter *decodeqos.Limiter
	release func()
}

func (b *retainedBody) close() {
	if b.release != nil {
		b.release()
		b.release = nil
	}
}

type retainedAdmissionError struct{ decision decodeqos.Decision }

func (e retainedAdmissionError) Error() string { return e.decision.Message }

const retainedBodyChunk = 4096

func (b *retainedBody) readRequest(w http.ResponseWriter, r *http.Request, maxBytes int64) ([]byte, error) {
	if b.limiter == nil {
		return reqbody.ReadAll(w, r, maxBytes)
	}
	prefix, r, hint := b.takeRequestPrefix(r)
	return reqbody.ReadAllWith(w, r, maxBytes, func(reader io.Reader) ([]byte, error) {
		return b.readPrefixed(r.Context(), reader, maxBytes, hint, prefix)
	})
}

func (b *retainedBody) takeRequestPrefix(r *http.Request) ([]byte, *http.Request, int64) {
	if isRequestCompressed(r) {
		return nil, r, 0
	}
	var prefix []byte
	if replay, ok := r.Body.(*nativeProbeReplay); ok && b.limiter != nil && replay.memory != nil && replay.memory.limiter == b.limiter {
		r = r.WithContext(r.Context())
		prefix, r.Body = replay.takeRetained(b)
	}
	return prefix, r, r.ContentLength
}

func (b *retainedBody) read(ctx context.Context, r io.Reader, maxBytes, hint int64) ([]byte, error) {
	if b.limiter == nil {
		return io.ReadAll(r)
	}
	return b.readPrefixed(ctx, r, maxBytes, hint, nil)
}

func retainedByteLimit(maxBytes int64) int {
	const maxInt = int(^uint(0) >> 1)
	return int(min(maxBytes, int64(maxInt)))
}

func (b *retainedBody) readPrefixed(ctx context.Context, r io.Reader, maxBytes, hint int64, data []byte) (body []byte, err error) {
	defer func() {
		if body == nil {
			b.close()
		}
	}()
	limit := retainedByteLimit(maxBytes)
	if len(data) > limit {
		return nil, &http.MaxBytesError{Limit: maxBytes}
	}
	var chunk [retainedBodyChunk]byte
	fillInitial := hint <= 0 && b.limiter.ByteLimit()-int64(limit) < int64(len(chunk))
	for {
		var n int
		var readErr error
		if len(data) == 0 && fillInitial {
			n, readErr = fillBodyChunk(r, chunk[:])
		} else {
			n, readErr = r.Read(chunk[:])
		}
		if readErr != nil && readErr != io.EOF {
			return nil, readErr
		}
		data, err = b.appendChunk(ctx, data, chunk[:n], maxBytes, hint, readErr == io.EOF)
		if err != nil {
			return nil, err
		}
		if readErr == io.EOF {
			return data, nil
		}
	}
}

func (b *retainedBody) appendChunk(ctx context.Context, data, chunk []byte, maxBytes, hint int64, last bool, history ...*historyCapture) ([]byte, error) {
	limit := retainedByteLimit(maxBytes)
	if len(chunk) > limit-len(data) {
		return nil, &http.MaxBytesError{Limit: maxBytes}
	}
	want := len(data) + len(chunk)
	if b.limiter != nil && want > cap(data) {
		need := want
		capacity := cap(data)
		if capacity == 0 {
			need = max(need, int(min(max(hint, 0), int64(limit))))
		}
		preferred := max(need, capacity+min(capacity, limit-capacity))
		if hint <= 0 && !last {
			byteBudget := b.limiter.ByteLimit()
			maxCapacity := int(min(int64(limit), byteBudget))
			growthHeadroom := byteBudget - int64(maxCapacity)
			if int64(need) <= growthHeadroom {
				preferred = int(min(int64(preferred), growthHeadroom))
			} else {
				// Further growth could fail even on an idle limiter once the old
				// buffer exceeds the headroom needed for a full-size replacement.
				preferred = max(need, maxCapacity)
			}
		}
		var err error
		data, err = b.grow(ctx, data, need, preferred, true, history...)
		if err != nil {
			return nil, err
		}
	}
	return append(data, chunk...), nil
}

// fillBodyChunk preserves a reader's error even when its final read fills buf.
func fillBodyChunk(r io.Reader, buf []byte) (int, error) {
	var n int
	for n < len(buf) {
		count, err := r.Read(buf[n:])
		n += count
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

func (b *retainedBody) grow(ctx context.Context, data []byte, need, preferred int, countReject bool, history ...*historyCapture) ([]byte, error) {
	capacity, release, ok, err := b.limiter.TryRetainUpTo(ctx, int64(need), int64(preferred))
	if len(history) == 1 && history[0] != nil && history[0].supported && err == nil {
		h := history[0]
		if !ok {
			h.fallback = prefixreuse.DecodeBudget
			h.close()
			capacity, release, ok, err = b.limiter.TryRetainUpTo(ctx, int64(need), int64(preferred))
		} else if extra := int64(preferred) - capacity; extra > 0 && h.retainedBytes() >= extra {
			h.fallback = prefixreuse.DecodeBudget
			h.close()
			// The mandatory capacity is already won. Only the optional increment
			// may race other requests after releasing history metadata.
			if upgrade, fits, _ := b.limiter.TryRetain(ctx, extra); fits {
				mandatory := release
				release = func() { upgrade(); mandatory() }
				capacity += extra
			}
		}
	}
	if d := decodeqos.Decide(ok, err); d.Status != 0 {
		if countReject && !ok && err == nil {
			b.limiter.RecordSaturatedReject()
		}
		return nil, retainedAdmissionError{d}
	}
	old := b.release
	b.release = release
	if old != nil {
		defer old()
	}
	next := make([]byte, len(data), int(capacity))
	copy(next, data)
	return next, nil
}

func (b *retainedBody) reserve(ctx context.Context, size int64) (func(), error) {
	if b.limiter == nil {
		return func() {}, nil
	}
	release, ok, err := b.limiter.TryRetain(ctx, size)
	if d := decodeqos.Decide(ok, err); d.Status != 0 {
		if !ok && err == nil {
			b.limiter.RecordSaturatedReject()
		}
		return nil, retainedAdmissionError{d}
	}
	return release, nil
}

// Fixed reasons for owned-stream disposal diagnostics. The operator-visible
// signal carries one of these plus a bounded category, never raw error or
// panic material.
const (
	streamCleanupFailedReason = "stream_cleanup_failed"
	streamCleanupPanicReason  = "stream_cleanup_panic"
)

// streamCleanupErrorCategory maps a disposal failure to a bounded safe
// category token. It inspects only error identity (cancellation, filesystem
// kinds), never the error string, which may embed a filesystem path or
// request-derived material.
func streamCleanupErrorCategory(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) {
		return "context_canceled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "context_deadline"
	}
	if _, ok := errors.AsType[*os.PathError](err); ok {
		return "path_error"
	}
	if _, ok := errors.AsType[*os.LinkError](err); ok {
		return "path_error"
	}
	if _, ok := errors.AsType[*os.SyscallError](err); ok {
		return "filesystem_error"
	}
	return "stream_close_error"
}

// streamCleanupPanicKind maps a recovered disposal panic to a bounded safe
// category token. Error values reuse the error taxonomy above; non-error
// values collapse to one fixed token. The raw recovered value is never
// rendered: it may carry request material.
func streamCleanupPanicKind(recovered any) string {
	if err, ok := recovered.(error); ok && err != nil {
		if kind := streamCleanupErrorCategory(err); kind != "" {
			return kind
		}
	}
	return "disposal_panic"
}

func (c Config) logStreamCleanup(ctx context.Context, msg string, err error) {
	if err == nil {
		return
	}
	logger := c.Logger()
	attrs := append(diag.Attrs(ctx, diag.AttrOpts{}),
		slog.String("reason", streamCleanupFailedReason),
		slog.String("cleanup_error_kind", streamCleanupErrorCategory(err)),
	)
	logger.LogAttrs(ctx, slog.LevelError, msg, attrs...)
}

// logStreamCleanupPanic reports a contained disposal panic through the same
// sanitized path: fixed reason plus bounded kind, never the raw recovered
// value. A contained panic stays visible as diagnostics instead of crashing
// the process and is never silently dropped.
func (c Config) logStreamCleanupPanic(ctx context.Context, msg string, recovered any) {
	logger := c.Logger()
	attrs := append(diag.Attrs(ctx, diag.AttrOpts{}),
		slog.String("reason", streamCleanupPanicReason),
		slog.String("cleanup_error_kind", streamCleanupPanicKind(recovered)),
	)
	logger.LogAttrs(ctx, slog.LevelError, msg, attrs...)
}

// disposeOwnedStream disposes one owned stream with panic containment. A
// panicking Close is reported through the sanitized panic path and never
// propagates, so the caller's original execution error (or abandonment flow)
// always proceeds. A non-panicking Close failure is reported through the
// sanitized failure path; the caller still returns its own original error.
func (c Config) disposeOwnedStream(ctx context.Context, failMsg, panicMsg string, closeFn func() error) {
	reported := func() (closeErr error) {
		defer func() {
			if r := recover(); r != nil {
				_ = safety.Call(safety.BoundaryStream, "stream_cleanup_diagnostics", func() error {
					c.logStreamCleanupPanic(ctx, panicMsg, r)
					return nil
				})
			}
		}()
		return closeFn()
	}()
	if reported != nil {
		_ = safety.Call(safety.BoundaryStream, "stream_cleanup_diagnostics", func() error {
			c.logStreamCleanup(ctx, failMsg, reported)
			return nil
		})
	}
}

// discardCanonicalStream disposes an abandoned canonical stream without touching
// the response writer. Cleanup failure is reported with fixed safe diagnostics.
func (c Config) discardCanonicalStream(ctx context.Context, es aipapi.EventStream) {
	if es == nil {
		return
	}
	c.disposeOwnedStream(ctx,
		"holdalive abandoned canonical stream close failed",
		"holdalive abandoned canonical stream close panicked",
		es.Close)
}

// closeErrorBearingCanonical disposes a canonical stream that accompanies an
// error the caller cannot consume. Cleanup failure is reported with fixed safe
// diagnostics; the caller always sees the original error.
func (c Config) closeErrorBearingCanonical(ctx context.Context, es aipapi.EventStream) {
	if es == nil {
		return
	}
	c.disposeOwnedStream(ctx,
		"error-bearing canonical stream close failed",
		"error-bearing canonical stream close panicked",
		es.Close)
}

// WithCanonicalSpillLedger supplies spill storage when exercising the pipeline without a host.
func WithCanonicalSpillLedger(ctx context.Context, ledger *spill.Ledger) context.Context {
	return httpcontract.WithCanonicalSpillLedger(ctx, ledger)
}

// canonicalCapture records immutable blocks and a short tail. The first
// block may be a whole native probe prefix; subsequent blocks are fixed-size
// except for a final EOF continuation. A refused write leaves the tail intact.
type canonicalCapture struct {
	blockSize      int64
	blocks         []*spill.Extent
	tail           []byte
	size           int64
	inlineFallback bool
	keepVerbatim   bool
	scanErr        error
	candidates     []fragmentSpan
	modelSpan      jsonshape.Span
	modelScanned   bool
	carrierValid   bool
	history        *historyCapture
}

func captureCanonical(ctx context.Context, w http.ResponseWriter, r *http.Request, maxBytes int64, session *spill.Session, fields SpillFields, retained *retainedBody, history ...*historyCapture) (*canonicalCapture, error) {
	threshold := session.ThresholdBytes()
	// Avoid allocating an extent per tiny fragment when the configured
	// eligibility threshold is smaller than a read chunk.
	c := &canonicalCapture{blockSize: max(threshold, retainedBodyChunk)}
	if len(history) == 1 {
		c.history = history[0]
	}
	shortTailLimit := c.blockSize - retainedBodyChunk
	scan := jsonshape.NewPreflightScanner(ctx, jsonshape.Limits{MaxBytes: maxBytes}, jsonshape.WithFoldedTopLevelKey("tools"), jsonshape.WithEventHandler(jsonshape.EventHandlerFunc(func(ev jsonshape.Event) error {
		c.history.onEvent(ctx, ev)
		if ev.TopLevel && ev.Key == modelMember {
			switch ev.Type {
			case jsonshape.EventString, jsonshape.EventNumber, jsonshape.EventTrue, jsonshape.EventFalse, jsonshape.EventNull, jsonshape.EventObjectEnd, jsonshape.EventArrayEnd:
				c.modelSpan = ev.Span
			}
		}
		kind := fields.selectFragment(ev)
		if (kind == SpillString || kind == SpillDiscardableString || kind == SpillJoinedString) && ev.Type != jsonshape.EventString {
			return nil
		}
		switch {
		case kind == fragmentKeepVerbatim:
			c.keepVerbatim = true
		case kind == SpillJoinedString && ev.Length > 128, kind != fragmentNone && ev.Length >= threshold:
			c.candidates = append(c.candidates, fragmentSpan{Span: ev.Span, kind: kind})
		}
		return nil
	})))
	var hint int64
	c.tail, r, hint = retained.takeRequestPrefix(r)
	c.size = int64(len(c.tail))
	err := reqbody.WithReader(w, r, max(0, maxBytes-c.size), func(reader io.Reader) error {
		if c.size > maxBytes {
			return &http.MaxBytesError{Limit: maxBytes}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(c.tail) != 0 {
			c.scanErr = scan.Feed(c.tail)
			if int64(len(c.tail)) >= c.blockSize {
				stored, err := c.storeBlock(session, retained, len(c.tail), nil)
				if err != nil {
					return err
				}
				c.inlineFallback = !stored
			}
		}
		var buf [retainedBodyChunk]byte
		fillInitial := retained.limiter != nil && hint <= 0 && retained.limiter.ByteLimit()-maxBytes < int64(len(buf))
		canGrowToThreshold := retained.limiter == nil || retained.limiter.ByteLimit()-c.blockSize >= shortTailLimit
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			var n int
			var err error
			prefix := c.size - int64(len(c.tail))
			tailHint := max(0, hint-prefix)
			// An unknown first block may end inline. Keep full capacity available
			// when growing from a short tail would not fit beside its live backing.
			shortTail := tailHint >= c.blockSize || tailHint == 0 && (prefix > 0 || canGrowToThreshold)
			window := buf[:]
			fill := c.size == 0 && fillInitial || len(c.tail) == 0 && prefix > 0 && tailHint == 0
			if !c.inlineFallback {
				remaining := c.blockSize - int64(len(c.tail))
				if remaining <= int64(len(buf)) {
					window = window[:remaining]
					// Close the block in scratch, but don't defer admission through
					// EOF if a contended inline read still needs more backing.
					fill = shortTail || int64(cap(c.tail)) >= c.blockSize
				} else {
					window = window[:min(int64(len(window)), remaining-int64(len(buf)))]
				}
			}
			if fill {
				n, err = fillBodyChunk(reader, window)
			} else {
				n, err = reader.Read(window)
			}
			if err != nil && err != io.EOF {
				return err
			}
			if n != 0 {
				chunk := buf[:n]
				if err := c.append(ctx, session, retained, maxBytes-prefix, tailHint, chunk, shortTail, err == io.EOF); err != nil {
					return err
				}
				if c.scanErr == nil {
					c.scanErr = scan.Feed(chunk)
				}
			}
			if err == io.EOF {
				return nil
			}
		}
	})
	if err != nil {
		c.tail = nil
		retained.close()
		return nil, err
	}
	c.shrinkStaging(ctx, retained)
	if c.scanErr == nil {
		_, c.scanErr = scan.Finish()
	}
	c.modelScanned = c.scanErr == nil
	c.carrierValid = c.modelScanned && scan.TopLevelKeyUnambiguous()
	if c.history != nil {
		c.history.complete = c.scanErr == nil
	}
	return c, nil
}

// captureBytes captures a complete in-memory transport frame through the same
// canonical scanner and spill staging used for HTTP request bodies.
func captureBytes(ctx context.Context, body []byte, maxBytes int64, session *spill.Session, fields SpillFields, retained *retainedBody) (*canonicalCapture, error) {
	r := &http.Request{
		Method:        http.MethodPost,
		Header:        make(http.Header),
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
	}
	return captureCanonical(ctx, captureResponseWriter{}, r, maxBytes, session, fields, retained)
}

type captureResponseWriter struct{}

func (captureResponseWriter) Header() http.Header         { return make(http.Header) }
func (captureResponseWriter) Write(p []byte) (int, error) { return len(p), nil }
func (captureResponseWriter) WriteHeader(int)             {}

// CanonicalSpillDecode holds one bounded spill session while a non-HTTP
// transport decodes and executes a canonical create. Open returns an inline
// decoder when the context carries no spill ledger, preserving the caller's
// existing decode behaviour.
type CanonicalSpillDecode struct {
	body     []byte
	session  *spill.Session
	capture  *canonicalCapture
	retained *retainedBody
}

// OpenCanonicalSpillDecode starts a spill-backed decode for a complete in-memory
// request body. Callers must call Close after execution has finished.
func OpenCanonicalSpillDecode(ctx context.Context, body []byte, maxBytes int64, fields SpillFields, logger *slog.Logger) (*CanonicalSpillDecode, error) {
	ledger := httpcontract.CanonicalSpillLedger(ctx)
	if ledger == nil {
		return &CanonicalSpillDecode{body: body}, nil
	}
	session := spill.NewSession(ledger, logger)
	retained := &retainedBody{}
	capture, err := captureBytes(ctx, body, maxBytes, session, fields, retained)
	if err != nil {
		session.Close()
		return nil, err
	}
	return &CanonicalSpillDecode{body: body, session: session, capture: capture, retained: retained}, nil
}

// Decode runs the shared canonical decode over the captured body. A capture
// that could not be cleaned into fragments replays the exact body so the codec
// still owns its original error.
func (s *CanonicalSpillDecode) Decode(ctx context.Context, decode func([]byte) (*Decoded, error)) (*Decoded, error) {
	if s == nil {
		return nil, errors.New("frontendpipe: nil canonical spill decode")
	}
	if s.session == nil || s.capture == nil || s.capture.scanErr != nil {
		return decode(s.body)
	}
	decoded, _, err := decodeCaptured(ctx, s.session, s.capture, s.retained, true, true, decode)
	return decoded, err
}

// Close releases the spill session and retained staging after execution.
func (s *CanonicalSpillDecode) Close() error {
	if s == nil {
		return nil
	}
	if s.retained != nil {
		s.retained.close()
	}
	if s.session != nil {
		s.session.Close()
	}
	return nil
}

// requestModel reports the top-level model member the capture scan recorded. It
// reads only the recorded extent, so a spilled body is never read back in full
// for route selection. The caller runs it before a compact rewrite can move the
// members it was recorded against.
func (c *canonicalCapture) requestModel(ctx context.Context) bodyModel {
	raw, known := c.scannedModelRaw(ctx)
	if !known {
		return bodyModel{}
	}
	if raw == nil {
		return bodyModel{ok: true}
	}
	return modelFromRawValue(raw)
}

// scannedModelRaw materializes the raw value bytes of the top-level model
// member the completed capture scan recorded against the original body. The
// second result reports scan evidence, not presence: a nil slice with true
// means the member is absent, while false means the scan supplied no usable
// evidence and callers must fall back to reading the body. The bytes borrow
// capture storage and stay valid for the synchronous decode that consumes
// them, mirroring requestModel's lifetime.
func (c *canonicalCapture) scannedModelRaw(ctx context.Context) ([]byte, bool) {
	if !c.modelScanned || c.scanErr != nil {
		return nil, false
	}
	if c.modelSpan.Length <= 0 {
		return nil, true
	}
	if c.modelSpan.Offset < 0 || c.modelSpan.Offset+c.modelSpan.Length > c.size {
		return nil, false
	}
	tailOffset := c.size - int64(len(c.tail))
	if c.modelSpan.Offset >= tailOffset {
		start := c.modelSpan.Offset - tailOffset
		return c.tail[start : start+c.modelSpan.Length], true
	}
	if c.modelSpan.Length > retainedBodyChunk {
		return nil, false
	}
	buf := make([]byte, int(c.modelSpan.Length))
	if _, err := io.ReadFull(c.section(ctx, c.modelSpan.Offset, c.modelSpan.Length), buf); err != nil {
		return nil, false
	}
	return buf, true
}

func (c *canonicalCapture) append(ctx context.Context, session *spill.Session, retained *retainedBody, limit, hint int64, chunk []byte, shortTail, last bool) error {
	c.size += int64(len(chunk))
	size := len(c.tail) + len(chunk)
	shortTailLimit := c.blockSize - retainedBodyChunk
	// At EOF the closing window may be partial; spill from both inputs
	// before trying to grow the retained backing beside its live copy.
	closingTail := last && shortTail && len(c.blocks) != 0 && int64(len(c.tail)) == shortTailLimit
	if !c.inlineFallback && (int64(size) == c.blockSize || closingTail) {
		if stored, err := c.storeBlock(session, retained, size, chunk); err != nil || stored {
			return err
		}
		c.inlineFallback = int64(size) == c.blockSize
	}
	knownBlock := shortTail && hint >= c.blockSize
	if !c.inlineFallback {
		limit = min(limit, c.blockSize)
		if shortTail {
			hint = 0
			if !last {
				limit = min(limit, shortTailLimit)
			}
		}
		if len(c.tail) == 0 && cap(c.tail) > 0 && (last || hint > 0 && hint != int64(cap(c.tail))) {
			c.tail = nil
			retained.close()
		}
	}
	if knownBlock && !c.inlineFallback && !last && retained.limiter != nil && len(c.tail) == 0 && cap(c.tail) == 0 {
		// Known remaining input covers a full block, but the short-tail path
		// above zeroes the hint, so appendChunk would double the first
		// staging buffer 4 KiB at a time through the block (#2554). Grow it
		// straight to the short-tail limit instead: the limit is only a soft
		// preference (TryRetainUpTo mandates just this chunk), and the buffer
		// is then reused for every subsequent spill block.
		grown, err := retained.grow(ctx, c.tail, len(chunk), int(shortTailLimit), true, c.history)
		if err != nil {
			return err
		}
		c.tail = grown
	}
	tail, err := retained.appendChunk(ctx, c.tail, chunk, limit, hint, last, c.history)
	c.tail = tail
	return err
}

func (c *canonicalCapture) storeBlock(session *spill.Session, retained *retainedBody, size int, chunk []byte) (bool, error) {
	var src io.Reader = bytes.NewReader(c.tail)
	if len(chunk) != 0 {
		src = io.MultiReader(src, bytes.NewReader(chunk))
	}
	block, err := session.StoreCapture(src, int64(size))
	if err != nil || block == nil {
		return false, err
	}
	c.blocks = append(c.blocks, block)
	if int64(cap(c.tail)) <= c.blockSize {
		// Keep the block-sized staging buffer and its live-capacity charge for
		// the next block instead of regrowing the tail from scratch. Handoff
		// shrinks the charge to the live tail.
		c.tail = c.tail[:0]
	} else {
		// A probe prefix or an over-sized first growth is not the block-sized
		// staging buffer this capture reuses; let it go.
		c.tail = nil
		retained.close()
	}
	return true, nil
}

// shrinkStaging releases excess staging capacity when both backings fit.
func (c *canonicalCapture) shrinkStaging(ctx context.Context, retained *retainedBody) {
	if retained.limiter == nil || c.inlineFallback || len(c.blocks) == 0 {
		return
	}
	if len(c.tail) == 0 {
		c.tail = nil
		retained.close()
		return
	}
	if len(c.tail) == cap(c.tail) {
		return
	}
	// Optional shrink: a saturated grow here skips the shrink and keeps the
	// larger staging charge; it is not a request reject, so it is uncounted.
	small, err := retained.grow(ctx, c.tail, len(c.tail), len(c.tail), false)
	if err == nil {
		c.tail = small
	}
}

func (c *canonicalCapture) section(ctx context.Context, off, size int64) io.Reader {
	return io.NewSectionReader(captureReaderAt{ctx: ctx, c: c}, off, size)
}

type captureReaderAt struct {
	ctx context.Context
	c   *canonicalCapture
}

func (r captureReaderAt) ReadAt(buf []byte, off int64) (int, error) {
	var total int
	for len(buf) != 0 {
		if err := r.ctx.Err(); err != nil {
			return total, err
		}
		blocks := r.c.blocks
		var index int64
		local := off
		if len(blocks) > 0 && local >= blocks[0].Len() {
			local -= blocks[0].Len()
			index = 1 + min(local/r.c.blockSize, int64(len(blocks)-1))
			local -= (index - 1) * r.c.blockSize
		}
		if index == int64(len(blocks)) {
			if local >= int64(len(r.c.tail)) {
				return total, io.EOF
			}
			n := copy(buf, r.c.tail[local:])
			total += n
			if n < len(buf) {
				return total, io.EOF
			}
			break
		}
		block := blocks[index]
		if local >= block.Len() {
			return total, io.EOF
		}
		n := int(min(int64(len(buf)), block.Len()-local))
		if err := readBlock(block, local, buf[:n]); err != nil {
			return total, err
		}
		total += n
		off += int64(n)
		buf = buf[n:]
	}
	return total, nil
}

func readBlock(src *spill.Extent, skip int64, dst []byte) (err error) {
	r, err := src.Open()
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, r.Close()) }()
	if skip != 0 {
		if _, err := io.CopyN(io.Discard, r, skip); err != nil {
			return err
		}
	}
	if _, err := io.ReadFull(r, dst); err != nil {
		return errors.Join(spill.ErrSpillRead, err)
	}
	return nil
}

// captureHistoryReaderAt serves one synchronous history operation from the
// encrypted capture. It keeps at most one extent reader open and reuses its
// per-reader record cache across 4 KiB section reads instead of reopening and
// decrypting the same extent for every ReadAt call.
type captureHistoryReaderAt struct {
	captureReaderAt

	mu       sync.Mutex
	closed   bool
	index    int64
	reader   io.ReadCloser
	readerAt io.ReaderAt
}

func newCaptureHistoryReaderAt(ctx context.Context, c *canonicalCapture) *captureHistoryReaderAt {
	return &captureHistoryReaderAt{captureReaderAt: captureReaderAt{ctx: ctx, c: c}, index: -1}
}

func (r *captureHistoryReaderAt) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	return r.closeReader()
}

func (r *captureHistoryReaderAt) closeReader() error {
	if r.reader == nil {
		return nil
	}
	err := r.reader.Close()
	r.reader, r.readerAt, r.index = nil, nil, -1
	return err
}

func (r *captureHistoryReaderAt) open(index int64, block *spill.Extent) error {
	if err := r.closeReader(); err != nil {
		return err
	}
	reader, err := block.Open()
	if err != nil {
		return err
	}
	readerAt, ok := reader.(io.ReaderAt)
	if !ok {
		return errors.Join(spill.ErrSpillRead, reader.Close())
	}
	r.index, r.reader, r.readerAt = index, reader, readerAt
	return nil
}

func (r *captureHistoryReaderAt) ReadAt(buf []byte, off int64) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var total int
	for len(buf) != 0 {
		if r.closed {
			return total, spill.ErrSpillClosed
		}
		if err := r.ctx.Err(); err != nil {
			return total, err
		}
		blocks := r.c.blocks
		var index int64
		local := off
		if len(blocks) > 0 && local >= blocks[0].Len() {
			local -= blocks[0].Len()
			index = 1 + min(local/r.c.blockSize, int64(len(blocks)-1))
			local -= (index - 1) * r.c.blockSize
		}
		if index == int64(len(blocks)) {
			if local >= int64(len(r.c.tail)) {
				return total, io.EOF
			}
			n := copy(buf, r.c.tail[local:])
			total += n
			if n < len(buf) {
				return total, io.EOF
			}
			break
		}
		block := blocks[index]
		if local >= block.Len() {
			return total, io.EOF
		}
		if r.index != index || r.reader == nil {
			if err := r.open(index, block); err != nil {
				return total, err
			}
		}
		n := int(min(int64(len(buf)), block.Len()-local))
		read, err := r.readerAt.ReadAt(buf[:n], local)
		total += read
		if err != nil {
			return total, errors.Join(spill.ErrSpillRead, err)
		}
		if read <= 0 {
			return total, spill.ErrSpillRead
		}
		off += int64(read)
		buf = buf[read:]
	}
	return total, nil
}

func (c *canonicalCapture) bytes(ctx context.Context, retained *retainedBody) ([]byte, error) {
	if len(c.blocks) == 0 {
		return c.tail, nil
	}
	if c.size > int64(^uint(0)>>1) {
		return nil, spill.ErrSpillRead
	}
	release, err := retained.reserve(ctx, c.size)
	if err != nil {
		return nil, err
	}
	b := make([]byte, int(c.size))
	if _, err := io.ReadFull(c.section(ctx, 0, c.size), b); err != nil {
		release()
		return nil, err
	}
	c.tail = nil
	retained.close()
	retained.release = release
	return b, nil
}
