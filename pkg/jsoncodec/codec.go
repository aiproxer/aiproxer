// Package jsoncodec centralizes JSON serialization. Bulk encoding and decoding
// use goccy; syntax validation and streaming retain encoding/json semantics.
package jsoncodec

import stdjson "encoding/json"

// Vocabulary and error types retain their standard-library identity.
type (
	RawMessage            = stdjson.RawMessage
	Number                = stdjson.Number
	Delim                 = stdjson.Delim
	Token                 = stdjson.Token
	Marshaler             = stdjson.Marshaler
	Unmarshaler           = stdjson.Unmarshaler
	Decoder               = stdjson.Decoder
	Encoder               = stdjson.Encoder
	SyntaxError           = stdjson.SyntaxError
	UnmarshalTypeError    = stdjson.UnmarshalTypeError
	InvalidUnmarshalError = stdjson.InvalidUnmarshalError
	MarshalerError        = stdjson.MarshalerError
	UnsupportedTypeError  = stdjson.UnsupportedTypeError
	UnsupportedValueError = stdjson.UnsupportedValueError
)
