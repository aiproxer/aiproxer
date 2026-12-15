package openaicaps

import (
	"maps"
	"slices"
	"strings"

	"github.com/aiproxer/aiproxer/internal/plugins/features/reasoningpreservation/reasoningreplay"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/openairesponsesitem"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

const (
	FlavorChat      = "chat"
	FlavorResponses = "responses"
)

func CompatibleReplayEligible(model string, backendPrefixes []string) bool {
	return reasoningreplay.Eligible(model, backendPrefixes)
}

// ForHostedModelCompatibleReplay returns the hosted caps for model,
// adding CapabilityReasoningReplay exactly when
// ResolveCompatibleReplaySupport declares a dialect for the flavor:
// the Responses flavor carries reasoning history as standard reasoning
// input items, so it claims replay for any model (#2886); the chat
// flavor keeps the automatic catalog gate because chat reasoning
// carriers are provider-specific.
func ForHostedModelCompatibleReplay(flavor, model string, backendPrefixes []string) aipapi.BackendCaps {
	caps := ForHostedModel(model)
	if len(ResolveCompatibleReplaySupport(flavor, model, backendPrefixes).Dialects) == 0 {
		return caps
	}
	out := maps.Clone(caps)
	out[aipapi.CapabilityReasoningReplay] = struct{}{}
	return out
}

// ResponsesReplaySupportForCall narrows a Responses replay
// declaration for one call: the openresponses dialect is claimed
// only when every openresponses-dialect reasoning part in the call
// is bridgeable by the shared backend converter
// (openairesponsesitem.BridgeOpenResponsesReasoningPart) — identity
// present and consistent, no signature, no opaque payload,
// canonizable exact fields. Unbridgeable parts (ID-less, signed,
// opaque-bearing) withhold the dialect claim so admission degrades
// them explicitly instead of admitting losslessly and failing
// mid-attempt (#2886).
func ResponsesReplaySupportForCall(call aipapi.Call, support aipapi.ReasoningReplaySupport) aipapi.ReasoningReplaySupport {
	if !slices.ContainsFunc(support.Dialects, func(d aipapi.ReasoningDialect) bool {
		return aipapi.NormalizeReasoningDialect(d) == aipapi.ReasoningDialectOpenResponsesItemV1
	}) {
		return support
	}
	if !callHasUnbridgeableOpenResponsesReasoning(call) {
		return support
	}
	out := aipapi.ReasoningReplaySupport{Dialects: slices.DeleteFunc(slices.Clone(support.Dialects), func(d aipapi.ReasoningDialect) bool {
		return aipapi.NormalizeReasoningDialect(d) == aipapi.ReasoningDialectOpenResponsesItemV1
	})}
	return out
}

// callHasUnbridgeableOpenResponsesReasoning reports whether execution would
// reject any openresponses-dialect reasoning part. It runs the same
// read-only call-level eligibility check the backend bridge enforces, so
// admission and execution share one eligibility definition and admission
// never claims a lossless dialect the backend would drop or fail on —
// without deep-cloning a call it discards. (Calls are item-authoritative
// since the wire-clean-break deleted the public legacy Messages
// authority.)
func callHasUnbridgeableOpenResponsesReasoning(call aipapi.Call) bool {
	return !openairesponsesitem.CanBridgeOpenResponsesReasoningCall(call)
}

func ResolveCompatibleReplaySupport(flavor, model string, backendPrefixes []string) aipapi.ReasoningReplaySupport {
	switch strings.ToLower(strings.TrimSpace(flavor)) {
	case FlavorResponses:
		// Both exact-field dialects: this flavor's encoder bridges
		// openresponses-dialect history into Responses reasoning items
		// (#2886 cross-dialect bridge).
		return aipapi.ReasoningReplaySupport{
			Dialects: []aipapi.ReasoningDialect{
				aipapi.ReasoningDialectOpenAIResponsesItemV1,
				aipapi.ReasoningDialectOpenResponsesItemV1,
			},
		}
	default:
		if !CompatibleReplayEligible(model, backendPrefixes) {
			return aipapi.ReasoningReplaySupport{}
		}
		return aipapi.ReasoningReplaySupport{
			Dialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenAIChatTextV1},
		}
	}
}
