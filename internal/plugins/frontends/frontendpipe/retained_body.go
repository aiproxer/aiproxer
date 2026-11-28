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

func (b *retainedBody) readRequest(w http.ResponseWriter, r *http.Request, maxBytes int64) ([]byte, error) {
	if b.limiter == nil {
		return reqbody.ReadAll(w, r, maxBytes)
	}
	var hint int64
	if !isRequestCompressed(r) {
		hint = r.ContentLength
	}
	return reqbody.ReadAllWith(w, r, maxBytes, func(reader io.Reader) ([]byte, error) {
		return b.read(r.Context(), reader, maxBytes, hint)
	})
}

func (b *retainedBody) read(ctx context.Context, r io.Reader, maxBytes, hint int64) (body []byte, err error) {
	if b.limiter == nil {
		return io.ReadAll(r)
	}
	defer func() {
		if body == nil {
			b.close()
		}
	}()
	const maxInt = int(^uint(0) >> 1)
	limit := int(min(maxBytes, int64(maxInt)))
	byteBudget := b.limiter.ByteLimit()
	maxCapacity := int(min(int64(limit), byteBudget))
	growthHeadroom := byteBudget - int64(maxCapacity)
	var chunk [4096]byte
	var data []byte
	for {
		var n int
		var err error
		if len(data) == 0 && hint <= 0 && growthHeadroom < int64(len(chunk)) {
			n, err = readInitialChunk(r, chunk[:])
		} else {
			n, err = r.Read(chunk[:])
		}
		if err != nil && err != io.EOF {
			return nil, err
		}
		if n > limit-len(data) {
			return nil, &http.MaxBytesError{Limit: maxBytes}
		}
		want := len(data) + n
		if want > cap(data) {
			need := want
			capacity := cap(data)
			if capacity == 0 {
				need = max(need, int(min(max(hint, 0), int64(limit))))
			}
			preferred := max(need, capacity+min(capacity, limit-capacity))
			if hint <= 0 && err != io.EOF {
				if int64(need) <= growthHeadroom {
					preferred = int(min(int64(preferred), growthHeadroom))
				} else {
					// Further growth could fail even on an idle limiter once the old
					// buffer exceeds the headroom needed for a full-size replacement.
					preferred = max(need, maxCapacity)
				}
			}
			var growErr error
			data, growErr = b.grow(ctx, data, need, preferred)
			if growErr != nil {
				return nil, growErr
			}
		}
		copy(data[len(data):want], chunk[:n])
		data = data[:want]
		if err == io.EOF {
			return data, nil
		}
	}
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
