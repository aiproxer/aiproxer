package frontendpipe

import (
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/aiproxer/aiproxer/internal/core/largebody"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/decodeqos"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/reqbody"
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
	var hint int64
	var prefix []byte
	if !isRequestCompressed(r) {
		hint = r.ContentLength
		if replay, ok := r.Body.(*nativeProbeReplay); ok && replay.memory != nil && replay.memory.limiter == b.limiter {
			r = r.WithContext(r.Context())
			prefix, r.Body = replay.takeRetained(b)
		}
	}
	return reqbody.ReadAllWith(w, r, maxBytes, func(reader io.Reader) ([]byte, error) {
		return b.readPrefixed(r.Context(), reader, maxBytes, hint, prefix)
	})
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
			n, readErr = readInitialChunk(r, chunk[:])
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

func (b *retainedBody) appendChunk(ctx context.Context, data, chunk []byte, maxBytes, hint int64, last bool) ([]byte, error) {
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
		data, err = b.grow(ctx, data, need, preferred)
		if err != nil {
			return nil, err
		}
	}
	return append(data, chunk...), nil
}

// readInitialChunk lets short unknown-length bodies reach EOF in the existing scratch buffer.
func readInitialChunk(r io.Reader, buf []byte) (int, error) {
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

func (b *retainedBody) grow(ctx context.Context, data []byte, need, preferred int) ([]byte, error) {
	capacity, release, ok, err := b.limiter.TryRetainUpTo(ctx, int64(need), int64(preferred))
	if d := decodeqos.Decide(ok, err); d.Status != 0 {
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

func (b *retainedBody) readCompleted(ctx context.Context, src *largebody.CompletedSource) ([]byte, error) {
	if b.limiter == nil || src == nil {
		return readCompletedSource(src)
	}
	complete := false
	defer func() {
		if !complete {
			_ = src.Close()
		}
	}()
	release, ok, err := b.limiter.TryRetain(ctx, src.Size())
	if d := decodeqos.Decide(ok, err); d.Status != 0 {
		return nil, retainedAdmissionError{d}
	}
	b.release = release
	body, err := readExactCanonical(src)
	complete = err == nil
	return body, err
}

func readExactCanonical(src *largebody.CompletedSource) ([]byte, error) {
	rc, err := src.Open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	const maxInt = int(^uint(0) >> 1)
	if src.Size() < 0 || src.Size() > int64(maxInt) {
		return nil, errors.New("frontendpipe: invalid completed source size")
	}
	body := make([]byte, int(src.Size()))
	if _, err := io.ReadFull(rc, body); err != nil {
		return nil, err
	}
	var extra [1]byte
	if n, err := io.ReadFull(rc, extra[:]); n != 0 || err != io.EOF {
		return nil, errors.New("frontendpipe: completed source did not end at its declared size")
	}
	return body, nil
}
