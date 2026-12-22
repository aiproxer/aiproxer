package openresponses

import (
	"bytes"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// isRedactedThinkingEnvelope reports whether opaque bytes are one
// complete Anthropic redacted_thinking envelope. Anthropic Messages and
// Bedrock Converse emit each redacted block as a single complete
// EventReasoningOpaqueDelta, unlike fragmented opaque streams.
func isRedactedThinkingEnvelope(opaque []byte) bool {
	// Fragment chunks are not JSON objects: reject them by framing
	// instead of paying a codec decode that fails twice (goccy, then
	// the stdlib fallback). A complete envelope is one JSON object,
	// so the framing check has no false negatives.
	trimmed := bytes.TrimSpace(opaque)
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return false
	}
	var envelope struct {
		Type string `json:"type"`
	}
	return jsoncodec.Unmarshal(trimmed, &envelope) == nil && envelope.Type == "redacted_thinking"
}
