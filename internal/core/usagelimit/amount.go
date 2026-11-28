package usagelimit

import (
	"fmt"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type AmountUnit string

const (
	AmountUnitRequests         AmountUnit = "requests"
	AmountUnitInputTokens      AmountUnit = "input_tokens"
	AmountUnitOutputTokens     AmountUnit = "output_tokens"
	AmountUnitCacheReadTokens  AmountUnit = "cache_read_tokens"
	AmountUnitCacheWriteTokens AmountUnit = "cache_write_tokens"
	AmountUnitReasoningTokens  AmountUnit = "reasoning_tokens"
	AmountUnitTotalTokens      AmountUnit = "total_tokens"
)

func (u AmountUnit) IsKnown() bool {
	switch u {
	case AmountUnitRequests, AmountUnitInputTokens, AmountUnitOutputTokens, AmountUnitCacheReadTokens,
		AmountUnitCacheWriteTokens, AmountUnitReasoningTokens, AmountUnitTotalTokens:
		return true
	default:
		return false
	}
}

type Amount struct {
	Unit  AmountUnit
	Value int64
}

// PreflightUsage carries per-unit pre-backend estimates used during admission
// when configured rules enforce dimensions other than input tokens.
type PreflightUsage struct {
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	ReasoningTokens  int64
	TotalTokens      int64
	// TotalTokensPresent distinguishes an authoritative total (including explicit
	// zero) from an omitted total that may be inferred via the inclusion schema.
	TotalTokensPresent bool
	// InputTokensUnavailable marks the ingress input count as unknown: the
	// quantity could not be measured (unsupported part, wall-clock budget) and
	// the zero InputTokens value is absence, not evidence. It is opt-in so the
	// zero value keeps the historical "measured, possibly zero" meaning.
	InputTokensUnavailable bool
	// ObservedUnits is set for final usage; nil keeps admission estimate semantics.
	ObservedUnits *aipapi.UsagePresence
}

func (p PreflightUsage) AmountForUnit(unit AmountUnit) (Amount, bool) {
	presence := p.ObservedUnits
	switch unit {
	case AmountUnitInputTokens:
		if p.InputTokensUnavailable || (presence != nil && !presence.InputTokens) {
			return Amount{}, false
		}
		return Amount{Unit: unit, Value: p.InputTokens}, true
	case AmountUnitOutputTokens:
		if presence != nil && !presence.OutputTokens {
			return Amount{}, false
		}
		output := max(p.OutputTokens, 0)
		return Amount{Unit: unit, Value: output}, true
	case AmountUnitCacheReadTokens:
		if presence != nil && !presence.CacheReadTokens {
			return Amount{}, false
		}
		return Amount{Unit: unit, Value: p.CacheReadTokens}, true
	case AmountUnitCacheWriteTokens:
		if presence != nil && !presence.CacheWriteTokens {
			return Amount{}, false
		}
		return Amount{Unit: unit, Value: p.CacheWriteTokens}, true
	case AmountUnitReasoningTokens:
		if presence != nil && !presence.ReasoningTokens {
			return Amount{}, false
		}
		return Amount{Unit: unit, Value: p.ReasoningTokens}, true
	case AmountUnitTotalTokens:
		if p.TotalTokensPresent {
			return Amount{Unit: unit, Value: p.TotalTokens}, true
		}
		if p.InputTokensUnavailable || (presence != nil && (!presence.InputTokens || !presence.OutputTokens)) {
			// A total inferred from an unknown input would present missing
			// evidence as a measured number.
			return Amount{}, false
		}
		// Default inclusion schema: cache ⊂ input, reasoning ⊂ output.
		// Infer total = input + output without re-adding subcomponents.
		return Amount{Unit: unit, Value: p.InputTokens + p.OutputTokens}, true
	default:
		return Amount{}, false
	}
}

func (a Amount) String() string {
	return fmt.Sprintf("%d %s", a.Value, a.Unit)
}
