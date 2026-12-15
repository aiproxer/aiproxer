package jsonshape

import "unicode/utf8"

// PlainJSONString returns the decoded string for a raw JSON string token
// without re-unmarshaling. It accepts only complete, escape-free tokens
// whose bytes are valid UTF-8; any escape, embedded quote, control byte,
// or invalid UTF-8 declines so callers retain the authoritative unmarshal,
// including its invalid-UTF-8 replacement behavior.
func PlainJSONString(raw []byte) (string, bool) {
	inner, ok := PlainJSONStringInner(raw)
	if !ok {
		return "", false
	}
	return string(inner), true
}

// PlainJSONStringInner returns the bytes between the quotes of raw when
// raw is a complete, escape-free, valid-UTF-8 JSON string token. The
// result aliases raw; callers must copy it before retaining it.
func PlainJSONStringInner(raw []byte) ([]byte, bool) {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return nil, false
	}
	inner := raw[1 : len(raw)-1]
	if NonEscapablePrefix(inner, false) != len(inner) || !utf8.Valid(inner) {
		return nil, false
	}
	return inner, true
}
