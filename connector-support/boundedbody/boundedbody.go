// Package boundedbody reads whole upstream response bodies under a hard
// byte cap, so a misbehaving upstream cannot make a connector allocate in
// proportion to the response size it chooses to stream.
package boundedbody

import (
	"errors"
	"io"
	"math"
)

// ErrTooLarge is returned by Read when the body is longer than the limit.
var ErrTooLarge = errors.New("response body exceeds limit")

// errInvalidLimit is returned by Read when limit cannot be honored.
var errInvalidLimit = errors.New("boundedbody: limit must be between 0 and MaxInt64-1")

// Read reads r whole, consuming at most limit+1 bytes. When the body is
// longer than limit bytes, Read returns a nil body and ErrTooLarge: the
// truncated prefix is never handed to callers, so it cannot be decoded or
// echoed by mistake. On a read error the partial body is discarded and the
// read error is returned unwrapped.
func Read(r io.Reader, limit int64) ([]byte, error) {
	if limit < 0 || limit == math.MaxInt64 {
		return nil, errInvalidLimit
	}
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, ErrTooLarge
	}
	return body, nil
}
