package geminigenerate

import (
	"slices"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// ReplaySupport is the static historical-reasoning dialect profile for Gemini generateContent.
func ReplaySupport() aipapi.ReasoningReplaySupport {
	return aipapi.ReasoningReplaySupport{
		Dialects: []aipapi.ReasoningDialect{
			aipapi.ReasoningDialectGeminiThoughtV1,
		},
	}
}

// GeminiThoughtReplaySupportForCall narrows the static gemini.thought.v1
// claim for one call: the dialect is withheld when any gemini thought part
// in the call carries a signature carrier the encoder would reject
// (geminiThoughtSignatureCarrierValid, the same predicate the encoder
// enforces), or when gemini reasoning rides in system instructions (the
// encoder refuses instruction reasoning; withdrawing the claim lets
// admission strip/reject it explicitly instead of admitting losslessly
// and failing mid-attempt).
func GeminiThoughtReplaySupportForCall(call aipapi.Call, support aipapi.ReasoningReplaySupport) aipapi.ReasoningReplaySupport {
	if !slices.ContainsFunc(support.Dialects, isGeminiThoughtDialect) {
		return support
	}
	if !callHasMalformedGeminiThoughtCarrier(call) && !callHasGeminiReasoningInInstructions(call) {
		return support
	}
	return aipapi.ReasoningReplaySupport{Dialects: slices.DeleteFunc(slices.Clone(support.Dialects), isGeminiThoughtDialect)}
}

func isGeminiThoughtDialect(d aipapi.ReasoningDialect) bool {
	return aipapi.NormalizeReasoningDialect(d) == aipapi.ReasoningDialectGeminiThoughtV1
}

// callHasMalformedGeminiThoughtCarrier walks every location a canonical
// reasoning part can ride into the encoder (reasoning items, message
// content parts, tool-result parts, and instruction parts — mirroring the
// shared bridge walk) and reports whether any gemini.thought.v1 part fails
// carrier validation.
func callHasMalformedGeminiThoughtCarrier(call aipapi.Call) bool {
	for i := range call.Items {
		item := &call.Items[i]
		if item.Kind == aipapi.ItemKindReasoning && item.Reasoning != nil &&
			malformedGeminiThoughtCarrier(item.Reasoning.Reasoning) {
			return true
		}
		for j := range item.Content {
			cp := &item.Content[j]
			if cp.Kind == aipapi.ContentPartReasoning && malformedGeminiThoughtCarrier(cp.Reasoning) {
				return true
			}
		}
		if item.ToolResult != nil {
			for j := range item.ToolResult.Parts {
				cp := &item.ToolResult.Parts[j]
				if cp.Kind == aipapi.ContentPartReasoning && malformedGeminiThoughtCarrier(cp.Reasoning) {
					return true
				}
			}
		}
	}
	for i := range call.Instructions {
		for j := range call.Instructions[i].Parts {
			p := &call.Instructions[i].Parts[j]
			if p.Kind == aipapi.PartReasoning && malformedGeminiThoughtCarrier(p.Reasoning) {
				return true
			}
		}
	}
	return false
}

// callHasGeminiReasoningInInstructions reports whether any instruction
// part is gemini.thought.v1 reasoning, which the encoder refuses
// (buildSystemInstruction): the claim must not admit it.
func callHasGeminiReasoningInInstructions(call aipapi.Call) bool {
	for i := range call.Instructions {
		for j := range call.Instructions[i].Parts {
			p := &call.Instructions[i].Parts[j]
			if p.Kind == aipapi.PartReasoning && p.Reasoning != nil && isGeminiThoughtDialect(p.Reasoning.Dialect) {
				return true
			}
		}
	}
	return false
}

func malformedGeminiThoughtCarrier(rp *aipapi.ReasoningPart) bool {
	if rp == nil || !isGeminiThoughtDialect(rp.Dialect) {
		return false
	}
	return !geminiThoughtSignatureCarrierValid(rp)
}
