package jsonshape

import "encoding/binary"

const (
	byteHighBits uint64 = 0x8080808080808080
	byteOnes     uint64 = 0x0101010101010101
)

// UnescapedASCIIPrefix counts leading bytes that can be copied unchanged into a
// JSON string. UTF-8 and escaping are handled by the caller after this prefix.
func UnescapedASCIIPrefix[T ~string | ~[]byte](s T, escapeHTML bool) int {
	i := 0
	for ; len(s)-i >= 8; i += 8 {
		word := binary.LittleEndian.Uint64([]byte(s[i : i+8]))
		if word&byteHighBits != 0 || (word-0x2020202020202020)&^word&byteHighBits != 0 || hasASCIIByte(word, '"') || hasASCIIByte(word, '\\') || escapeHTML && (hasASCIIByte(word, '<') || hasASCIIByte(word, '>') || hasASCIIByte(word, '&')) {
			break
		}
	}
	for ; i < len(s); i++ {
		c := s[i]
		if c >= 0x80 || c < ' ' || c == '"' || c == '\\' || escapeHTML && (c == '<' || c == '>' || c == '&') {
			return i
		}
	}
	return i
}

func hasASCIIByte(word uint64, c byte) bool {
	x := word ^ (uint64(c) * byteOnes)
	return (x-byteOnes)&^x&byteHighBits != 0
}

// NonEscapablePrefix counts leading bytes that no JSON string encoder
// needs to escape: plain ASCII as in UnescapedASCIIPrefix, plus bytes
// at or above 0x80, whose UTF-8 validity remains the caller's concern.
// A result covering the whole input proves it holds no escapable ASCII.
func NonEscapablePrefix[T ~string | ~[]byte](s T, escapeHTML bool) int {
	i := 0
	for ; len(s)-i >= 8; i += 8 {
		word := binary.LittleEndian.Uint64([]byte(s[i : i+8]))
		if (word-0x2020202020202020)&^word&byteHighBits != 0 || hasASCIIByte(word, '"') || hasASCIIByte(word, '\\') || escapeHTML && (hasASCIIByte(word, '<') || hasASCIIByte(word, '>') || hasASCIIByte(word, '&')) {
			for j := range 8 {
				if escapableASCII(s[i+j], escapeHTML) {
					return i + j
				}
			}
		}
	}
	for ; i < len(s); i++ {
		if escapableASCII(s[i], escapeHTML) {
			return i
		}
	}
	return i
}

func escapableASCII(c byte, escapeHTML bool) bool {
	return c < ' ' || c == '"' || c == '\\' || escapeHTML && (c == '<' || c == '>' || c == '&')
}
