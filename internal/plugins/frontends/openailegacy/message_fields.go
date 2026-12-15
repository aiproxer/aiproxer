package openailegacy

import (
	"unicode/utf8"

	sharedjson "github.com/aiproxer/aiproxer/internal/jsonshape"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// chatFieldArena is the per-request scratch for scanned field spans: one
// objField slice and one block-slice header slice grown once per decode,
// reset by marks. Field slices handed to consumers are sub-slices of the
// arena; consumers decode them synchronously into owned copies (decoded
// strings, struct fields, or explicit byte copies) and never retain the
// spans, so restoring a mark on return is safe.
type chatFieldArena struct {
	fields []objField
	blocks [][]objField
}

type chatFieldArenaMark struct{ fields, blocks int }

func (a *chatFieldArena) mark() chatFieldArenaMark {
	if a == nil {
		return chatFieldArenaMark{}
	}
	return chatFieldArenaMark{fields: len(a.fields), blocks: len(a.blocks)}
}

func (a *chatFieldArena) restore(m chatFieldArenaMark) {
	if a == nil {
		return
	}
	a.fields = a.fields[:m.fields]
	a.blocks = a.blocks[:m.blocks]
}

// fastJSONString returns the decoded string for an escape-free JSON string
// token without re-unmarshaling. Tokens reaching it were already scanned
// as valid strings upstream; any escape, embedded quote, control byte, or
// invalid UTF-8 declines so the caller keeps the authoritative unmarshal.
func fastJSONString(raw []byte) (string, bool) {
	inner, ok := fastJSONStringInner(raw)
	if !ok {
		return "", false
	}
	return string(inner), true
}

func fastJSONStringInner(raw []byte) ([]byte, bool) {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return nil, false
	}
	inner := raw[1 : len(raw)-1]
	hasHigh := false
	for _, c := range inner {
		if c == '\\' || c == '"' || c < 0x20 {
			return nil, false
		}
		if c >= 0x80 {
			hasHigh = true
		}
	}
	if hasHigh && !utf8.Valid(inner) {
		return nil, false
	}
	return inner, true
}

type chatMessageFields struct {
	role             []byte
	name             []byte
	content          []byte
	refusal          []byte
	toolCallID       []byte
	toolCalls        []byte
	functionCall     []byte
	reasoningContent []byte
	reasoning        []byte
	// Seen flags for the fields the scanned path decodes as strings.
	// A duplicate occurrence bails to the wire decode, which owns
	// duplicate-key type-error semantics for those fields.
	seenRole             bool
	seenToolCallID       bool
	seenReasoningContent bool
	seenReasoning        bool
}

func skipJSONWS(raw []byte, i int) int {
	for i < len(raw) {
		switch raw[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

func scanJSONStringEnd(raw []byte, i int) (int, bool) {
	i++
	for i < len(raw) {
		i += sharedjson.NonEscapablePrefix(raw[i:], false)
		if i >= len(raw) {
			return 0, false
		}
		switch c := raw[i]; {
		case c == '"':
			return i + 1, true
		case c == '\\':
			if i+1 >= len(raw) {
				return 0, false
			}
			switch raw[i+1] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				i += 2
			case 'u':
				if i+5 >= len(raw) {
					return 0, false
				}
				for _, h := range raw[i+2 : i+6] {
					if !isHexDigit(h) {
						return 0, false
					}
				}
				i += 6
			default:
				return 0, false
			}
		case c < 0x20:
			return 0, false
		default:
			i++
		}
	}
	return 0, false
}

func isHexDigit(c byte) bool {
	return ('0' <= c && c <= '9') || ('a' <= c && c <= 'f') || ('A' <= c && c <= 'F')
}

func scanJSONNumberEnd(raw []byte, i int) (int, bool) {
	start := i
	if raw[i] == '-' {
		i++
		if i >= len(raw) {
			return 0, false
		}
	}
	if raw[i] == '0' {
		i++
	} else if '1' <= raw[i] && raw[i] <= '9' {
		for i < len(raw) && '0' <= raw[i] && raw[i] <= '9' {
			i++
		}
	} else {
		return 0, false
	}
	if i < len(raw) && raw[i] == '.' {
		i++
		if i >= len(raw) || raw[i] < '0' || raw[i] > '9' {
			return 0, false
		}
		for i < len(raw) && '0' <= raw[i] && raw[i] <= '9' {
			i++
		}
	}
	if i < len(raw) && (raw[i] == 'e' || raw[i] == 'E') {
		i++
		if i < len(raw) && (raw[i] == '+' || raw[i] == '-') {
			i++
		}
		if i >= len(raw) || raw[i] < '0' || raw[i] > '9' {
			return 0, false
		}
		for i < len(raw) && '0' <= raw[i] && raw[i] <= '9' {
			i++
		}
	}
	_ = start
	return i, true
}

func skipJSONValue(raw []byte, i int) (int, bool) {
	switch raw[i] {
	case '"':
		return scanJSONStringEnd(raw, i)
	case 't':
		if len(raw)-i >= 4 && string(raw[i:i+4]) == "true" {
			return i + 4, true
		}
	case 'f':
		if len(raw)-i >= 5 && string(raw[i:i+5]) == "false" {
			return i + 5, true
		}
	case 'n':
		if len(raw)-i >= 4 && string(raw[i:i+4]) == "null" {
			return i + 4, true
		}
	case '{', '[':
		var stack [512]byte
		depth := 0
		for i < len(raw) {
			switch raw[i] {
			case '"':
				end, ok := scanJSONStringEnd(raw, i)
				if !ok {
					return 0, false
				}
				i = end
				continue
			case '{':
				if depth >= len(stack) {
					return 0, false
				}
				stack[depth] = '}'
				depth++
			case '[':
				if depth >= len(stack) {
					return 0, false
				}
				stack[depth] = ']'
				depth++
			case '}', ']':
				depth--
				if depth < 0 || stack[depth] != raw[i] {
					return 0, false
				}
				i++
				if depth == 0 {
					return i, true
				}
				continue
			}
			i++
		}
		return 0, false
	default:
		return scanJSONNumberEnd(raw, i)
	}
	return 0, false
}

func equalFoldASCII(a []byte, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		ca, cb := a[i], b[i]
		if 'A' <= ca && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if 'A' <= cb && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

// assignChatField records one field span and reports whether key
// duplicates a string-typed field (role, tool_call_id, reasoning,
// reasoning_content). RawMessage fields keep last-wins in both paths;
// string fields do not (the wire decode type-checks every occurrence),
// so the caller bails to the wire decode on a duplicate.
func assignChatField(f *chatMessageFields, key, value []byte) (duplicateStringField bool) {
	switch {
	case equalFoldASCII(key, "role"):
		duplicateStringField = f.seenRole
		f.seenRole = true
		f.role = value
	case equalFoldASCII(key, "name"):
		f.name = value
	case equalFoldASCII(key, "content"):
		f.content = value
	case equalFoldASCII(key, "refusal"):
		f.refusal = value
	case equalFoldASCII(key, "tool_call_id"):
		duplicateStringField = f.seenToolCallID
		f.seenToolCallID = true
		f.toolCallID = value
	case equalFoldASCII(key, "tool_calls"):
		f.toolCalls = value
	case equalFoldASCII(key, "function_call"):
		f.functionCall = value
	case equalFoldASCII(key, "reasoning_content"):
		duplicateStringField = f.seenReasoningContent
		f.seenReasoningContent = true
		f.reasoningContent = value
	case equalFoldASCII(key, "reasoning"):
		duplicateStringField = f.seenReasoning
		f.seenReasoning = true
		f.reasoning = value
	}
	return duplicateStringField
}

type objField struct {
	key   []byte
	value []byte
}

func scanObjectFieldsAtArena(raw []byte, i int, arena *chatFieldArena) ([]objField, int, bool) {
	if arena == nil {
		arena = &chatFieldArena{}
	}
	start := len(arena.fields)
	fail := func() ([]objField, int, bool) {
		arena.fields = arena.fields[:start]
		return nil, i, false
	}
	if i >= len(raw) || raw[i] != '{' {
		return fail()
	}
	i++
	afterComma := false
	for {
		i = skipJSONWS(raw, i)
		if i >= len(raw) {
			return fail()
		}
		if raw[i] == '}' {
			if afterComma {
				return fail()
			}
			return arena.fields[start:], i + 1, true
		}
		if raw[i] != '"' {
			return fail()
		}
		keyStart := i
		keyEnd, ok := scanJSONStringEnd(raw, i)
		if !ok {
			return fail()
		}
		key := raw[keyStart+1 : keyEnd-1]
		for _, c := range key {
			if c == '\\' || c >= 0x80 {
				return fail()
			}
		}
		i = skipJSONWS(raw, keyEnd)
		if i >= len(raw) || raw[i] != ':' {
			return fail()
		}
		i = skipJSONWS(raw, i+1)
		if i >= len(raw) {
			return fail()
		}
		valStart := i
		valEnd, ok := skipJSONValue(raw, i)
		if !ok {
			return fail()
		}
		arena.fields = append(arena.fields, objField{key: key, value: raw[valStart:valEnd]})
		i = skipJSONWS(raw, valEnd)
		if i >= len(raw) {
			return fail()
		}
		if raw[i] == ',' {
			i++
			afterComma = true
			continue
		}
		if raw[i] == '}' {
			return arena.fields[start:], i + 1, true
		}
		return fail()
	}
}

func fieldSpan(fields []objField, name string) ([]byte, bool) {
	var exact, folded []byte
	foundFolded := false
	for _, f := range fields {
		if string(f.key) == name {
			exact = f.value
		} else if equalFoldASCII(f.key, name) {
			folded = f.value
			foundFolded = true
		}
	}
	if exact != nil {
		return exact, true
	}
	return folded, foundFolded
}

// fieldSpanExact returns the last value whose key matches name exactly
// (case-sensitive). Content-block dispatch keys (type, refusal) were
// exact-map lookups before span slicing, so the scanned path keeps
// that semantics instead of accepting case variants the fallback
// would reject.
func fieldSpanExact(fields []objField, name string) ([]byte, bool) {
	var exact []byte
	found := false
	for _, f := range fields {
		if string(f.key) == name {
			exact = f.value
			found = true
		}
	}
	return exact, found
}

func scanJSONArrayObjectsArena(raw []byte, arena *chatFieldArena) ([][]objField, bool) {
	if arena == nil {
		arena = &chatFieldArena{}
	}
	mark := arena.mark()
	fail := func() ([][]objField, bool) {
		arena.restore(mark)
		return nil, false
	}
	i := skipJSONWS(raw, 0)
	if i >= len(raw) || raw[i] != '[' {
		return fail()
	}
	i = skipJSONWS(raw, i+1)
	if i < len(raw) && raw[i] == ']' {
		if skipJSONWS(raw, i+1) != len(raw) {
			return fail()
		}
		return arena.blocks[mark.blocks:], true
	}
	for {
		fields, end, ok := scanObjectFieldsAtArena(raw, i, arena)
		if !ok {
			return fail()
		}
		arena.blocks = append(arena.blocks, fields)
		i = skipJSONWS(raw, end)
		if i >= len(raw) {
			return fail()
		}
		if raw[i] == ',' {
			i = skipJSONWS(raw, i+1)
			continue
		}
		if raw[i] == ']' {
			if skipJSONWS(raw, i+1) != len(raw) {
				return fail()
			}
			return arena.blocks[mark.blocks:], true
		}
		return fail()
	}
}

func scanChatMessageFields(raw []byte) (chatMessageFields, bool) {
	var f chatMessageFields
	i := skipJSONWS(raw, 0)
	if i >= len(raw) || raw[i] != '{' {
		return f, false
	}
	i++
	afterComma := false
	for {
		i = skipJSONWS(raw, i)
		if i >= len(raw) {
			return f, false
		}
		if raw[i] == '}' {
			if afterComma {
				return f, false
			}
			i++
			break
		}
		if raw[i] != '"' {
			return f, false
		}
		keyStart := i
		keyEnd, ok := scanJSONStringEnd(raw, i)
		if !ok {
			return f, false
		}
		key := raw[keyStart+1 : keyEnd-1]
		for _, c := range key {
			if c == '\\' || c >= 0x80 {
				return f, false
			}
		}
		i = skipJSONWS(raw, keyEnd)
		if i >= len(raw) || raw[i] != ':' {
			return f, false
		}
		i = skipJSONWS(raw, i+1)
		if i >= len(raw) {
			return f, false
		}
		valStart := i
		valEnd, ok := skipJSONValue(raw, i)
		if !ok {
			return f, false
		}
		if assignChatField(&f, key, raw[valStart:valEnd]) {
			return f, false
		}
		i = skipJSONWS(raw, valEnd)
		if i >= len(raw) {
			return f, false
		}
		if raw[i] == ',' {
			i++
			afterComma = true
			continue
		}
		if raw[i] == '}' {
			i++
			break
		}
		return f, false
	}
	if skipJSONWS(raw, i) != len(raw) {
		return f, false
	}
	return f, true
}

func decodeRawBodyFields(envelope []byte, arena *chatFieldArena) (map[string]jsoncodec.RawMessage, error) {
	if arena == nil {
		arena = &chatFieldArena{}
	}
	mark := arena.mark()
	fields, end, ok := scanObjectFieldsAtArena(envelope, skipJSONWS(envelope, 0), arena)
	if !ok || skipJSONWS(envelope, end) != len(envelope) {
		arena.restore(mark)
		var m map[string]jsoncodec.RawMessage
		err := jsoncodec.UnmarshalValidated(envelope, &m)
		return m, err
	}
	m := make(map[string]jsoncodec.RawMessage, len(fields))
	for _, f := range fields {
		key := string(f.key)
		if key == "messages" || key == "tools" {
			continue
		}
		m[key] = jsoncodec.RawMessage(append([]byte(nil), f.value...))
	}
	arena.restore(mark)
	return m, nil
}
