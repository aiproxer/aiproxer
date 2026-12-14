//go:build !jsoncodec_stdlib

package jsoncodec

import (
	"bytes"
	stdjson "encoding/json"
	"io"
	"reflect"

	goccy "github.com/goccy/go-json"
)

// Unmarshal parses JSON-encoded data and stores the result in v.
//
// Compatible destinations decode in one pass: the decoder validates syntax and
// decodes together, and every failure — including malformed JSON — falls back
// to stdlib, which owns its own error and destination contract. Destinations
// the compatibility gate reserves for stdlib go straight there.
// FuzzGoccyAcceptanceIsSubsetOfStdlib pins the invariant that makes the single
// pass safe: the compatible decoder never accepts bytes stdlib rejects.
func Unmarshal(data []byte, v any) error {
	return UnmarshalValidated(data, v)
}

// UnmarshalValidated decodes without a separate validity pass.
// The decoder still checks syntax and preserves Unmarshal's error, callback,
// and destination contracts even if the caller passes malformed data.
func UnmarshalValidated(data []byte, v any) error {
	original, ok := goccyTarget(v)
	if !ok {
		return stdjson.Unmarshal(data, v)
	}
	return decodeIsolated(data, original, v)
}

// Eligible reports whether Unmarshal would take the goccy fast path for v,
// which must be a non-nil pointer to a zero destination. It exists so
// hot-path wire structs can be guarded against silently losing fast-path
// eligibility (for example by gaining a custom UnmarshalJSON or a ",string"
// field, either of which routes the whole destination to encoding/json).
func Eligible(v any) bool {
	_, ok := goccyTarget(v)
	return ok
}

// goccyTarget reports whether goccy may decode into v. Eligible destinations
// are non-nil pointers to a settable zero value whose type has no custom
// callbacks and no syntax the facade reserves for stdlib.
func goccyTarget(v any) (reflect.Value, bool) {
	dest := reflect.ValueOf(v)
	if !dest.IsValid() || dest.Kind() != reflect.Pointer || dest.IsNil() {
		return reflect.Value{}, false
	}
	original := dest.Elem()
	if !original.CanSet() || !original.IsZero() || !compatibleType(original.Type(), false) {
		return reflect.Value{}, false
	}
	return original, true
}

// decodeIsolated decodes into an isolated zero value. On failure stdlib alone
// owns the original destination, its partial-state contract, and its exact
// error.
func decodeIsolated(data []byte, original reflect.Value, v any) error {
	candidate := reflect.New(original.Type())
	if err := goccy.Unmarshal(data, candidate.Interface()); err != nil {
		return stdjson.Unmarshal(data, v)
	}
	original.Set(candidate.Elem())
	return nil
}

// Marshal returns the JSON encoding of v.
func Marshal(v any) ([]byte, error) {
	if v != nil && !compatibleType(reflect.TypeOf(v), true) {
		return stdjson.Marshal(v)
	}
	data, err := goccy.Marshal(v)
	if err != nil {
		return stdjson.Marshal(v)
	}
	return data, nil
}

// MarshalIndent is like Marshal but applies Indent to format the output.
func MarshalIndent(v any, prefix, indent string) ([]byte, error) {
	if v != nil && !compatibleType(reflect.TypeOf(v), true) {
		return stdjson.MarshalIndent(v, prefix, indent)
	}
	data, err := goccy.MarshalIndent(v, prefix, indent)
	if err != nil {
		return stdjson.MarshalIndent(v, prefix, indent)
	}
	return data, nil
}

// Valid reports whether data is a valid JSON encoding without copying data.
func Valid(data []byte) bool {
	return stdjson.Valid(data)
}

// Compact appends to dst the JSON-encoded src with insignificant space elided.
func Compact(dst *bytes.Buffer, src []byte) error {
	return stdjson.Compact(dst, src)
}

// Indent appends to dst an indented form of the JSON-encoded src.
func Indent(dst *bytes.Buffer, src []byte, prefix, indent string) error {
	return stdjson.Indent(dst, src, prefix, indent)
}

// HTMLEscape appends to dst the JSON-encoded src with HTML-unsafe runes escaped.
func HTMLEscape(dst *bytes.Buffer, src []byte) {
	goccy.HTMLEscape(dst, src)
}

// NewDecoder returns a streaming JSON decoder reading from r.
func NewDecoder(r io.Reader) *Decoder {
	return stdjson.NewDecoder(r)
}

// NewEncoder returns a streaming JSON encoder writing to w.
func NewEncoder(w io.Writer) *Encoder {
	return stdjson.NewEncoder(w)
}
