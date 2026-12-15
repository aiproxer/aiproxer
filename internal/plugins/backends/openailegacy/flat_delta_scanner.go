package openailegacy

import "unicode/utf8"

// scanPlainChatDelta extracts the text of a plain single-choice chat chunk
// directly from the joined SSE frame bytes, without a generic JSON decode.
//
// The accepted subset is deliberately strict; every deviation returns
// ok=false and the caller falls back to the existing lean decode
// (decodeLeanChatFrame + handleChunk), whose behavior is unchanged:
//
//   - Top level is one object with no duplicate keys. Allowed keys only:
//     "id", "object", "model", "system_fingerprint", "service_tier" as a
//     plain string or null; "created" as a JSON number; "choices";
//     "usage" and "error" only as null (inert under the lean decoder).
//   - "choices" is an array holding exactly one choice object with no
//     duplicate keys. Allowed keys only: "index" as an int64-range integer,
//     "delta", and "finish_reason"/"logprobs" only as null.
//   - "delta" is an object with no duplicate keys whose only allowed key is
//     "content": a non-empty plain JSON string. Any other delta key (role,
//     tool_calls, refusal, reasoning, ...) rejects the frame.
//
// "Plain string" means the raw bytes between the quotes contain no escape
// sequences and no control characters and are valid UTF-8, so the extracted
// bytes are byte-identical to what jsoncodec.Unmarshal into a string would
// produce for that field. Escaped content (including \uXXXX), invalid UTF-8,
// duplicate or unknown keys, wrong types, and malformed or trailing bytes
// all reject. Field order is irrelevant.
func scanPlainChatDelta(data []byte) (string, bool) {
	s := &flatJSONScanner{b: data}
	if !s.consume('{') {
		return "", false
	}
	var (
		seenID, seenObject, seenCreated, seenModel, seenFingerprint bool
		seenServiceTier, seenChoices, seenUsage, seenError          bool
		content                                                     string
		haveChoices                                                 bool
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
		case "id":
			if seenID || !s.plainStringOrNull() {
				return "", false
			}
			seenID = true
		case "object":
			if seenObject || !s.plainStringOrNull() {
				return "", false
			}
			seenObject = true
		case "created":
			if seenCreated || !s.number() {
				return "", false
			}
			seenCreated = true
		case "model":
			if seenModel || !s.plainStringOrNull() {
				return "", false
			}
			seenModel = true
		case "system_fingerprint":
			if seenFingerprint || !s.plainStringOrNull() {
				return "", false
			}
			seenFingerprint = true
		case "service_tier":
			if seenServiceTier || !s.plainStringOrNull() {
				return "", false
			}
			seenServiceTier = true
		case "choices":
			if seenChoices {
				return "", false
			}
			seenChoices = true
			text, ok := s.choices()
			if !ok {
				return "", false
			}
			content, haveChoices = text, true
		case "usage":
			if seenUsage || !s.null() {
				return "", false
			}
			seenUsage = true
		case "error":
			if seenError || !s.null() {
				return "", false
			}
			seenError = true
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
	if !haveChoices || content == "" || !s.atEnd() {
		return "", false
	}
	return content, true
}

// choices parses the single-choice array. It reports the choice's delta
// content and requires the array to hold exactly one element.
func (s *flatJSONScanner) choices() (string, bool) {
	if !s.consume('[') || s.consume(']') {
		return "", false
	}
	content, ok := s.choice()
	if !ok || !s.consume(']') {
		return "", false
	}
	return content, true
}

// choice parses one choice object and returns its delta content.
func (s *flatJSONScanner) choice() (string, bool) {
	var content string
	if !s.consume('{') {
		return "", false
	}
	var seenIndex, seenDelta, seenFinish, seenLogprobs bool
	if s.consume('}') {
		return "", false
	}
	for {
		key, ok := s.plainString()
		if !ok || !s.consume(':') {
			return "", false
		}
		switch string(key) {
		case "index":
			if seenIndex || !s.integer() {
				return "", false
			}
			seenIndex = true
		case "delta":
			if seenDelta {
				return "", false
			}
			seenDelta = true
			text, ok := s.delta()
			if !ok {
				return "", false
			}
			content = text
		case "finish_reason":
			if seenFinish || !s.null() {
				return "", false
			}
			seenFinish = true
		case "logprobs":
			if seenLogprobs || !s.null() {
				return "", false
			}
			seenLogprobs = true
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
	if !seenDelta {
		return "", false
	}
	return content, true
}

// delta parses the delta object, whose only allowed key is "content".
func (s *flatJSONScanner) delta() (string, bool) {
	if !s.consume('{') {
		return "", false
	}
	var content string
	seenContent := false
	if s.consume('}') {
		return "", false
	}
	for {
		key, ok := s.plainString()
		if !ok || !s.consume(':') || string(key) != "content" || seenContent {
			return "", false
		}
		seenContent = true
		raw, ok := s.plainString()
		if !ok {
			return "", false
		}
		content = string(raw)
		if s.consume(',') {
			continue
		}
		if s.consume('}') {
			break
		}
		return "", false
	}
	if !seenContent {
		return "", false
	}
	return content, true
}

// flatJSONScanner is a minimal cursor over one joined SSE frame. It knows
// only JSON whitespace, structural punctuation, plain strings, null, and
// numbers — enough to validate the accepted subset above and nothing more.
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

func (s *flatJSONScanner) plainStringOrNull() bool {
	if _, ok := s.plainString(); ok {
		return true
	}
	return s.null()
}

func (s *flatJSONScanner) null() bool {
	s.skipWS()
	if len(s.b)-s.i >= 4 && string(s.b[s.i:s.i+4]) == "null" {
		s.i += 4
		return true
	}
	return false
}

// number validates and skips one JSON number token per the RFC grammar.
func (s *flatJSONScanner) number() bool {
	s.skipWS()
	i := s.i
	if i < len(s.b) && s.b[i] == '-' {
		i++
	}
	if i >= len(s.b) {
		return false
	}
	switch {
	case s.b[i] == '0':
		i++
	case s.b[i] >= '1' && s.b[i] <= '9':
		for i < len(s.b) && isDigit(s.b[i]) {
			i++
		}
	default:
		return false
	}
	if i < len(s.b) && s.b[i] == '.' {
		i++
		if i >= len(s.b) || !isDigit(s.b[i]) {
			return false
		}
		for i < len(s.b) && isDigit(s.b[i]) {
			i++
		}
	}
	if i < len(s.b) && (s.b[i] == 'e' || s.b[i] == 'E') {
		i++
		if i < len(s.b) && (s.b[i] == '+' || s.b[i] == '-') {
			i++
		}
		if i >= len(s.b) || !isDigit(s.b[i]) {
			return false
		}
		for i < len(s.b) && isDigit(s.b[i]) {
			i++
		}
	}
	s.i = i
	return true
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
