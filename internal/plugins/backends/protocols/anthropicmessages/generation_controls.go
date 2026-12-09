package anthropicmessages

import (
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func generationControlSupport(cfg Config, model string, call aipapi.Call) execbackend.GenerationControlSupport {
	o := call.Options
	support := execbackend.GenerationControlSupport{
		StopSequences:         true,
		TopK:                  true,
		Thinking:              true,
		AnthropicOutputFormat: cfg.ForwardOutputFormat,
	}
	if o.Thinking != nil && o.Thinking.Mode == aipapi.ThinkingEnabled {
		support.Thinking = o.Thinking.BudgetTokens < maxTokensForCall(o)
	}
	if strings.TrimRight(cfg.BaseURL, "/") != "https://api.anthropic.com" || cfg.CompatibleModeAuth {
		return support
	}
	model = strings.TrimPrefix(strings.ToLower(model), "anthropic/")
	isModel := func(names ...string) bool {
		for _, name := range names {
			if model == name || strings.HasPrefix(model, name+"-") {
				return true
			}
		}
		return false
	}
	alwaysThinking := isModel("claude-fable-5", "claude-mythos-5", "claude-mythos-preview", "claude-opus-5-5")
	adaptiveOnly := alwaysThinking && !isModel("claude-mythos-preview") ||
		isModel("claude-opus-4-7", "claude-opus-4-8", "claude-opus-5", "claude-sonnet-5", "claude-haiku-5-5")
	// First-party sampling restrictions also apply on the SDK's legacy
	// API version. https://platform.claude.com/docs/en/build-with-claude/thinking
	defaultSamplingOnly := adaptiveOnly || alwaysThinking
	support.TopK = !defaultSamplingOnly
	if o.Thinking == nil {
		return support
	}
	switch o.Thinking.Mode {
	case aipapi.ThinkingEnabled:
		forcedTool := !cfg.OmitToolChoice && len(call.Tools) > 0 &&
			(call.ToolChoice.Mode == aipapi.ToolChoiceAny || call.ToolChoice.Mode == aipapi.ToolChoiceRequired)
		support.Thinking = support.Thinking && !adaptiveOnly && !forcedTool
	case aipapi.ThinkingAdaptive:
		support.Thinking = adaptiveOnly || isModel("claude-mythos-preview", "claude-opus-4-6", "claude-sonnet-4-6")
	case aipapi.ThinkingDisabled:
		support.Thinking = !alwaysThinking && !isModel("claude-sonnet-5-5") &&
			(!isModel("claude-opus-5") || (o.ReasoningEffort != "xhigh" && o.ReasoningEffort != "max"))
	case aipapi.ThinkingBetweenTools:
		support.Thinking = isModel("claude-sonnet-5-5") && o.ReasoningEffort != "xhigh" && o.ReasoningEffort != "max"
	}
	if support.Thinking && o.Thinking.Mode != aipapi.ThinkingDisabled {
		if defaultSamplingOnly {
			// Legacy Messages accepts explicit sampling defaults on newer models.
			support.Thinking = (o.Temperature == nil || *o.Temperature == 1) &&
				(o.TopP == nil || *o.TopP == 0.99) && (o.Temperature == nil || o.TopP == nil)
		} else {
			support.Thinking = o.Temperature == nil && (o.TopP == nil || *o.TopP >= 0.95)
		}
		if support.Thinking {
			support.TopK = false
		}
	}
	return support
}
