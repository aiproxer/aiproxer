package geminigenerate

import (
	"strings"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// ModelCapabilities returns negotiated backend caps for a resolved Gemini model id.
func ModelCapabilities(model string) aipapi.BackendCaps {
	m := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(model)), "models/")
	if i := strings.Index(m, "gemini-"); i > 0 {
		m = m[i:]
	}
	if m == "" {
		return defaultBackendCaps()
	}
	out := aipapi.NewBackendCaps()
	for c := range defaultBackendCaps() {
		out[c] = struct{}{}
	}
	// Early Gemini 1.0 Pro text models were not multimodal on the same surface as 1.5+.
	if strings.Contains(m, "gemini-1.0-pro") && !strings.Contains(m, "vision") {
		delete(out, aipapi.CapabilityVision)
		delete(out, aipapi.CapabilityDocuments)
	}
	// Thought signatures are a thinking-model surface (Gemini 2.5+ GA and the
	// separate 2.0 Flash Thinking experiment; cf. thinkingBudget's supported
	// set). Pre-thinking families (Gemini 1.x and non-thinking 2.0 Flash)
	// must not claim reasoning replay they cannot honor losslessly:
	// admission degrades thought history explicitly instead.
	if geminiPreThinkingModel(m) {
		delete(out, aipapi.CapabilityReasoningReplay)
	}
	return out
}

// geminiPreThinkingModel reports whether the (lowercased, prefix-trimmed)
// model id belongs to a family with no thinking/thoughtSignature surface.
func geminiPreThinkingModel(m string) bool {
	if strings.Contains(m, "gemini-1.0") || strings.Contains(m, "gemini-1.5") {
		return true
	}
	return strings.HasPrefix(m, "gemini-2.0-flash") && !strings.Contains(m, "thinking")
}
