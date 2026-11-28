package geminigenerate

import (
	"math"
	"strings"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// Google documents numeric budgets and per-model limits for Gemini 2.5.
// https://docs.cloud.google.com/gemini-enterprise-agent-platform/models/thinking
func thinkingBudget(model string, thinking *aipapi.ThinkingControl) (int32, bool) {
	if thinking == nil || thinking.Display != "" {
		return 0, false
	}
	var minBudget, maxBudget int64
	var canDisable bool
	switch strings.TrimPrefix(model, "models/") {
	case "gemini-2.5-flash":
		minBudget, maxBudget, canDisable = 1, 24576, true
	case "gemini-2.5-flash-lite":
		minBudget, maxBudget, canDisable = 512, 24576, true
	case "gemini-2.5-pro":
		minBudget, maxBudget = 128, 32768
	default:
		return 0, false
	}
	switch thinking.Mode {
	case aipapi.ThinkingDisabled:
		return 0, canDisable
	case aipapi.ThinkingAdaptive:
		return -1, true
	case aipapi.ThinkingEnabled:
		if thinking.BudgetTokens >= minBudget && thinking.BudgetTokens <= maxBudget {
			return int32(thinking.BudgetTokens), true
		}
	}
	return 0, false
}

func generationSeed(seed *int64) *int32 {
	if seed == nil || *seed < math.MinInt32 || *seed > math.MaxInt32 {
		return nil
	}
	return new(int32(*seed))
}
