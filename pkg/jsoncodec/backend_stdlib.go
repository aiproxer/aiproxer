//go:build jsoncodec_stdlib

package jsoncodec

import (
	"bytes"
	stdjson "encoding/json"
	"io"
)

// Unmarshal parses JSON-encoded data and stores the result in v.
func Unmarshal(data []byte, v any) error {
	return stdjson.Unmarshal(data, v)
}

// UnmarshalValidated decodes JSON using the standard-library control.
func UnmarshalValidated(data []byte, v any) error {
	return stdjson.Unmarshal(data, v)
}

// Eligible always reports false: the stdlib control backend has no fast path.
func Eligible(v any) bool { return false }

// Marshal returns the JSON encoding of v.
func Marshal(v any) ([]byte, error) {
	return stdjson.Marshal(v)
}

// MarshalIndent is like Marshal but applies Indent to format the output.
func MarshalIndent(v any, prefix, indent string) ([]byte, error) {
	return stdjson.MarshalIndent(v, prefix, indent)
}

// Valid reports whether data is a valid JSON encoding.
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
	stdjson.HTMLEscape(dst, src)
}

// NewDecoder returns a streaming JSON decoder reading from r.
func NewDecoder(r io.Reader) *Decoder {
	return stdjson.NewDecoder(r)
}

// NewEncoder returns a streaming JSON encoder writing to w.
func NewEncoder(w io.Writer) *Encoder {
	return stdjson.NewEncoder(w)
}
