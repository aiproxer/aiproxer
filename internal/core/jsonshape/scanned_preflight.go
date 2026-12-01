package jsonshape

import (
	"context"
	"unicode/utf8"
)

// ScanPreflight validates a buffered HTTP body with Scanner. Checking the known
// byte size and UTF-8 first preserves the frontend's whole-body error precedence.
func ScanPreflight(ctx context.Context, data []byte, limits Limits) (Result, error) {
	s := NewScanner(ctx, limits)
	s.preflight = true
	return scanPreflight(s, data, 32<<10, true)
}

func scanPreflight(s *Scanner, data []byte, chunkSize int, alignUTF8 bool) (Result, error) {
	result := Result{Bytes: len(data)}
	if err := s.ctx.Err(); err != nil {
		return result, canceledError(err)
	}
	if int64(len(data)) > s.limits.MaxBytes {
		return result, &Error{Kind: KindTooLarge, Limit: int(s.limits.MaxBytes), Value: len(data)}
	}
	if !utf8.Valid(data) {
		return result, &Error{Kind: KindInvalidUTF8, Msg: "invalid UTF-8"}
	}
	var err error
	for len(data) > 0 {
		n := min(len(data), chunkSize)
		if alignUTF8 {
			for n < len(data) && !utf8.RuneStart(data[n]) {
				n++
			}
		}
		if err = s.Feed(data[:n]); err != nil {
			break
		}
		data = data[n:]
	}
	if err == nil {
		_, err = s.Finish()
	}
	result.Tokens = s.tokens
	result.MaxDepth = s.maxDepth
	return result, err
}
