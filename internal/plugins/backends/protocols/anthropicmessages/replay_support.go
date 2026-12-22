package anthropicmessages

import (
	"slices"
	"strings"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// ReplaySupport is the static historical-reasoning dialect profile for Anthropic Messages.
func ReplaySupport() aipapi.ReasoningReplaySupport {
	return aipapi.ReasoningReplaySupport{
		Dialects: []aipapi.ReasoningDialect{
			aipapi.ReasoningDialectAnthropicThinkingV1,
			aipapi.ReasoningDialectAnthropicRedactedThinkingV1,
		},
	}
}

// ModelReplaySupport is the per-candidate replay declaration: a
// pre-thinking model (see anthropicPreThinkingModel) declares no dialects,
// so admission degrades reasoning history explicitly and direct encoder
// callers fail closed at projection instead of emitting thinking blocks
// the model cannot honor. Every other model gets the static profile
// (ReplaySupport), narrowed per call: the anthropic.thinking.v1 dialect
// is withheld when the call carries any unsigned anthropic-thinking part,
// so admission degrades it explicitly (per-attempt strip under log_skip,
// candidate excluded under reject) instead of sending a block Anthropic
// Messages rejects with HTTP 400.
//
// Unsigned means the stored Signature is empty after strings.TrimSpace
// (see isUnsignedAnthropicThinking): LiteLLM's is_unsignable_thinking_block
// treats a null/empty/missing signature as rejected by Anthropic, while a
// signed block is kept whatever its text (display: omitted returns signed
// blocks with empty thinking). Signature-only parts (empty Text, signed)
// therefore stay declarable, and the redacted_thinking claim is
// independent and unchanged: redacted blocks carry no signature and are
// always kept.
//
// CapabilityReasoningReplay stays in the static model caps
// (ModelCapabilities) for thinking-capable models, mirroring openaicaps:
// ResolveCaps derives the claim from the static support while per-call
// narrowing lives only here; pre-thinking models lose the claim in
// ModelCapabilities and declare no dialects via ModelReplaySupport. The
// dialect obligation still gates admission: legacy projection checks the
// narrowed replay dialects and requirements matching requires the withheld
// dialect, so a caps claim cannot admit unsigned thinking losslessly.
func ModelReplaySupport(model string, call aipapi.Call) aipapi.ReasoningReplaySupport {
	if anthropicPreThinkingModel(strings.ToLower(strings.TrimSpace(model))) {
		return aipapi.ReasoningReplaySupport{}
	}
	support := ReplaySupport()
	if !callHasUnsignedAnthropicThinking(call) {
		return support
	}
	// ReplaySupport constructs a fresh slice per call, so narrowing it in
	// place cannot mutate a caller's declaration.
	support.Dialects = slices.DeleteFunc(support.Dialects, func(d aipapi.ReasoningDialect) bool {
		return aipapi.NormalizeReasoningDialect(d) == aipapi.ReasoningDialectAnthropicThinkingV1
	})
	return support
}

// isUnsignedAnthropicThinking reports whether rp is an anthropic.thinking.v1
// part whose stored signature is empty after trimming. A whitespace-padded
// non-empty signature counts as signed and is preserved byte-exact by the
// encoder; only trim-empty signatures are unsigned.
func isUnsignedAnthropicThinking(rp *aipapi.ReasoningPart) bool {
	return rp != nil &&
		aipapi.NormalizeReasoningDialect(rp.Dialect) == aipapi.ReasoningDialectAnthropicThinkingV1 &&
		strings.TrimSpace(rp.Signature) == ""
}

func callHasUnsignedAnthropicThinking(call aipapi.Call) bool {
	for _, item := range aipapi.NormalizedItems(call) {
		if item.Reasoning != nil && isUnsignedAnthropicThinking(item.Reasoning.Reasoning) {
			return true
		}
		for _, cp := range item.Content {
			if cp.Kind == aipapi.ContentPartReasoning && isUnsignedAnthropicThinking(cp.Reasoning) {
				return true
			}
		}
		if item.ToolResult != nil {
			for _, cp := range item.ToolResult.Parts {
				if cp.Kind == aipapi.ContentPartReasoning && isUnsignedAnthropicThinking(cp.Reasoning) {
					return true
				}
			}
		}
	}
	return false
}
