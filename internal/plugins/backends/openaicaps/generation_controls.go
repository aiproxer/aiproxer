package openaicaps

import (
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// ChatGenerationControlSupport describes the compatible Chat request shape and
// the explicit stop exceptions in the OpenAI Chat Completions reference.
// https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create
func ChatGenerationControlSupport(model string, o aipapi.GenerationOptions) execbackend.GenerationControlSupport {
	support := ResponsesGenerationControlSupport(model, o)
	support.Seed = true
	support.PresencePenalty = true
	support.FrequencyPenalty = true
	support.LogitBias = true
	support.MessageNames = true
	native := strings.TrimPrefix(model, "openai/")
	support.StopSequences = len(o.StopSequences) >= 1 && len(o.StopSequences) <= 4 &&
		native != "o3" && native != "o4-mini" &&
		!strings.HasPrefix(native, "o3-") && !strings.HasPrefix(native, "o4-mini-")
	return support
}

// ResponsesGenerationControlSupport adapts thinking only for models with
// documented effort values. The qualitative substitute does not inherit an
// Anthropic token budget.
// https://developers.openai.com/api/docs/guides/reasoning
// https://developers.openai.com/api/docs/models/gpt-5.4-mini
func ResponsesGenerationControlSupport(model string, o aipapi.GenerationOptions) execbackend.GenerationControlSupport {
	if o.Thinking == nil || o.Thinking.Display != "" {
		return execbackend.GenerationControlSupport{}
	}
	model = strings.TrimPrefix(model, "openai/")
	var disabled bool
	switch model {
	case "gpt-6.2-sol", "gpt-6.2-astra", "gpt-6.1-sol", "gpt-6-astra":
	case "gpt-6.1-terra", "gpt-6-luna", "gpt-5.4-mini", "gpt-5.4-mini-2026-03-17":
		disabled = true
	default:
		return execbackend.GenerationControlSupport{}
	}
	switch o.Thinking.Mode {
	case aipapi.ThinkingDisabled:
		if disabled && (o.ReasoningEffort == "" || o.ReasoningEffort == "none") {
			return execbackend.GenerationControlSupport{ThinkingEffort: "none", ThinkingEffortExact: true}
		}
	case aipapi.ThinkingEnabled:
		if o.ReasoningEffort == "" {
			return execbackend.GenerationControlSupport{ThinkingEffort: "low"}
		}
	case aipapi.ThinkingAdaptive:
		if o.ReasoningEffort == "" {
			return execbackend.GenerationControlSupport{ThinkingEffort: "medium"}
		}
	}
	return execbackend.GenerationControlSupport{}
}

// SupportsChatLogprobs recognizes the documented reasoning-effort restrictions.
// GPT-6.2 retains the existing adapter admission check for supplied fields.
// https://developers.openai.com/api/docs/guides/latest-model?model=gpt-5.4
func SupportsChatLogprobs(model, effort string) bool {
	model = strings.TrimPrefix(model, "openai/")
	for _, prefix := range []string{"gpt-5.2", "gpt-5.4"} {
		if model == prefix || strings.HasPrefix(model, prefix+"-") {
			return effort == "" || effort == "none"
		}
	}
	for _, unsupported := range []string{"gpt-5", "gpt-5-mini", "gpt-5-nano"} {
		if model == unsupported || strings.HasPrefix(model, unsupported+"-202") {
			return false
		}
	}
	return true
}
