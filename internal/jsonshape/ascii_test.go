package jsonshape_test

import (
	"bytes"
	"testing"

	"github.com/aiproxer/aiproxer/internal/jsonshape"
)

func TestUnescapedASCIIPrefixMatchesScalar(t *testing.T) {
	for _, html := range []bool{false, true} {
		for off := 0; off < 32; off++ {
			for value := 0; value < 256; value++ {
				input := bytes.Repeat([]byte{'a'}, 40)
				input[off] = byte(value)
				want := scalarPrefix(input, html)
				if b, s := jsonshape.UnescapedASCIIPrefix(input, html), jsonshape.UnescapedASCIIPrefix(string(input), html); b != want || s != want {
					t.Fatalf("pos=%d byte=%x html=%v got %d/%d want %d", off, value, html, b, s, want)
				}
			}
		}
	}
}

func FuzzUnescapedASCIIPrefix(f *testing.F) {
	for _, s := range []string{"", "a", "abcdefgh", "abc<def&gh", "12345678\x00x", "\xffabc", "a\u2028b"} {
		f.Add([]byte(s), true)
		f.Add([]byte(s), false)
	}
	f.Fuzz(func(t *testing.T, data []byte, html bool) {
		want := scalarPrefix(data, html)
		if b, s := jsonshape.UnescapedASCIIPrefix(data, html), jsonshape.UnescapedASCIIPrefix(string(data), html); b != want || s != want {
			t.Fatalf("got %d/%d want %d", b, s, want)
		}
	})
}

func scalarPrefix(s []byte, html bool) int {
	for i, c := range s {
		if c >= 128 || c < 32 || c == '"' || c == '\\' || html && (c == '<' || c == '>' || c == '&') {
			return i
		}
	}
	return len(s)
}

func TestNonEscapablePrefixMatchesScalar(t *testing.T) {
	for _, html := range []bool{false, true} {
		for off := 0; off < 32; off++ {
			for value := 0; value < 256; value++ {
				input := bytes.Repeat([]byte{'a'}, 40)
				input[off] = byte(value)
				want := scalarNonEscapable(input, html)
				if b, s := jsonshape.NonEscapablePrefix(input, html), jsonshape.NonEscapablePrefix(string(input), html); b != want || s != want {
					t.Fatalf("pos=%d byte=%x html=%v got %d/%d want %d", off, value, html, b, s, want)
				}
			}
		}
	}
}

func FuzzNonEscapablePrefix(f *testing.F) {
	for _, s := range []string{"", "a", "abcdefgh", "abc<def&gh", "12345678\x00x", "\xffabc", "a\u2028b"} {
		f.Add([]byte(s), true)
		f.Add([]byte(s), false)
	}
	f.Fuzz(func(t *testing.T, data []byte, html bool) {
		want := scalarNonEscapable(data, html)
		if b, s := jsonshape.NonEscapablePrefix(data, html), jsonshape.NonEscapablePrefix(string(data), html); b != want || s != want {
			t.Fatalf("got %d/%d want %d", b, s, want)
		}
	})
}

func scalarNonEscapable(s []byte, html bool) int {
	for i, c := range s {
		if c < 32 || c == '"' || c == '\\' || html && (c == '<' || c == '>' || c == '&') {
			return i
		}
	}
	return len(s)
}
