package aipapi

import (
	"strings"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// GeminiSyntheticToolIDPrefixExtension identifies the proxy-generated tool ID namespace carried in Gemini calls.
const GeminiSyntheticToolIDPrefixExtension = "aip.internal.gemini.synthetic_tool_id_prefix.v1"

func isProxyInternalExtensionKey(key string) bool {
	key = strings.TrimSpace(key)
	return strings.HasPrefix(key, "aip.")
}

// isFrontendWireMetadataExtensionKey reports extension keys stored by frontends for
// encode/decode round-trip only. They must not drive protocol requirement admission.
func isFrontendWireMetadataExtensionKey(key string) bool {
	key = strings.TrimSpace(key)
	switch key {
	case "openairesponses.model", "openailegacy.model", "gemini.model", "anthropic.model",
		"openailegacy.stream_options":
		return true
	}
	return strings.HasPrefix(key, "nvidia.extra_body.") || strings.HasPrefix(key, "openrouter.")
}

// IsInternalExtensionKey reports whether an Extensions key is a
// proxy-internal carrier rather than a literal wire passthrough field:
// either a key in the reserved "aip." namespace (set only by proxy code)
// or a frontend wire-metadata key (model hints, stream options, and the
// openrouter./nvidia.extra_body. carrier namespaces) that adapters
// consume. Internal carriers must never surface as literal wire keys on
// another protocol, so outbound encoders merging passthrough extensions
// suppress them with this predicate.
func IsInternalExtensionKey(key string) bool {
	return isProxyInternalExtensionKey(key) || isFrontendWireMetadataExtensionKey(key)
}

func isNonProtocolExtensionKey(key string) bool {
	return IsInternalExtensionKey(key)
}

func nonInternalExtensionKeys(extensions map[string]jsoncodec.RawMessage) []string {
	if len(extensions) == 0 {
		return nil
	}
	keys := make([]string, 0, len(extensions))
	for key := range extensions {
		if isNonProtocolExtensionKey(key) {
			continue
		}
		keys = append(keys, key)
	}
	return keys
}
