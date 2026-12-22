package anthropicmessages

import (
	"strings"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// ModelCapabilities returns negotiated backend caps for a resolved Anthropic model id.
// Rules are intentionally small; expand as catalog data grows.
func ModelCapabilities(model string) aipapi.BackendCaps {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return defaultBackendCaps()
	}
	// Legacy Claude 2 / Instant surfaces had weaker parallel tool-call ergonomics.
	if strings.Contains(m, "claude-2") || strings.Contains(m, "claude-v2") || strings.Contains(m, "claude-instant-1") {
		out := aipapi.NewBackendCaps()
		for c := range defaultBackendCaps() {
			if c == aipapi.CapabilityParallelToolCalls {
				continue
			}
			out[c] = struct{}{}
		}
		delete(out, aipapi.CapabilityReasoningReplay)
		return out
	}
	// Pre-thinking Claude 3 / 3.5 ids have no extended-thinking surface
	// (it arrived with Claude 3.7 Sonnet) and cannot honor reasoning
	// replay; admission degrades history explicitly instead.
	if anthropicPreThinkingModel(m) {
		out := defaultBackendCaps()
		delete(out, aipapi.CapabilityReasoningReplay)
		return out
	}
	return defaultBackendCaps()
}

// anthropicPreThinkingModel reports whether the (lowercased) model id
// belongs to a family with no extended-thinking surface: legacy Claude 2
// generation ids and Claude 3 / 3.5 ids. Extended thinking arrived with
// Claude 3.7 Sonnet, so earlier ids must not claim reasoning replay.
func anthropicPreThinkingModel(m string) bool {
	if strings.Contains(m, "claude-2") || strings.Contains(m, "claude-v2") || strings.Contains(m, "claude-instant-1") {
		return true
	}
	return strings.Contains(m, "claude-3-sonnet") ||
		strings.Contains(m, "claude-3-opus") ||
		strings.Contains(m, "claude-3-haiku") ||
		strings.Contains(m, "claude-3-5")
}
