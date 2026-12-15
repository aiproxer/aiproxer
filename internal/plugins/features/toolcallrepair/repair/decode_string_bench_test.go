package repair

import (
	"strings"
	"testing"
)

var decodeJSONStringSink string

// BenchmarkDecodeJSONStringEscaped measures decoding of JSON string
// inner content containing escapes (simple escapes, \uXXXX, and a
// surrogate pair), the only inputs decodeJSONString is called with.
func BenchmarkDecodeJSONStringEscaped(b *testing.B) {
	raw := []byte(strings.Repeat(`hello\nworld\t\u00e9\ud83d\ude00-`, 64))
	b.ReportAllocs()
	for b.Loop() {
		s, ok := decodeJSONString(raw)
		if !ok {
			b.Fatal("decode failed")
		}
		decodeJSONStringSink = s
	}
}
