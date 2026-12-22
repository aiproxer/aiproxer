package openaicaps_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/backends/openaicaps"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func chatBridgeCall(parts ...*aipapi.ReasoningPart) aipapi.Call {
	content := []aipapi.ContentPart{}
	for _, rp := range parts {
		content = append(content, aipapi.ContentPart{Kind: aipapi.ContentPartReasoning, Reasoning: rp})
	}
	content = append(content, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: "answer"})
	return aipapi.Call{Items: []aipapi.Item{{
		Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
		Content: content,
	}}}
}

func bridgeableResponsesPart() *aipapi.ReasoningPart {
	return &aipapi.ReasoningPart{
		Dialect:        aipapi.ReasoningDialectOpenAIResponsesItemV1,
		Text:           "plan",
		Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
		SummaryPresent: true,
	}
}

func encryptedOnlyPart() *aipapi.ReasoningPart {
	return &aipapi.ReasoningPart{
		Dialect:                 aipapi.ReasoningDialectOpenAIResponsesItemV1,
		EncryptedContent:        jsoncodec.RawMessage(`"cipher-blob"`),
		EncryptedContentPresent: true,
	}
}

// Claim: an eligible chat model declares the native chat dialect plus
// every plaintext-bridgeable dialect, and never a capsule dialect.
// Source: #3402 — declaration must cover what the chat encoder can
// bridge, gated by the existing catalog eligibility.
// Mutant: declare only chat (Pi history still stripped) or declare
// redacted_thinking (capsule claimed lossless) -> FAIL.
func TestResolveCompatibleReplaySupport_ChatDeclaresBridgeableDialects(t *testing.T) {
	t.Parallel()
	got := openaicaps.ResolveCompatibleReplaySupport(openaicaps.FlavorChat, "deepseek-r1", []string{"opencode-go"})
	for _, want := range []aipapi.ReasoningDialect{
		aipapi.ReasoningDialectOpenAIChatTextV1,
		aipapi.ReasoningDialectOpenAIResponsesItemV1,
		aipapi.ReasoningDialectOpenResponsesItemV1,
		aipapi.ReasoningDialectAnthropicThinkingV1,
	} {
		if !slices.Contains(got.Dialects, want) {
			t.Fatalf("eligible chat support must declare %q, got %v", want, got.Dialects)
		}
	}
	if slices.Contains(got.Dialects, aipapi.ReasoningDialectAnthropicRedactedThinkingV1) {
		t.Fatalf("chat support must never declare the redacted capsule dialect, got %v", got.Dialects)
	}
	// Eligibility gate stays: an ineligible model declares nothing.
	empty := openaicaps.ResolveCompatibleReplaySupport(openaicaps.FlavorChat, "gpt-5.6", []string{"opencode-go"})
	if len(empty.Dialects) != 0 {
		t.Fatalf("ineligible model must resolve empty chat support, got %v", empty.Dialects)
	}
}

// Claim: per-call narrowing keeps the bridged-dialect claim exactly
// when the shared converter can bridge every part in the call, and
// withholds every bridged dialect (keeping native chat) when one part
// is unbridgeable — admission never claims what execution would drop.
// Source: #3402 admission≡execution, mirroring ResponsesReplaySupportForCall.
// Mutant: static declaration only -> encrypted-only call is admitted
// losslessly then fails mid-attempt -> FAIL.
func TestChatReplaySupportForCall_BridgeableKeepsDialectsUnbridgeableWithholds(t *testing.T) {
	t.Parallel()
	support := openaicaps.ResolveCompatibleReplaySupport(openaicaps.FlavorChat, "deepseek-r1", []string{"opencode-go"})

	bridgeable := openaicaps.ChatReplaySupportForCall(chatBridgeCall(bridgeableResponsesPart()), support)
	for _, want := range []aipapi.ReasoningDialect{
		aipapi.ReasoningDialectOpenAIResponsesItemV1,
		aipapi.ReasoningDialectOpenResponsesItemV1,
		aipapi.ReasoningDialectAnthropicThinkingV1,
	} {
		if !slices.Contains(bridgeable.Dialects, want) {
			t.Fatalf("bridgeable call must keep %q claim, got %v", want, bridgeable.Dialects)
		}
	}

	unbridgeable := openaicaps.ChatReplaySupportForCall(
		chatBridgeCall(bridgeableResponsesPart(), encryptedOnlyPart()), support)
	for _, d := range unbridgeable.Dialects {
		nd := aipapi.NormalizeReasoningDialect(d)
		if nd == aipapi.ReasoningDialectOpenAIResponsesItemV1 ||
			nd == aipapi.ReasoningDialectOpenResponsesItemV1 ||
			nd == aipapi.ReasoningDialectAnthropicThinkingV1 {
			t.Fatalf("call with an encrypted-only part must withhold bridged dialects, got %v", unbridgeable.Dialects)
		}
	}
	if !slices.Contains(unbridgeable.Dialects, aipapi.ReasoningDialectOpenAIChatTextV1) {
		t.Fatalf("native chat dialect claim must remain (encoder handles it natively), got %v", unbridgeable.Dialects)
	}
	// The input support value must not be mutated by narrowing.
	if !slices.Contains(support.Dialects, aipapi.ReasoningDialectOpenAIResponsesItemV1) {
		t.Fatalf("narrowing mutated the caller's support: %v", support.Dialects)
	}
}

// Claim: narrowing recognises bridged dialects under any spelling
// admission matching would normalise to them.
// Source: #3402, mirroring the #2886 non-normalised spelling guard.
// Mutant: exact-string matching for the early return -> a padded or
// capitalised spelling bypasses filtering -> FAIL.
func TestChatReplaySupportForCall_NonNormalizedDialectFiltered(t *testing.T) {
	t.Parallel()
	support := aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{
		aipapi.ReasoningDialectOpenAIChatTextV1,
		aipapi.ReasoningDialect(" OpenAI.Responses.Reasoning_Item.V1 "),
	}}
	call := chatBridgeCall(encryptedOnlyPart())
	got := openaicaps.ChatReplaySupportForCall(call, support)
	for _, d := range got.Dialects {
		if aipapi.NormalizeReasoningDialect(d) == aipapi.ReasoningDialectOpenAIResponsesItemV1 {
			t.Fatalf("non-canonical spelling must still be filtered for an unbridgeable call, got %v", got.Dialects)
		}
	}
}

func toolResultReasoningCall(rp *aipapi.ReasoningPart) aipapi.Call {
	return aipapi.Call{Items: []aipapi.Item{
		{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}},
		{Kind: aipapi.ItemKindToolCall, ID: "tc1", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "c1", Name: "lookup", Arguments: `{}`}},
		{Kind: aipapi.ItemKindToolResult, ID: "tr1", Status: aipapi.ItemStatusCompleted, ToolResult: &aipapi.ToolResultItem{CallID: "c1", Parts: []aipapi.ContentPart{
			{Kind: aipapi.ContentPartReasoning, Reasoning: rp},
			{Kind: aipapi.ContentPartText, Text: "kept"},
		}}},
	}}
}

// Claim: tool-result reasoning narrows Chat replay support to empty
// for every dialect, native chat included — the encoder rejects
// structured tool-result reasoning outright, so even the native
// claim would admit losslessly into a mid-attempt failure. Empty
// support downgrades and strips instead.
// Source: #3402 S1-2, admission ≡ execution (closes the
// pre-existing native-dialect hole in this location).
// Mutant: withhold only bridged dialects, keep native chat -> FAIL.
func TestChatReplaySupportForCall_ToolResultReasoningReturnsEmptySupport(t *testing.T) {
	t.Parallel()
	support := openaicaps.ResolveCompatibleReplaySupport(openaicaps.FlavorChat, "deepseek-r1", []string{"opencode-go"})
	for name, rp := range map[string]*aipapi.ReasoningPart{
		"foreign": {
			Dialect:        aipapi.ReasoningDialectOpenAIResponsesItemV1,
			Text:           "hidden plan",
			Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"hidden plan"}]`),
			SummaryPresent: true,
		},
		"native chat": {
			Dialect: aipapi.ReasoningDialectOpenAIChatTextV1,
			Text:    "hidden plan",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := openaicaps.ChatReplaySupportForCall(toolResultReasoningCall(rp), support)
			if len(got.Dialects) != 0 {
				t.Fatalf("%s tool-result reasoning must return empty support, got %v", name, got.Dialects)
			}
		})
	}
}

// Claim: a call whose bridged payload would exceed the existing
// per-call reasoning cap withholds the bridged dialects.
// Source: #3402 constraint 5 (reuse existing cap, no new limits).
// Mutant: narrow on part shape only -> oversize call admitted then
// fails in the encoder -> FAIL.
func TestChatReplaySupportForCall_OversizeBridgedWithholdsDialects(t *testing.T) {
	t.Parallel()
	support := openaicaps.ResolveCompatibleReplaySupport(openaicaps.FlavorChat, "deepseek-r1", []string{"opencode-go"})
	big := &aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1,
		Text:    strings.Repeat("x", int(aipapi.MaxReasoningBytesPerCall)+1),
	}
	got := openaicaps.ChatReplaySupportForCall(chatBridgeCall(big), support)
	if slices.Contains(got.Dialects, aipapi.ReasoningDialectOpenAIResponsesItemV1) {
		t.Fatalf("oversize bridged payload must withhold the responses dialect, got %v", got.Dialects)
	}
}

func capsuleBearingResponsesPart() *aipapi.ReasoningPart {
	return &aipapi.ReasoningPart{
		Dialect:                 aipapi.ReasoningDialectOpenAIResponsesItemV1,
		Text:                    "plan",
		Summary:                 jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
		SummaryPresent:          true,
		EncryptedContent:        jsoncodec.RawMessage(`"cipher-blob"`),
		EncryptedContentPresent: true,
	}
}

// Claim: a call whose plaintext part also carries a non-null
// encrypted capsule withholds every bridged dialect (native chat
// kept) so admission degrades explicitly instead of claiming
// lossless while the capsule is dropped in execution.
// Source: #3402 capsule boundary + VISION.md no-hidden-degradation.
// Mutant: bridge plaintext and drop capsule under lossless -> FAIL.
func TestChatReplaySupportForCall_CapsuleBearingPartWithholdsBridgedDialects(t *testing.T) {
	t.Parallel()
	support := openaicaps.ResolveCompatibleReplaySupport(openaicaps.FlavorChat, "deepseek-r1", []string{"opencode-go"})
	got := openaicaps.ChatReplaySupportForCall(chatBridgeCall(capsuleBearingResponsesPart()), support)
	for _, d := range got.Dialects {
		nd := aipapi.NormalizeReasoningDialect(d)
		if nd == aipapi.ReasoningDialectOpenAIResponsesItemV1 || nd == aipapi.ReasoningDialectOpenResponsesItemV1 || nd == aipapi.ReasoningDialectAnthropicThinkingV1 {
			t.Fatalf("capsule-bearing call must withhold bridged dialects, got %v", got.Dialects)
		}
	}
	if !slices.Contains(got.Dialects, aipapi.ReasoningDialectOpenAIChatTextV1) {
		t.Fatalf("native chat dialect claim must remain, got %v", got.Dialects)
	}
}

// Claim: signed Anthropic thinking withholds the bridged dialects:
// the signature has no Chat slot, so claiming anthropic.thinking
// lossless would drop it silently.
// Source: #3402 capsule boundary + VISION.md no-hidden-degradation.
// Mutant: bridge anthropic text and drop Signature -> FAIL.
func TestChatReplaySupportForCall_SignedAnthropicWithholdsBridgedDialects(t *testing.T) {
	t.Parallel()
	support := openaicaps.ResolveCompatibleReplaySupport(openaicaps.FlavorChat, "deepseek-r1", []string{"opencode-go"})
	signed := &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: "anthropic plan", Signature: "sig-blob"}
	got := openaicaps.ChatReplaySupportForCall(chatBridgeCall(signed), support)
	if slices.Contains(got.Dialects, aipapi.ReasoningDialectAnthropicThinkingV1) {
		t.Fatalf("signed anthropic call must withhold the anthropic claim, got %v", got.Dialects)
	}
}

// Claim: reasoning with no Chat wire slot (non-assistant message
// items, Instructions) narrows support to empty in every dialect,
// native chat included — the same rule as tool-result reasoning.
// Source: #3402 S1-2 slot rule generalized.
// Mutant: convert/claim reasoning regardless of location -> FAIL.
func TestChatReplaySupportForCall_ReasoningOutsideAssistantSlotReturnsEmptySupport(t *testing.T) {
	t.Parallel()
	support := openaicaps.ResolveCompatibleReplaySupport(openaicaps.FlavorChat, "deepseek-r1", []string{"opencode-go"})
	foreign := aipapi.ReasoningDialectOpenAIResponsesItemV1
	userCall := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: foreign, Text: "hidden plan"}}, {Kind: aipapi.ContentPartText, Text: "hi"}}}}}
	if got := openaicaps.ChatReplaySupportForCall(userCall, support); len(got.Dialects) != 0 {
		t.Fatalf("user-item reasoning must return empty support, got %v", got.Dialects)
	}
	instructionsCall := aipapi.Call{
		Items:        []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}},
		Instructions: []aipapi.Message{{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: foreign, Text: "hidden plan"}}}}},
	}
	if got := openaicaps.ChatReplaySupportForCall(instructionsCall, support); len(got.Dialects) != 0 {
		t.Fatalf("Instructions reasoning must return empty support, got %v", got.Dialects)
	}
}

// Claim: a native chat-dialect part carrying a capsule (signature)
// withholds the native chat claim too: the encoder emits only Text,
// so keeping the chat claim would admit losslessly while the
// signature vanishes.
// Source: #3402 capsule boundary + admission==execution.
// Mutant: capsule check only for foreign dialects, native claim
// always kept -> FAIL.
func TestChatReplaySupportForCall_NativeChatCapsuleWithholdsNativeDialect(t *testing.T) {
	t.Parallel()
	support := openaicaps.ResolveCompatibleReplaySupport(openaicaps.FlavorChat, "deepseek-r1", []string{"opencode-go"})
	call := chatBridgeCall(&aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "plan", Signature: "sig-blob",
	})
	got := openaicaps.ChatReplaySupportForCall(call, support)
	if slices.Contains(got.Dialects, aipapi.ReasoningDialectOpenAIChatTextV1) {
		t.Fatalf("native capsule-bearing call must withhold the chat claim, got %v", got.Dialects)
	}
}
