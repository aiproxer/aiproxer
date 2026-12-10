package anthropic

import (
	"github.com/aiproxer/aiproxer/internal/core/jsonpresence"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

type wireThinking struct {
	Type         aipapi.ThinkingMode    `json:"type"`
	BudgetTokens *int64                 `json:"budget_tokens"`
	Display      aipapi.ThinkingDisplay `json:"display"`
}

func parseGenerationControls(w wireCreate, version string) (topK *int64, thinking *aipapi.ThinkingControl, err error) {
	if version == "2026-10-21" && len(w.TopK) > 0 {
		return nil, nil, frontendpipe.DecodeFieldError("anthropic: top_k was removed in API version 2026-10-21")
	}
	if jsonpresence.IsPresentNonNullJSON(w.TopK) {
		var value int64
		if err := jsoncodec.UnmarshalValidated(w.TopK, &value); err != nil || value < 0 {
			return nil, nil, frontendpipe.DecodeFieldError("anthropic: top_k must be a non-negative integer")
		}
		topK = &value
	}
	if w.Thinking == nil {
		return topK, nil, nil
	}
	thinking = &aipapi.ThinkingControl{Mode: w.Thinking.Type, Display: w.Thinking.Display}
	if w.Thinking.BudgetTokens != nil {
		if thinking.Mode != aipapi.ThinkingEnabled {
			return nil, nil, frontendpipe.DecodeFieldError("anthropic: thinking.budget_tokens requires enabled thinking")
		}
		thinking.BudgetTokens = *w.Thinking.BudgetTokens
	}
	if thinking.Mode == aipapi.ThinkingEnabled && thinking.BudgetTokens < 1024 {
		return nil, nil, frontendpipe.DecodeFieldError("anthropic: thinking.budget_tokens must be at least 1024 when thinking is enabled")
	}
	if err := thinking.Validate(); err != nil {
		return nil, nil, frontendpipe.DecodeFieldError(err.Error())
	}
	return topK, thinking, nil
}
