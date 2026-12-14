package app

import (
	"strings"
	"testing"
)

// TestScanDigestKeys_DepthBoundary asserts the scanner itself (not the
// generic fallback in DigestJSONFields) accepts 9999 nested containers
// under the top key and declines 10000, matching the generic decoder's
// limit of 10000 containers including the top-level object.
func TestScanDigestKeys_DepthBoundary(t *testing.T) {
	t.Parallel()
	builders := map[string]func(n int) string{
		"empty arrays": func(n int) string {
			return `{"k":` + strings.Repeat("[", n) + strings.Repeat("]", n) + `}`
		},
		"scalar arrays": func(n int) string {
			return `{"k":` + strings.Repeat("[", n) + "1" + strings.Repeat("]", n) + `}`
		},
		"nested objects": func(n int) string {
			return `{"k":` + strings.Repeat(`{"a":`, n) + "1" + strings.Repeat("}", n) + `}`
		},
		"empty nested objects": func(n int) string {
			if n == 0 {
				return `{"k":{}}`
			}
			return `{"k":` + strings.Repeat(`{"a":`, n-1) + "{}" + strings.Repeat("}", n-1) + `}`
		},
		"mixed arrays and objects": func(n int) string {
			var b strings.Builder
			b.WriteString(`{"k":`)
			for i := 0; i < n; i++ {
				if i%2 == 0 {
					b.WriteByte('[')
				} else {
					b.WriteString(`{"a":`)
				}
			}
			b.WriteByte('1')
			for i := n - 1; i >= 0; i-- {
				if i%2 == 0 {
					b.WriteByte(']')
				} else {
					b.WriteByte('}')
				}
			}
			b.WriteByte('}')
			return b.String()
		},
	}
	for name, build := range builders {
		keys, ok := scanDigestKeys(build(9999))
		if !ok {
			t.Fatalf("%s n=9999: scanDigestKeys declined, want accept (scanner path, not fallback)", name)
		}
		if len(keys) != 1 || keys[0] != "k" {
			t.Fatalf("%s n=9999: keys = %q, want [\"k\"]", name, keys)
		}
		if _, ok := scanDigestKeys(build(10000)); ok {
			t.Fatalf("%s n=10000: scanDigestKeys accepted, want decline to generic fallback", name)
		}
	}
}
