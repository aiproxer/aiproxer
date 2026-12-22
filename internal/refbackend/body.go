package refbackend

import (
	"bytes"
	"encoding/json"
)

// IsJSONRequestObject reports whether body is exactly one JSON object.
// Reference backends that probe the raw body (stream flags, tool keys)
// must reject anything else with 400 instead of silently serving a
// zero-value request when the body is malformed.
func IsJSONRequestObject(body []byte) bool {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	return json.Valid(trimmed)
}
