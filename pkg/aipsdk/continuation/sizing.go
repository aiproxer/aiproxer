package continuation

import (
	"math"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

type jsonByteCount uint64

func (n *jsonByteCount) Write(p []byte) (int, error) {
	*n += jsonByteCount(len(p))
	return len(p), nil
}

// Count the default JSON encoding without the returned buffer copy of Marshal.
// Encode adds one newline, which is not part of the serialized size.
func jsonSize(v any) int64 {
	var n jsonByteCount
	if err := jsoncodec.NewEncoder(&n).Encode(v); err != nil || n > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(n) - 1
}

func addSize(a, b int64) int64 {
	if b > math.MaxInt64-a {
		return math.MaxInt64
	}
	return a + b
}
