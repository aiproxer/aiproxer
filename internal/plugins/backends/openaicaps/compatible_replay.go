package openaicaps

import (
	"maps"
	"slices"
	"strings"

	"github.com/aiproxer/aiproxer/internal/plugins/features/reasoningpreservation/reasoningreplay"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/chatreasoning"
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

// ChatReplaySupportForCall narrows a Chat replay declaration for one
// call: the plaintext-bridgeable foreign dialects (Responses,
// OpenResponses, Anthropic thinking) are claimed only when every
// reasoning part in the call is bridgeable by the shared converter
// (chatreasoning.BridgeReasoningCallToChat) — plaintext present in
// summary, content, or Text without a signature, non-null encrypted
// capsule, or distinct second verbatim carrier, with the bridged
// total inside the existing per-call cap. Any unbridgeable part
// (encrypted-only, capsule-bearing, signed, redacted,
// whitespace-only) withholds every bridged dialect claim so
// admission degrades explicitly instead of admitting losslessly
// and failing mid-attempt (#3402). The native chat dialect claim
// is normally untouched: the chat encoder handles it natively.
// One further exception: a native chat-dialect part carrying a
// capsule payload (signature, non-null encrypted content, opaque)
// withholds the native claim, because the encoder emits only its
// Text and would drop the capsule under a lossless verdict.
// Reasoning located where the Chat encoder has no
// reasoning_content slot (tool-result parts, Instructions,
// non-assistant items) is the strongest case: the encoder rejects
// or drops it in every dialect, so such a call narrows to empty
// support outright, withholding the native claim too.
func ChatReplaySupportForCall(call aipapi.Call, support aipapi.ReasoningReplaySupport) aipapi.ReasoningReplaySupport {
	if len(support.Dialects) == 0 {
		return support
	}
	outsideSlot, bridgeable, nativeCapsule := chatreasoning.ClassifyReasoningForChat(call)
	if outsideSlot {
		return aipapi.ReasoningReplaySupport{}
	}
	isBridgeable := func(d aipapi.ReasoningDialect) bool {
		return chatreasoning.IsBridgeableDialect(d)
	}
	if !nativeCapsule && !slices.ContainsFunc(support.Dialects, isBridgeable) {
		return support
	}
	filtered := slices.DeleteFunc(slices.Clone(support.Dialects), func(d aipapi.ReasoningDialect) bool {
		if nativeCapsule && aipapi.NormalizeReasoningDialect(d) == aipapi.ReasoningDialectOpenAIChatTextV1 {
			return true
		}
		return !bridgeable && isBridgeable(d)
	})
	if len(filtered) == len(support.Dialects) {
		return support
	}
	return aipapi.ReasoningReplaySupport{Dialects: filtered}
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
		// The catalog gate above is the eligibility decision for every
		// dialect below: the native chat dialect plus the dialects the
		// chat encoder bridges from plaintext (#3402). Per-call
		// narrowing (ChatReplaySupportForCall) withholds the bridged
		// dialects whenever a specific call carries an unbridgeable
		// part, so the static declaration never claims a dialect the
		// encoder would drop or fail on for that call.
		return aipapi.ReasoningReplaySupport{
			Dialects: append([]aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenAIChatTextV1}, chatreasoning.BridgeableDialects()...),
		}
	}
}
