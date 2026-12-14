package diag

import (
	"context"
	"log/slog"
)

// ProtocolDegradation describes one actual request-field loss using a closed
// set of label tuples.
type ProtocolDegradation uint8

const (
	DegradedResponsesStoreWithoutPrincipal ProtocolDegradation = iota + 1
	DegradedAnthropicTopK
	DegradedAnthropicAutomaticCacheControl
	DegradedAnthropicOrderedCacheBreakpoints
	DegradedOptionalClientTools
	DegradedAnthropicOutputFormat
	DegradedAnthropicPerMessageEffort
	DegradedAnthropicSystemClearAt
	DegradedAnthropicCacheBreakpointPlacement
	DegradedAnthropicStopSequences
	DegradedAnthropicThinking
	DegradedAnthropicThinkingToEffort
	DegradedResponsesCustomToolProjection
	DegradedResponsesCustomToolGrammar
	DegradedGeminiStopSequences
	DegradedChatStop
	DegradedChatSeed
	DegradedChatPresencePenalty
	DegradedChatFrequencyPenalty
	DegradedChatLogitBias
	DegradedChatSuffix
	DegradedChatMessageName
	DegradedResponsesTruncation
	DegradedResponsesClientMetadata
	DegradedResponsesEncryptedReasoning
	DegradedResponsesReasoningSummary
	DegradedResponsesPromptCacheKey
	DegradedResponsesReasoningReplay
	DegradedChatLogprobs
	DegradedChatTopLogprobs
	DegradedAnthropicToolStrictness
	DegradedResponsesStoreStatelessByDefault
	DegradedResponsesStoreNotForwarded
)

// Labels returns the bounded label tuple for this degradation.
func (d ProtocolDegradation) Labels() (field, protocol, reason, policy string, ok bool) {
	switch d {
	case DegradedResponsesClientMetadata:
		return "client_metadata", "openai-responses", "unsupported_field", "serve", true
	case DegradedResponsesEncryptedReasoning:
		return "include", "openai-responses", "unsupported_field", "serve", true
	case DegradedResponsesReasoningSummary:
		return "reasoning.summary", "openai-responses", "unsupported_field", "serve", true
	case DegradedResponsesReasoningReplay:
		return "output.reasoning", "openai-responses", "unreplayable_reasoning", "serve", true
	case DegradedResponsesPromptCacheKey:
		return "prompt_cache_key", "openai-responses", "unsupported_field", "serve", true
	case DegradedResponsesTruncation:
		return "truncation", "openai-responses", "unsupported_field", "serve", true
	case DegradedResponsesStoreWithoutPrincipal:
		return "store", "openai-responses", "store_not_retained", "serve", true
	case DegradedResponsesStoreStatelessByDefault:
		return "store", "openai-responses", "stateless_by_default", "serve", true
	case DegradedResponsesStoreNotForwarded:
		return "store", "openai-responses", "store_not_forwarded", "serve", true
	case DegradedAnthropicTopK:
		return "top_k", "anthropic", "unsupported_field", "serve", true
	case DegradedAnthropicAutomaticCacheControl:
		return "cache_control", "anthropic", "automatic_cache_control_unsupported", "serve", true
	case DegradedAnthropicOrderedCacheBreakpoints:
		return "cache_control", "anthropic", "ordered_cache_breakpoints_unsupported", "serve", true
	case DegradedAnthropicStopSequences:
		return "stop_sequences", "anthropic", "unsupported_field", "serve", true
	case DegradedGeminiStopSequences:
		return "stopSequences", "gemini", "unsupported_field", "serve", true
	case DegradedAnthropicThinking:
		return "thinking", "anthropic", "unsupported_field", "serve", true
	case DegradedAnthropicThinkingToEffort:
		return "thinking", "anthropic", "thinking_mapped_to_effort", "serve", true
	case DegradedResponsesCustomToolProjection:
		return "tools", "openai-responses", "custom_tool_projected_to_function", "serve", true
	case DegradedResponsesCustomToolGrammar:
		return "tools", "openai-responses", "custom_tool_grammar_unenforced", "serve", true
	case DegradedOptionalClientTools:
		return "tools", "canonical", "optional_client_tools_ignored", "serve", true
	case DegradedAnthropicToolStrictness:
		return "tools.strict", "anthropic", "unsupported_tool_schema", "serve", true
	case DegradedAnthropicOutputFormat:
		return "output_config.format", "anthropic", "unsupported_field", "serve", true
	case DegradedAnthropicPerMessageEffort:
		return "messages.output_config.effort", "anthropic", "unsupported_field", "serve", true
	case DegradedAnthropicSystemClearAt:
		return "messages.clear_at", "anthropic", "unsupported_field", "serve", true
	case DegradedAnthropicCacheBreakpointPlacement:
		return "cache_control", "anthropic", "cache_breakpoint_unsupported_placement", "serve", true
	case DegradedChatLogprobs:
		return "logprobs", "openai-legacy", "unsupported_field", "serve", true
	case DegradedChatTopLogprobs:
		return "top_logprobs", "openai-legacy", "unsupported_field", "serve", true
	case DegradedChatStop:
		return "stop", "openai-legacy", "unsupported_field", "serve", true
	case DegradedChatSeed:
		return "seed", "openai-legacy", "unsupported_field", "serve", true
	case DegradedChatPresencePenalty:
		return "presence_penalty", "openai-legacy", "unsupported_field", "serve", true
	case DegradedChatFrequencyPenalty:
		return "frequency_penalty", "openai-legacy", "unsupported_field", "serve", true
	case DegradedChatLogitBias:
		return "logit_bias", "openai-legacy", "unsupported_field", "serve", true
	case DegradedChatSuffix:
		return "suffix", "openai-legacy", "unsupported_field", "serve", true
	case DegradedChatMessageName:
		return "messages.name", "openai-legacy", "unsupported_field", "serve", true
	default:
		return "", "", "", "", false
	}
}

// ProtocolDegradationObserver receives actual field losses.
type ProtocolDegradationObserver interface {
	ObserveProtocolDegradation(ProtocolDegradation)
}

// ReportProtocolDegradation logs a field loss and records it once with the
// optional observer. Call after applying the loss, including with metrics off.
func ReportProtocolDegradation(ctx context.Context, log *slog.Logger, observer ProtocolDegradationObserver, degradation ProtocolDegradation) {
	field, protocol, reason, policy, ok := degradation.Labels()
	if !ok {
		return
	}
	attrs := Attrs(ctx, AttrOpts{})
	attrs = append(attrs,
		slog.String("field", field),
		slog.String("protocol", protocol),
		slog.String("reason", reason),
		slog.String("policy", policy),
	)
	LoggerOrDefault(log).LogAttrs(ctx, slog.LevelWarn, "protocol_field_degraded", attrs...)
	if observer != nil {
		observer.ObserveProtocolDegradation(degradation)
	}
}
