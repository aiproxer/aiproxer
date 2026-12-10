package openailegacy

import (
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/toolprovenance"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
)

// The capture already validated the full original body. Keep that body immutable
// for byte verification/staging; only the controls envelope omits the array.
func capturedChatEnvelope(body []byte, opts DecodeOptions, prefix *prefixreuse.VerifiedPrefix) ([]byte, bool) {
	if !chatPrefixCompatible(prefix) || prefix.SourceCount != len(opts.historyItems) || len(prefix.Items) > len(opts.historyItems) {
		return body, false
	}
	return spannedChatEnvelope(body, opts)
}

// spannedChatEnvelope replaces the capture-spanned messages array with an
// empty one so the controls decode does not copy every message twice (once
// as wire RawMessages, once as the raw-body map values). The caller slices
// each message from the validated body for the duration of the decode and
// the message parsers copy every retained string or raw part out, so no
// decoded value aliases the body.
func spannedChatEnvelope(body []byte, opts DecodeOptions) ([]byte, bool) {
	if len(opts.historyItems) == 0 {
		return body, false
	}
	span := opts.historySpan
	end, err := span.End()
	if err != nil || span.Offset < 0 || span.Length < 2 || end > int64(len(body)) || body[span.Offset] != '[' || body[end-1] != ']' {
		return body, false
	}
	last := span.Offset + 1
	for _, item := range opts.historyItems {
		next, err := item.End()
		if err != nil || item.Offset < last || item.Length <= 0 || next > end-1 {
			return body, false
		}
		last = next
	}
	size := len(body) - int(span.Length) + 2
	// Do not add a large controls copy when history cannot pay for it.
	if int64(size) > span.Length {
		return body, false
	}
	controls := make([]byte, size)
	start := int(span.Offset)
	copy(controls, body[:start])
	controls[start], controls[start+1] = '[', ']'
	copy(controls[start+2:], body[end:])
	return controls, true
}

// DecodeChatRequestResume decodes a Chat Completions request reusing any
// verified prefix items and parsing all outer fields and suffix messages via
// the existing decoder. Falls back to cold decode if the prefix is
// unavailable, the source count mismatches, or the prefix is empty. Without the
// HTTP capture receipt it retains full envelope decoding for compatibility.
//
// Returns the decoded chat, all source-indexed DecodedItems for staging (one
// entry per raw message in source order, including omitted items), and any
// error. Items is nil on decode error.
func DecodeChatRequestResume(body []byte, opts DecodeOptions, prefix prefixreuse.VerifiedPrefix) (*DecodedChat, []prefixreuse.DecodedItem, error) {
	return decodeChatRequest(body, opts, &prefix, func() bool { return toolprovenance.ValidCarrier(body) })
}
