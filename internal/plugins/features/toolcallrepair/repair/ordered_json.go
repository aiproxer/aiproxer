package repair

import (
	"strconv"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

type orderedObject struct {
	keys   []string
	values map[string]any
}

func (o orderedObject) MarshalJSON() ([]byte, error) {
	return appendOrderedJSON(nil, o)
}

// appendOrderedJSON marshals a repaired tree into dst in one buffer,
// recursing over orderedObject and []any instead of allocating a full
// subtree []byte per container node through the reflective encoder.
// Leaf types whose encoding must match the codec exactly (float64,
// plain maps, strings needing escapes, unknown types) delegate to
// jsoncodec.Marshal; jsoncodec.Number lexemes are validated and
// appended verbatim, preserving the walker's exact number text.
func appendOrderedJSON(dst []byte, v any) ([]byte, error) {
	switch t := v.(type) {
	case nil:
		return append(dst, "null"...), nil
	case bool:
		return strconv.AppendBool(dst, t), nil
	case string:
		if b, ok := appendJSONStringFast(dst, t); ok {
			return b, nil
		}
		b, err := jsoncodec.Marshal(t)
		if err != nil {
			return nil, err
		}
		return append(dst, b...), nil
	case jsoncodec.Number:
		if !validJSONNumber(string(t)) {
			b, err := jsoncodec.Marshal(t)
			if err != nil {
				return nil, err
			}
			return append(dst, b...), nil
		}
		return append(dst, string(t)...), nil
	case orderedObject:
		dst = append(dst, '{')
		for i, k := range t.keys {
			if i > 0 {
				dst = append(dst, ',')
			}
			var err error
			dst, err = appendOrderedJSON(dst, k)
			if err != nil {
				return nil, err
			}
			dst = append(dst, ':')
			dst, err = appendOrderedJSON(dst, t.values[k])
			if err != nil {
				return nil, err
			}
		}
		return append(dst, '}'), nil
	case []any:
		if t == nil {
			return append(dst, "null"...), nil
		}
		dst = append(dst, '[')
		for i, e := range t {
			if i > 0 {
				dst = append(dst, ',')
			}
			var err error
			dst, err = appendOrderedJSON(dst, e)
			if err != nil {
				return nil, err
			}
		}
		return append(dst, ']'), nil
	default:
		b, err := jsoncodec.Marshal(v)
		if err != nil {
			return nil, err
		}
		return append(dst, b...), nil
	}
}

// appendJSONStringFast appends s quoted when every byte is printable
// ASCII needing no escape (the codec also HTML-escapes <, > and & and
// escapes U+2028/U+2029, so those and all other bytes delegate).
func appendJSONStringFast(dst []byte, s string) ([]byte, bool) {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c >= 0x7f || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' {
			return dst, false
		}
	}
	dst = append(dst, '"')
	dst = append(dst, s...)
	return append(dst, '"'), true
}

func validJSONNumber(s string) bool {
	// Grammar mirrors scanJSONNumber over the walker's input.
	i := 0
	if i < len(s) && s[i] == '-' {
		i++
	}
	if i >= len(s) {
		return false
	}
	if s[i] == '0' {
		i++
	} else if '1' <= s[i] && s[i] <= '9' {
		for i < len(s) && '0' <= s[i] && s[i] <= '9' {
			i++
		}
	} else {
		return false
	}
	if i < len(s) && s[i] == '.' {
		i++
		if i >= len(s) || s[i] < '0' || '9' < s[i] {
			return false
		}
		for i < len(s) && '0' <= s[i] && s[i] <= '9' {
			i++
		}
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		if i >= len(s) || s[i] < '0' || '9' < s[i] {
			return false
		}
		for i < len(s) && '0' <= s[i] && s[i] <= '9' {
			i++
		}
	}
	return i == len(s)
}

// repairedToPlain converts a repaired ordered tree into the plain
// map/slice tree a fresh decode of its marshaled bytes would produce,
// so revalidation can skip the third parse. Containers are always
// copied, never mutated or aliased: repaired subtrees may share nodes
// with the cached compiled schema document. Typed nil containers
// become untyped nil, matching a marshaled null re-decoding to nil;
// empty containers stay non-nil so they revalidate as [] and {} rather
// than null. Scalars (string, jsoncodec.Number, bool, nil, float64
// from schema defaults) pass through unchanged.
func repairedToPlain(v any) any {
	switch t := v.(type) {
	case orderedObject:
		m := make(map[string]any, len(t.keys))
		for _, k := range t.keys {
			m[k] = repairedToPlain(t.values[k])
		}
		return m
	case map[string]any:
		if t == nil {
			return nil
		}
		m := make(map[string]any, len(t))
		for k, e := range t {
			m[k] = repairedToPlain(e)
		}
		return m
	case []any:
		if t == nil {
			return nil
		}
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = repairedToPlain(e)
		}
		return out
	default:
		return v
	}
}

func objectFields(v any) (keys []string, values map[string]any, ok bool) {
	switch t := v.(type) {
	case orderedObject:
		return t.keys, t.values, true
	case map[string]any:
		keys = make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		return keys, t, true
	default:
		return nil, nil, false
	}
}
