package openairesponses

import "unicode/utf8"

// scanPlainResponsesTextDelta extracts the delta of a plain
// response.output_text.delta frame directly from the joined SSE frame
// bytes, without a generic JSON decode. It is attempted before the lean
// struct decode in decodeFrame; every deviation returns ok=false and the
// existing lean/union paths run unchanged.
//
// The accepted subset is deliberately strict:
//
//   - The dispatch type must be exactly "response.output_text.delta": a
//     present SSE event header must say so, and the body "type" field must
//     echo it (mirroring the lean path's candidate echo check).
//   - Top level is one object with no duplicate keys and only these keys:
//     "type" (plain string, required), "delta" (plain string, required,
//     non-empty), "item_id" (plain string, required), "output_index",
//     "content_index", "sequence_number" (each a required integer fitting
//     int64, exactly the scalar types the lean struct validates), and
//     "logprobs" only as null or an empty array. Any "error" key, unknown
//     key, or other value shape rejects the frame.
//
// "Plain string" means the raw bytes between the quotes contain no escape
// sequences and no control characters and are valid UTF-8, so the extracted
// bytes are byte-identical to what jsoncodec.Unmarshal into a string would
// produce for that field. Escaped deltas (including \uXXXX), invalid UTF-8,
// duplicate keys, wrong types, and malformed or trailing bytes all reject.
func scanPlainResponsesTextDelta(data []byte, eventName string) (string, bool) {
	if eventName != "" && eventName != "response.output_text.delta" {
		return "", false
	}
	s := &flatJSONScanner{b: data}
	if !s.consume('{') {
		return "", false
	}
	var (
		seenType, seenDelta, seenItemID                 bool
		seenOutputIndex, seenContentIndex, seenSequence bool
		seenLogprobs                                    bool
		delta                                           string
		haveType                                        bool
	)
	if s.consume('}') {
		return "", false
	}
	for {
		key, ok := s.plainString()
		if !ok || !s.consume(':') {
			return "", false
		}
		switch string(key) {
		case "type":
			if seenType {
				return "", false
			}
			seenType = true
			raw, ok := s.plainString()
			if !ok || string(raw) != "response.output_text.delta" {
				return "", false
			}
			haveType = true
		case "delta":
			if seenDelta {
				return "", false
			}
			seenDelta = true
			raw, ok := s.plainString()
			if !ok {
				return "", false
			}
			delta = string(raw)
		case "item_id":
			if seenItemID {
				return "", false
			}
			seenItemID = true
			if _, ok := s.plainString(); !ok {
				return "", false
			}
		case "output_index":
			if seenOutputIndex || !s.integer() {
				return "", false
			}
			seenOutputIndex = true
		case "content_index":
			if seenContentIndex || !s.integer() {
				return "", false
			}
			seenContentIndex = true
		case "sequence_number":
			if seenSequence || !s.integer() {
				return "", false
			}
			seenSequence = true
		case "logprobs":
			if seenLogprobs {
				return "", false
			}
			seenLogprobs = true
			if !s.null() {
				if !s.consume('[') || !s.consume(']') {
					return "", false
				}
			}
		default:
			return "", false
		}
		if s.consume(',') {
			continue
		}
		if s.consume('}') {
			break
		}
		return "", false
	}
	if !haveType || !seenDelta || !seenItemID || !seenOutputIndex ||
		!seenContentIndex || !seenSequence || delta == "" || !s.atEnd() {
		return "", false
	}
	return delta, true
}

// flatJSONScanner is a minimal cursor over one joined SSE frame. It knows
// only JSON whitespace, structural punctuation, plain strings, null, and
// integers — enough to validate the accepted subset above and nothing more.
type flatJSONScanner struct {
	b []byte
	i int
}

func (s *flatJSONScanner) skipWS() {
	for s.i < len(s.b) {
		switch s.b[s.i] {
		case ' ', '\t', '\n', '\r':
			s.i++
		default:
			return
		}
	}
}

// consume reports whether the next non-whitespace byte is c, advancing past
// it when it is.
func (s *flatJSONScanner) consume(c byte) bool {
	s.skipWS()
	if s.i < len(s.b) && s.b[s.i] == c {
		s.i++
		return true
	}
	return false
}

func (s *flatJSONScanner) atEnd() bool {
	s.skipWS()
	return s.i == len(s.b)
}

// plainString parses a JSON string containing no escapes and no control
// characters whose bytes are valid UTF-8, returning the raw inner bytes
// (a subslice of the frame). It does not advance on failure.
func (s *flatJSONScanner) plainString() ([]byte, bool) {
	s.skipWS()
	if s.i >= len(s.b) || s.b[s.i] != '"' {
		return nil, false
	}
	start := s.i + 1
	for j := start; j < len(s.b); j++ {
		switch c := s.b[j]; {
		case c == '"':
			inner := s.b[start:j]
			if !utf8.Valid(inner) {
				return nil, false
			}
			s.i = j + 1
			return inner, true
		case c == '\\' || c < 0x20:
			return nil, false
		}
	}
	return nil, false
}

func (s *flatJSONScanner) null() bool {
	s.skipWS()
	if len(s.b)-s.i >= 4 && string(s.b[s.i:s.i+4]) == "null" {
		s.i += 4
		return true
	}
	return false
}

// integer validates and skips a JSON integer token that fits int64.
func (s *flatJSONScanner) integer() bool {
	s.skipWS()
	i := s.i
	neg := false
	if i < len(s.b) && s.b[i] == '-' {
		neg = true
		i++
	}
	if i >= len(s.b) || !isDigit(s.b[i]) {
		return false
	}
	limit := uint64(1<<63 - 1)
	if neg {
		limit++
	}
	var mag uint64
	if s.b[i] == '0' {
		i++
		if i < len(s.b) && isDigit(s.b[i]) {
			return false
		}
	} else {
		for i < len(s.b) && isDigit(s.b[i]) {
			d := uint64(s.b[i] - '0')
			if mag > (limit-d)/10 {
				return false
			}
			mag = mag*10 + d
			i++
		}
	}
	if i < len(s.b) && (s.b[i] == '.' || s.b[i] == 'e' || s.b[i] == 'E') {
		return false
	}
	s.i = i
	return true
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }
