// Package jcs implements RFC 8785 JSON canonicalization without normalizing Unicode.
package jcs

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

var errInput = errors.New("jcs: invalid input")

// Canonicalize rejects inputs outside the RFC 8785 domain, including duplicate
// decoded keys, invalid Unicode, excessive nesting and nonfinite binary64 numbers.
// On failure it returns no canonical bytes.
func Canonicalize(raw []byte, maxDepth int) ([]byte, error) {
	value, err := parse(raw, maxDepth)
	if err != nil {
		return nil, err
	}
	return appendValue(nil, value), nil
}

// Validate checks the original input before a producer performs lossy decoding.
func Validate(raw []byte, maxDepth int) error { _, err := parse(raw, maxDepth); return err }

func parse(raw []byte, maxDepth int) (any, error) {
	if !utf8.Valid(raw) || !json.Valid(raw) || !pairedSurrogates(raw) {
		return nil, errInput
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	value, err := readValue(decoder, 0, maxDepth)
	if err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errInput
	}
	return value, nil
}

// json.Valid has already checked syntax, so every escape has enough hex digits.
func pairedSurrogates(raw []byte) bool {
	for i := 0; i < len(raw); i++ {
		if raw[i] != '"' {
			continue
		}
		for i++; i < len(raw) && raw[i] != '"'; i++ {
			if raw[i] != '\\' {
				continue
			}
			i++
			if raw[i] != 'u' {
				continue
			}
			unit, _ := strconv.ParseUint(string(raw[i+1:i+5]), 16, 16)
			i += 4
			if unit >= 0xdc00 && unit <= 0xdfff {
				return false
			}
			if unit < 0xd800 || unit > 0xdbff {
				continue
			}
			if i+6 >= len(raw) || raw[i+1] != '\\' || raw[i+2] != 'u' {
				return false
			}
			low, err := strconv.ParseUint(string(raw[i+3:i+7]), 16, 16)
			if err != nil || low < 0xdc00 || low > 0xdfff {
				return false
			}
			i += 6
		}
	}
	return true
}

func readValue(d *json.Decoder, depth, maxDepth int) (any, error) {
	token, err := d.Token()
	if err != nil {
		return nil, errInput
	}
	switch v := token.(type) {
	case json.Delim:
		if depth >= maxDepth {
			return nil, errInput
		}
		switch v {
		case '{':
			object := make(map[string]any)
			for d.More() {
				key, err := d.Token()
				if err != nil {
					return nil, errInput
				}
				name, ok := key.(string)
				if !ok {
					return nil, errInput
				}
				if _, exists := object[name]; exists {
					return nil, errInput
				}
				child, err := readValue(d, depth+1, maxDepth)
				if err != nil {
					return nil, err
				}
				object[name] = child
			}
			if end, err := d.Token(); err != nil || end != json.Delim('}') {
				return nil, errInput
			}
			return object, nil
		case '[':
			var array []any
			for d.More() {
				child, err := readValue(d, depth+1, maxDepth)
				if err != nil {
					return nil, err
				}
				array = append(array, child)
			}
			if end, err := d.Token(); err != nil || end != json.Delim(']') {
				return nil, errInput
			}
			return array, nil
		}
	case json.Number:
		number, err := strconv.ParseFloat(string(v), 64)
		if err != nil || math.IsInf(number, 0) || math.IsNaN(number) {
			return nil, errInput
		}
		return number, nil
	case string, bool, nil:
		return v, nil
	}
	return nil, errInput
}

func appendValue(out []byte, value any) []byte {
	switch v := value.(type) {
	case nil:
		return append(out, "null"...)
	case bool:
		return strconv.AppendBool(out, v)
	case string:
		return appendString(out, v)
	case float64:
		if v == 0 {
			return append(out, '0')
		}
		format := byte('f')
		absolute := math.Abs(v)
		if absolute < 1e-6 || absolute >= 1e21 {
			format = 'e'
		}
		number := strconv.FormatFloat(v, format, -1, 64)
		if index := strings.IndexByte(number, 'e'); index >= 0 && number[index+2] == '0' {
			number = number[:index+2] + number[index+3:]
		}
		return append(out, number...)
	case []any:
		out = append(out, '[')
		for i, element := range v {
			if i != 0 {
				out = append(out, ',')
			}
			out = appendValue(out, element)
		}
		return append(out, ']')
	case map[string]any:
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		slices.SortFunc(keys, func(a, b string) int { return slices.Compare(utf16.Encode([]rune(a)), utf16.Encode([]rune(b))) })
		out = append(out, '{')
		for i, key := range keys {
			if i != 0 {
				out = append(out, ',')
			}
			out = appendString(out, key)
			out = append(out, ':')
			out = appendValue(out, v[key])
		}
		return append(out, '}')
	}
	panic("jcs: unsupported parsed value")
}

func appendString(out []byte, s string) []byte {
	out = append(out, '"')
	for _, r := range s {
		switch r {
		case '"', '\\':
			out = append(out, '\\', byte(r))
		case '\b':
			out = append(out, `\b`...)
		case '\t':
			out = append(out, `\t`...)
		case '\n':
			out = append(out, `\n`...)
		case '\f':
			out = append(out, `\f`...)
		case '\r':
			out = append(out, `\r`...)
		default:
			if r < 0x20 {
				const hex = "0123456789abcdef"
				out = append(out, '\\', 'u', '0', '0', hex[r>>4], hex[r&15])
			} else {
				out = utf8.AppendRune(out, r)
			}
		}
	}
	return append(out, '"')
}
