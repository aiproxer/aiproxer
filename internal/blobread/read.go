// Package blobread supports synchronous bounded reads of immutable canonical payloads.
package blobread

import (
	"context"
	"errors"
	"io"
	"math"
	"strings"
	"unicode/utf8"
	"unsafe"

	"github.com/aiproxer/aiproxer/internal/jsonshape"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

var ErrLimit = errors.New("content blob exceeds read budget")

// Read returns owned bytes only if the entire blob fits and can be read.
func Read(blob *aipapi.ContentBlob, limit int) ([]byte, error) {
	size := blob.Len()
	if size > int64(limit) {
		return nil, ErrLimit
	}
	r, err := blob.Open()
	if err != nil {
		return nil, err
	}
	data := make([]byte, int(size))
	readErr := readExact(r, data)
	if closeErr := r.Close(); readErr != nil || closeErr != nil {
		return nil, aipapi.ErrContentBlobRead
	}
	return data, nil
}

// ReadText returns an owned string only when the entire blob fits.
func ReadText(blob *aipapi.ContentBlob, limit int) (string, error) {
	if blob.Len() > int64(limit) {
		return "", ErrLimit
	}
	var text strings.Builder
	text.Grow(int(blob.Len()))
	if err := Walk(blob, func(p []byte) error { _, err := text.Write(p); return err }); err != nil {
		return "", err
	}
	return text.String(), nil
}

// WithText uses a borrowed read-only view when the source provides one.
// For ordinary readers it falls back to one owned string within limit.
// Bytes and text alias the same read-only storage for the duration of visit.
func WithText(blob *aipapi.ContentBlob, limit int, visit func(string, []byte) error) (err error) {
	readOnly := func(text string) error {
		return visit(text, unsafe.Slice(unsafe.StringData(text), len(text)))
	}
	if blob.Len() > int64(limit) {
		return ErrLimit
	}
	r, err := blob.Open()
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := r.Close(); err == nil {
			err = closeErr
		}
	}()
	if view, ok := r.(interface {
		WithReadOnlyText(func(string) error) (bool, error)
	}); ok {
		borrowed, err := view.WithReadOnlyText(func(text string) error {
			if int64(len(text)) != blob.Len() {
				return aipapi.ErrContentBlobRead
			}
			return readOnly(text)
		})
		if borrowed || err != nil {
			return err
		}
	}
	var text strings.Builder
	text.Grow(int(blob.Len()))
	if err := walkReader(r, blob.Len(), func(p []byte) error { _, err := text.Write(p); return err }); err != nil {
		return err
	}
	return readOnly(text.String())
}

// Walk reads an entire blob with a reusable buffer and verifies its length.
func Walk(blob *aipapi.ContentBlob, visit func([]byte) error) (err error) {
	r, err := blob.Open()
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := r.Close(); err == nil {
			err = closeErr
		}
	}()
	return walkReader(r, blob.Len(), visit)
}

// WalkText preserves complete UTF-8 runes across chunk boundaries, without
// changing the original bytes (including malformed UTF-8).
func WalkText(blob *aipapi.ContentBlob, visit func(string)) error {
	return WalkTextBytes(blob, func(chunk []byte) { visit(string(chunk)) })
}

// WalkTextBytes preserves the same rune boundaries as WalkText, with borrowed
// read-only chunks that are valid only during visit. It still verifies the full extent.
func WalkTextBytes(blob *aipapi.ContentBlob, visit func([]byte)) error {
	var pending []byte
	if err := Walk(blob, func(p []byte) error {
		chunk := p
		if len(pending) > 0 {
			pending = append(pending, p...)
			chunk = pending
		}
		end := len(chunk)
		for i := len(chunk) - 1; i >= max(0, len(chunk)-utf8.UTFMax+1); i-- {
			if utf8.RuneStart(chunk[i]) {
				if !utf8.FullRune(chunk[i:]) {
					end = i
				}
				break
			}
		}
		visit(chunk[:end])
		pending = append(pending[:0], chunk[end:]...)
		return nil
	}); err != nil {
		return err
	}
	if len(pending) > 0 {
		visit(pending)
	}
	return nil
}

func walkReader(r io.Reader, size int64, visit func([]byte) error) error {
	var buf [32 << 10]byte
	for remaining := size; remaining > 0; {
		n, readErr := ReadFull(r, buf[:min(int64(len(buf)), remaining)])
		if readErr != nil {
			return aipapi.ErrContentBlobRead
		}
		if err := visit(buf[:n]); err != nil {
			return err
		}
		remaining -= int64(n)
	}
	if n, err := ReadFull(r, buf[:1]); n != 0 || err != io.EOF {
		return aipapi.ErrContentBlobRead
	}
	return nil
}

type (
	JSONEvent     = jsonshape.Event
	JSONEventType = jsonshape.EventType
)

const (
	JSONKey         = jsonshape.EventKey
	JSONString      = jsonshape.EventString
	JSONNull        = jsonshape.EventNull
	JSONObjectStart = jsonshape.EventObjectStart
	JSONObjectEnd   = jsonshape.EventObjectEnd
	JSONArrayStart  = jsonshape.EventArrayStart
	JSONArrayEnd    = jsonshape.EventArrayEnd
)

// ScanJSON visits lexical JSON events without retaining string values. The
// optional string writer receives decoded bytes and resets at each value.
func ScanJSON(ctx context.Context, blob *aipapi.ContentBlob, event func(JSONEvent) error, startString func() io.Writer) error {
	opts := []jsonshape.Option{}
	if event != nil {
		opts = append(opts, jsonshape.WithEventHandler(jsonshape.EventHandlerFunc(event)))
	}
	if startString != nil {
		opts = append(opts, jsonshape.WithStringWriterResolver(func(jsonshape.StringContext) (io.Writer, error) { return startString(), nil }))
	}
	scanner := jsonshape.NewScanner(ctx, jsonshape.Limits{
		MaxBytes: max(blob.Len(), 1), MaxDepth: 10000, MaxTokens: math.MaxInt,
		MaxArrayElems: math.MaxInt, MaxObjectKeys: math.MaxInt,
		MaxKeyBytes: 16 << 10, MaxNumberBytes: math.MaxInt, MaxStringBytes: math.MaxInt,
	}, opts...)
	if err := Walk(blob, scanner.Feed); err != nil {
		return err
	}
	_, err := scanner.Finish()
	return err
}

// ReadFull fills p like io.ReadFull but preserves non-EOF errors on a full read.
func ReadFull(r io.Reader, p []byte) (int, error) {
	n := 0
	emptyReads := 0
	for n < len(p) {
		size, err := r.Read(p[n:])
		if size < 0 || size > len(p)-n {
			return n, aipapi.ErrContentBlobRead
		}
		n += size
		if err != nil {
			if err == io.EOF {
				switch {
				case n == len(p):
					return n, nil
				case n > 0:
					return n, io.ErrUnexpectedEOF
				}
			}
			return n, err
		}
		if size > 0 {
			emptyReads = 0
		} else {
			emptyReads++
			if emptyReads == 100 {
				return n, io.ErrNoProgress
			}
		}
	}
	return n, nil
}

func readExact(r io.Reader, data []byte) error {
	var extra [1]byte
	emptyReads := 0
	for {
		p := data[:min(32<<10, len(data))]
		if len(data) == 0 {
			p = extra[:]
		}
		n, err := r.Read(p)
		if n < 0 || n > min(len(p), len(data)) {
			return aipapi.ErrContentBlobRead
		}
		data = data[n:]
		if err == io.EOF && len(data) == 0 {
			return nil
		}
		if err != nil {
			return err
		}
		if n > 0 {
			emptyReads = 0
		} else {
			emptyReads++
			if emptyReads == 100 {
				return io.ErrNoProgress
			}
		}
	}
}
