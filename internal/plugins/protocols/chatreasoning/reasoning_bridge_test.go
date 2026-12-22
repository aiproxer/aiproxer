package chatreasoning_test

import (
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/protocols/chatreasoning"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// Claim: when a part dual-carries a verbatim Summary carrier and a
// Text carrier, the Summary wins and crosses exactly once — the
// derived Text is never concatenated a second time.
// Source: #3402 Pi shape — openairesponses decode derives Text from
// the summary by trimming each segment and gluing (reasoningSummaryText),
// so Text is a derived restatement while Summary holds the verbatim
// segments; Text must not shadow the verbatim carrier.
// Mutant: prefer the derived Text, or concatenate Text+Summary -> FAIL.
func TestBridgeReasoningPartToChat_SummaryCarrierWinsOverDerivedText(t *testing.T) {
	t.Parallel()
	rp := &aipapi.ReasoningPart{
		Dialect:        aipapi.ReasoningDialectOpenAIResponsesItemV1,
		Text:           "plan the lookup",
		Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"verbatim summary"}]`),
		SummaryPresent: true,
		Opaque:         jsoncodec.RawMessage(`{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"verbatim summary"}]}`),
	}
	got, err := chatreasoning.BridgeReasoningPartToChat(rp)
	if err != nil {
		t.Fatalf("bridge: %v", err)
	}
	if got == nil {
		t.Fatal("bridge returned nil part for a plaintext-bearing responses part")
	}
	if got.Dialect != aipapi.ReasoningDialectOpenAIChatTextV1 {
		t.Fatalf("dialect = %q, want chat", got.Dialect)
	}
	if got.Text != "verbatim summary" {
		t.Fatalf("text = %q, want the verbatim Summary carrier (derived Text must not win or duplicate)", got.Text)
	}
	if len(got.Opaque) != 0 || got.Signature != "" || len(got.Summary) != 0 || len(got.Content) != 0 || len(got.EncryptedContent) != 0 {
		t.Fatalf("bridged part must carry no foreign carriers, got %+v", got)
	}
}

// Claim: with no Summary carrier, a verbatim Content carrier beats
// the derived Text carrier.
// Source: #3402 precedence Summary > Content > Text — dual-carried
// Text is a trimmed/concatenated restatement, Content is verbatim.
// Mutant: prefer Text over Content -> FAIL.
func TestBridgeReasoningPartToChat_ContentCarrierWinsOverDerivedText(t *testing.T) {
	t.Parallel()
	rp := &aipapi.ReasoningPart{
		Dialect:        aipapi.ReasoningDialectOpenAIResponsesItemV1,
		Text:           "derived text",
		Content:        jsoncodec.RawMessage(`[{"type":"reasoning_text","text":"content verbatim"}]`),
		ContentPresent: true,
	}
	got, err := chatreasoning.BridgeReasoningPartToChat(rp)
	if err != nil {
		t.Fatalf("bridge: %v", err)
	}
	if got == nil || got.Text != "content verbatim" {
		t.Fatalf("bridged = %+v, want the verbatim Content carrier %q", got, "content verbatim")
	}
}

// Claim: summary segments are joined with a blank line, preserving
// each kept segment verbatim — a trailing boundary space survives
// into "Step one: \n\nrun it", it is not trimmed/glued away.
// Source: #3402 (LiteLLM _reasoning_parts_text separator); the FE
// decode's glued Text ("Step one:run it") is the lossy shape this avoids.
// Mutant: concatenate segments with no separator -> FAIL.
func TestBridgeReasoningPartToChat_SummarySegmentsJoinWithBlankLine(t *testing.T) {
	t.Parallel()
	rp := &aipapi.ReasoningPart{
		Dialect:        aipapi.ReasoningDialectOpenAIResponsesItemV1,
		Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"Step one: "},{"type":"summary_text","text":"run it"}]`),
		SummaryPresent: true,
	}
	got, err := chatreasoning.BridgeReasoningPartToChat(rp)
	if err != nil {
		t.Fatalf("bridge: %v", err)
	}
	if got == nil || got.Text != "Step one: \n\nrun it" {
		t.Fatalf("bridged = %+v, want %q", got, "Step one: \n\nrun it")
	}
}

// Claim: whitespace-only segments are skipped when joining, while
// kept segments stay verbatim.
// Mutant: keep whitespace segments (extra blank lines) or trim kept
// segments -> FAIL.
func TestBridgeReasoningPartToChat_SummarySegmentsSkipWhitespaceOnly(t *testing.T) {
	t.Parallel()
	rp := &aipapi.ReasoningPart{
		Dialect:        aipapi.ReasoningDialectOpenAIResponsesItemV1,
		Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"alpha plan"},{"type":"summary_text","text":"   "},{"type":"summary_text","text":"run it"}]`),
		SummaryPresent: true,
	}
	got, err := chatreasoning.BridgeReasoningPartToChat(rp)
	if err != nil {
		t.Fatalf("bridge: %v", err)
	}
	if got == nil || got.Text != "alpha plan\n\nrun it" {
		t.Fatalf("bridged = %+v, want %q", got, "alpha plan\n\nrun it")
	}
}

func TestBridgeReasoningPartToChat_FromSummaryWhenTextEmpty(t *testing.T) {
	t.Parallel()
	rp := &aipapi.ReasoningPart{
		Dialect:        aipapi.ReasoningDialectOpenResponsesItemV1,
		Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan "},{"type":"summary_text","text":"now"}]`),
		SummaryPresent: true,
	}
	got, err := chatreasoning.BridgeReasoningPartToChat(rp)
	if err != nil {
		t.Fatalf("bridge: %v", err)
	}
	if got == nil || got.Text != "plan \n\nnow" {
		t.Fatalf("summary extraction = %+v, want segments joined with a blank line %q", got, "plan \n\nnow")
	}
	if got.Dialect != aipapi.ReasoningDialectOpenAIChatTextV1 {
		t.Fatalf("dialect = %q, want chat", got.Dialect)
	}
}

func TestBridgeReasoningPartToChat_FromContentWhenTextAndSummaryEmpty(t *testing.T) {
	t.Parallel()
	rp := &aipapi.ReasoningPart{
		Dialect:        aipapi.ReasoningDialectOpenAIResponsesItemV1,
		Content:        jsoncodec.RawMessage(`[{"type":"reasoning_text","text":"deep thought"}]`),
		ContentPresent: true,
	}
	got, err := chatreasoning.BridgeReasoningPartToChat(rp)
	if err != nil {
		t.Fatalf("bridge: %v", err)
	}
	if got == nil || got.Text != "deep thought" {
		t.Fatalf("content extraction = %+v, want %q", got, "deep thought")
	}
}

func TestBridgeReasoningPartToChat_FromContentString(t *testing.T) {
	t.Parallel()
	rp := &aipapi.ReasoningPart{
		Dialect:        aipapi.ReasoningDialectOpenResponsesItemV1,
		Content:        jsoncodec.RawMessage(`"string-carried thought"`),
		ContentPresent: true,
	}
	got, err := chatreasoning.BridgeReasoningPartToChat(rp)
	if err != nil {
		t.Fatalf("bridge: %v", err)
	}
	if got == nil || got.Text != "string-carried thought" {
		t.Fatalf("content-string extraction = %+v, want %q", got, "string-carried thought")
	}
}

// Claim: an encrypted-only part is unbridgeable — ciphertext must never
// become plaintext, cross dialects, or be synthesized into an empty text.
// Source: #3402 capsule boundary.
// Mutant: forward EncryptedContent/Opaque, or emit an empty chat part -> FAIL.
func TestBridgeReasoningPartToChat_EncryptedOnlyUnbridgeable(t *testing.T) {
	t.Parallel()
	rp := &aipapi.ReasoningPart{
		Dialect:                 aipapi.ReasoningDialectOpenAIResponsesItemV1,
		EncryptedContent:        jsoncodec.RawMessage(`"cipher-blob"`),
		EncryptedContentPresent: true,
	}
	got, err := chatreasoning.BridgeReasoningPartToChat(rp)
	if err == nil {
		t.Fatalf("encrypted-only part must fail closed, got part %+v", got)
	}
	if got != nil {
		t.Fatalf("encrypted-only part must not produce a bridged part, got %+v", got)
	}
	if strings.Contains(err.Error(), "cipher-blob") {
		t.Fatalf("error must not leak capsule bytes: %v", err)
	}
}

// Claim: a part carrying plaintext plus a non-null encrypted capsule
// is unbridgeable: bridging only the plaintext would drop the capsule
// under a lossless admission claim (hidden degradation). Admission
// must withhold the dialect so the attempt degrades explicitly
// (strip under log_skip, refuse under reject).
// Source: #3402 capsule boundary + VISION.md no-hidden-degradation;
// mirrors #2886 fail-closed on signed/opaque-bearing parts.
// Mutant: bridge plaintext and drop EncryptedContent -> FAIL.
func TestBridgeReasoningPartToChat_SummaryPlusEncryptedFailsClosed(t *testing.T) {
	t.Parallel()
	rp := &aipapi.ReasoningPart{
		Dialect:                 aipapi.ReasoningDialectOpenAIResponsesItemV1,
		Summary:                 jsoncodec.RawMessage(`[{"type":"summary_text","text":"visible plan"}]`),
		SummaryPresent:          true,
		EncryptedContent:        jsoncodec.RawMessage(`"cipher-blob"`),
		EncryptedContentPresent: true,
	}
	got, err := chatreasoning.BridgeReasoningPartToChat(rp)
	if err == nil {
		t.Fatalf("plaintext plus non-null encrypted capsule must fail closed, got part %+v", got)
	}
	if got != nil {
		t.Fatalf("unbridgeable part must not produce a bridged part, got %+v", got)
	}
	if strings.Contains(err.Error(), "cipher-blob") {
		t.Fatalf("error must not leak capsule bytes: %v", err)
	}
}

// Claim: Anthropic thinking carrying a signature is unbridgeable to
// Chat: the signature has no Chat slot, so crossing the text alone
// would drop it under a lossless admission claim (hidden
// degradation). Only unsigned thinking text bridges.
// Source: #3402 capsule boundary + VISION.md no-hidden-degradation;
// mirrors #2886 fail-closed on signed parts.
// Mutant: bridge text and drop Signature -> FAIL.
func TestBridgeReasoningPartToChat_AnthropicThinkingWithSignatureFailsClosed(t *testing.T) {
	t.Parallel()
	rp := &aipapi.ReasoningPart{
		Dialect:   aipapi.ReasoningDialectAnthropicThinkingV1,
		Text:      "think in anthropic",
		Signature: "sig-blob",
	}
	got, err := chatreasoning.BridgeReasoningPartToChat(rp)
	if err == nil {
		t.Fatalf("signed anthropic thinking must fail closed, got part %+v", got)
	}
	if strings.Contains(err.Error(), "sig-blob") {
		t.Fatalf("error must not leak signature bytes: %v", err)
	}
}

func TestBridgeReasoningPartToChat_AnthropicSignatureOnlyUnbridgeable(t *testing.T) {
	t.Parallel()
	rp := &aipapi.ReasoningPart{
		Dialect:   aipapi.ReasoningDialectAnthropicThinkingV1,
		Text:      "   ",
		Signature: "sig-blob",
	}
	got, err := chatreasoning.BridgeReasoningPartToChat(rp)
	if err == nil {
		t.Fatalf("signature-only part must fail closed, got %+v", got)
	}
	if got != nil {
		t.Fatalf("signature-only part must not produce a bridged part, got %+v", got)
	}
}

func TestBridgeReasoningPartToChat_RedactedThinkingUnbridgeable(t *testing.T) {
	t.Parallel()
	rp := &aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectAnthropicRedactedThinkingV1,
		Opaque:  jsoncodec.RawMessage(`{"type":"redacted_thinking","data":"redacted-blob"}`),
	}
	got, err := chatreasoning.BridgeReasoningPartToChat(rp)
	if err == nil {
		t.Fatalf("redacted thinking must fail closed, got %+v", got)
	}
	if got != nil {
		t.Fatalf("redacted thinking must not produce a bridged part, got %+v", got)
	}
}

func TestBridgeReasoningPartToChat_WhitespaceOnlyUnbridgeable(t *testing.T) {
	t.Parallel()
	for name, rp := range map[string]*aipapi.ReasoningPart{
		"text": {
			Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1,
			Text:    " \n\t ",
		},
		"summary": {
			Dialect:        aipapi.ReasoningDialectOpenAIResponsesItemV1,
			Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"  "}]`),
			SummaryPresent: true,
		},
		"content": {
			Dialect:        aipapi.ReasoningDialectOpenAIResponsesItemV1,
			Content:        jsoncodec.RawMessage(`[{"type":"reasoning_text","text":" "}]`),
			ContentPresent: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := chatreasoning.BridgeReasoningPartToChat(rp)
			if err == nil {
				t.Fatalf("whitespace-only %s must be unbridgeable, got %+v", name, got)
			}
			if got != nil {
				t.Fatalf("whitespace-only %s must not produce a part, got %+v", name, got)
			}
		})
	}
}

func TestBridgeReasoningPartToChat_ChatDialectPassesThrough(t *testing.T) {
	t.Parallel()
	rp := &aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectOpenAIChatTextV1,
		Text:    "native think",
	}
	got, err := chatreasoning.BridgeReasoningPartToChat(rp)
	if err != nil {
		t.Fatalf("bridge: %v", err)
	}
	if got != nil {
		t.Fatalf("chat-dialect part must pass through unchanged (nil part), got %+v", got)
	}
}

func TestBridgeReasoningPartToChat_UnknownAndEmptyDialectFailClosed(t *testing.T) {
	t.Parallel()
	for name, rp := range map[string]*aipapi.ReasoningPart{
		"unknown": {Dialect: "example.future.v1", Text: "think"},
		"empty":   {Text: "think"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := chatreasoning.BridgeReasoningPartToChat(rp)
			if err == nil {
				t.Fatalf("%s dialect must fail closed, got %+v", name, got)
			}
		})
	}
}

func TestBridgeReasoningPartToChat_NilPartFailsClosed(t *testing.T) {
	t.Parallel()
	got, err := chatreasoning.BridgeReasoningPartToChat(nil)
	if err == nil {
		t.Fatalf("nil part must fail closed, got %+v", got)
	}
}

func mixedBridgeableCall() aipapi.Call {
	return aipapi.Call{
		Items: []aipapi.Item{
			{
				Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
				Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}},
			},
			{
				Kind: aipapi.ItemKindReasoning, ID: "rs_1", Status: aipapi.ItemStatusCompleted,
				Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
					Dialect:        aipapi.ReasoningDialectOpenAIResponsesItemV1,
					Text:           "bare plan",
					Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"bare plan"}]`),
					SummaryPresent: true,
				}},
			},
			{
				Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
				Content: []aipapi.ContentPart{
					{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
						Dialect: aipapi.ReasoningDialectOpenResponsesItemV1,
						Summary: jsoncodec.RawMessage(`[{"type":"summary_text","text":"embedded plan"}]`),
					}},
					{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
						Dialect: aipapi.ReasoningDialectOpenAIChatTextV1,
						Text:    "native plan",
					}},
					{Kind: aipapi.ContentPartText, Text: "answer"},
				},
			},
		},
	}
}

// Claim: the read-only predicate and the converter agree on a mixed
// call, conversion never mutates the caller's call, and native chat
// parts pass through untouched.
// Source: #3402 admission≡execution + clone-once bridge discipline.
// Mutant: predicate clones/mutates, converter mutates in place, or
// native parts are rewritten -> FAIL.
func TestBridgeReasoningCallToChat_MixedCallAgreesWithPredicate(t *testing.T) {
	t.Parallel()
	call := mixedBridgeableCall()
	if !canBridge(call) {
		t.Fatal("mixed bridgeable call must satisfy the predicate")
	}
	// The predicate must be read-only.
	if got := call.Items[1].Reasoning.Reasoning.Dialect; got != aipapi.ReasoningDialectOpenAIResponsesItemV1 {
		t.Fatalf("predicate mutated the call: bare dialect = %q", got)
	}
	bridged, err := chatreasoning.BridgeReasoningCallToChat(call)
	if err != nil {
		t.Fatalf("bridge call: %v", err)
	}
	bare := bridged.Items[1].Reasoning.Reasoning
	if bare.Dialect != aipapi.ReasoningDialectOpenAIChatTextV1 || bare.Text != "bare plan" {
		t.Fatalf("bare bridged = %+v, want chat dialect with summary text", bare)
	}
	embedded := bridged.Items[2].Content[0].Reasoning
	if embedded.Dialect != aipapi.ReasoningDialectOpenAIChatTextV1 || embedded.Text != "embedded plan" {
		t.Fatalf("embedded bridged = %+v, want chat dialect with summary text", embedded)
	}
	native := bridged.Items[2].Content[1].Reasoning
	if native.Dialect != aipapi.ReasoningDialectOpenAIChatTextV1 || native.Text != "native plan" {
		t.Fatalf("native part changed: %+v", native)
	}
	// The caller's call is never mutated.
	if got := call.Items[1].Reasoning.Reasoning.Dialect; got != aipapi.ReasoningDialectOpenAIResponsesItemV1 {
		t.Fatalf("bridge mutated the caller's call: bare dialect = %q", got)
	}
	if got := call.Items[2].Content[0].Reasoning.Dialect; got != aipapi.ReasoningDialectOpenResponsesItemV1 {
		t.Fatalf("bridge mutated the caller's call: embedded dialect = %q", got)
	}
}

func TestBridgeReasoningCallToChat_UnbridgeablePartFailsWholeCall(t *testing.T) {
	t.Parallel()
	call := mixedBridgeableCall()
	call.Items[2].Content[0].Reasoning = &aipapi.ReasoningPart{
		Dialect:                 aipapi.ReasoningDialectOpenResponsesItemV1,
		EncryptedContent:        jsoncodec.RawMessage(`"cipher-blob"`),
		EncryptedContentPresent: true,
	}
	if canBridge(call) {
		t.Fatal("call with an encrypted-only part must not satisfy the predicate")
	}
	bridged, err := chatreasoning.BridgeReasoningCallToChat(call)
	if err == nil {
		t.Fatalf("call with an encrypted-only part must fail closed, got %+v", bridged)
	}
}

// Claim: the bridged total reasoning payload is rechecked against the
// existing per-call cap (no new limits), exactly as the Responses
// bridge rechecks its envelope framing.
// Source: #3402 brief constraint 5; mirrors reasoning_bridge.go.
// Mutant: skip the recheck -> oversize bridged call escapes -> FAIL.
func TestBridgeReasoningCallToChat_OversizeBridgedFailsClosed(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{Items: []aipapi.Item{{
		Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
		Content: []aipapi.ContentPart{
			{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
				Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1,
				Text:    strings.Repeat("x", int(aipapi.MaxReasoningBytesPerCall)+1),
			}},
			{Kind: aipapi.ContentPartText, Text: "answer"},
		},
	}}}
	if canBridge(call) {
		t.Fatal("oversize bridged payload must not satisfy the predicate")
	}
	if _, err := chatreasoning.BridgeReasoningCallToChat(call); err == nil {
		t.Fatal("oversize bridged payload must fail closed")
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

// Claim: reasoning inside ToolResult.Parts fails closed in both the
// predicate and the converter for every dialect, native chat
// included — the Chat encoder has no wire slot for it ("structured
// tool result is not supported by Chat"), so converting/claiming it
// would turn a safe downgrade+strip into a mid-attempt failure.
// Source: #3402 S1-2, admission ≡ execution.
// Mutant: bridge tool-result parts (or pass native ones through) ->
// predicate true / converter success -> FAIL.
func TestBridgeReasoningCallToChat_ToolResultReasoningFailsClosed(t *testing.T) {
	t.Parallel()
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
			call := toolResultReasoningCall(rp)
			if canBridge(call) {
				t.Fatalf("%s tool-result reasoning must not satisfy the predicate", name)
			}
			if _, err := chatreasoning.BridgeReasoningCallToChat(call); err == nil {
				t.Fatalf("%s tool-result reasoning must fail the converter closed", name)
			}
		})
	}
}

func legacyReasoningCall(rp *aipapi.ReasoningPart) aipapi.Call {
	// No Items slice: legacy (non-item-authority) shape. Reasoning
	// rides in Instructions parts.
	return aipapi.Call{Instructions: []aipapi.Message{{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartReasoning, Reasoning: rp}}}}}
}

// Claim: a legacy-authority call carrying a foreign-dialect
// reasoning part in Instructions fails closed — predicate false and
// converter error — instead of passing through unchanged and
// claiming lossless at compat admission while the encoder errors.
// Source: #3402 S1-4.
// Mutant: return legacy calls unchanged -> predicate vacuously true -> FAIL.
func TestBridgeReasoningCallToChat_LegacyForeignReasoningFailsClosed(t *testing.T) {
	t.Parallel()
	for name, rp := range map[string]*aipapi.ReasoningPart{
		"responses": {Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, Text: "hidden plan"},
		"unknown":   {Dialect: "example.future.v1", Text: "hidden plan"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			call := legacyReasoningCall(rp)
			if call.HasItemAuthority() {
				t.Fatal("fixture must be legacy-authority")
			}
			if canBridge(call) {
				t.Fatalf("legacy %s reasoning must not satisfy the predicate", name)
			}
			if _, err := chatreasoning.BridgeReasoningCallToChat(call); err == nil {
				t.Fatalf("legacy %s reasoning must fail the converter closed", name)
			}
		})
	}
}

// Claim: a legacy-authority call whose reasoning rides in
// Instructions has no Chat wire slot in any dialect (unnamed
// instructions encode as joined plain text and reasoning parts are
// skipped), so it fails closed exactly like foreign legacy reasoning.
// Source: #3402 slot rule — Chat carries reasoning only on assistant
// items; Instructions encoding has no reasoning_content slot.
// Mutant: pass native-chat Instructions reasoning through -> FAIL.
func TestBridgeReasoningCallToChat_LegacyChatInstructionsReasoningFailsClosed(t *testing.T) {
	t.Parallel()
	call := legacyReasoningCall(&aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "native plan"})
	if canBridge(call) {
		t.Fatal("legacy Instructions reasoning must not satisfy the predicate (no Chat slot)")
	}
	if _, err := chatreasoning.BridgeReasoningCallToChat(call); err == nil {
		t.Fatal("legacy Instructions reasoning must fail the converter closed")
	}
}

func canBridge(call aipapi.Call) bool {
	_, bridgeable, _ := chatreasoning.ClassifyReasoningForChat(call)
	return bridgeable
}

func outsideSlot(call aipapi.Call) bool {
	outside, _, _ := chatreasoning.ClassifyReasoningForChat(call)
	return outside
}

// Claim: ClassifyReasoningForChat detects reasoning in tool-result
// parts (any dialect), Instructions, and non-assistant items,
// stays false for slotted assistant reasoning and text-only tool
// results, and outside-slot detection takes precedence over an
// unrelated unbridgeable part earlier in the call. This classifier
// is the shared predicate/converter/narrowing slot definition.
// Mutant: detect only tool-result parts, or stop slot detection at
// the first bridge failure -> FAIL.
func TestClassifyReasoningForChat_OutsideSlot(t *testing.T) {
	t.Parallel()
	if !outsideSlot(toolResultReasoningCall(&aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "x"})) {
		t.Fatal("native tool-result reasoning must be detected")
	}
	textOnly := toolResultReasoningCall(&aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "x"})
	textOnly.Items[2].ToolResult.Parts = []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "kept"}}
	if outsideSlot(textOnly) {
		t.Fatal("text-only tool result must not be detected")
	}
	if outsideSlot(mixedBridgeableCall()) {
		t.Fatal("slotted assistant reasoning must not be detected")
	}
	instructions := mixedBridgeableCall()
	instructions.Instructions = []aipapi.Message{{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "x"}}}}}
	if !outsideSlot(instructions) {
		t.Fatal("Instructions reasoning must be detected")
	}
	userReasoning := mixedBridgeableCall()
	userReasoning.Items[0].Content = []aipapi.ContentPart{{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "x"}}}
	if !outsideSlot(userReasoning) {
		t.Fatal("user-item reasoning must be detected")
	}
	precedence := aipapi.Call{Items: []aipapi.Item{
		{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, EncryptedContent: jsoncodec.RawMessage(`"cipher-blob"`), EncryptedContentPresent: true}}}},
		{Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "x"}}}},
	}}
	outside, bridgeable, _ := chatreasoning.ClassifyReasoningForChat(precedence)
	if !outside || bridgeable {
		t.Fatalf("outside slot must take precedence, got outside=%v bridgeable=%v", outside, bridgeable)
	}
}

func TestBridgeableDialects_ExactSet(t *testing.T) {
	t.Parallel()
	got := chatreasoning.BridgeableDialects()
	want := map[aipapi.ReasoningDialect]bool{
		aipapi.ReasoningDialectOpenAIResponsesItemV1: true,
		aipapi.ReasoningDialectOpenResponsesItemV1:   true,
		aipapi.ReasoningDialectAnthropicThinkingV1:   true,
	}
	if len(got) != len(want) {
		t.Fatalf("BridgeableDialects = %v, want exactly %v", got, want)
	}
	for _, d := range got {
		if !want[d] {
			t.Fatalf("BridgeableDialects contains unexpected %q (capsules must never be bridgeable)", d)
		}
	}
}

// Claim: distinct non-whitespace Summary and Content carriers are
// unbridgeable when only one can cross: bridging the first would
// silently drop the other verbatim plaintext under a lossless claim.
// Source: #3402 — Summary/Content are independent verbatim carriers.
// Mutant: first-source-wins extraction -> FAIL.
func TestBridgeReasoningPartToChat_DistinctSummaryAndContentFailsClosed(t *testing.T) {
	t.Parallel()
	rp := &aipapi.ReasoningPart{
		Dialect:        aipapi.ReasoningDialectOpenAIResponsesItemV1,
		Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"summary plan"}]`),
		SummaryPresent: true,
		Content:        jsoncodec.RawMessage(`[{"type":"reasoning_text","text":"content plan"}]`),
		ContentPresent: true,
	}
	got, err := chatreasoning.BridgeReasoningPartToChat(rp)
	if err == nil {
		t.Fatalf("distinct Summary+Content plaintext must fail closed, got part %+v", got)
	}
}

// Claim: an explicitly null encrypted_content carries no capsule, so
// plaintext beside it still bridges.
// Source: #3402 presence semantics — null differs from a value.
// Mutant: fail on EncryptedContentPresent alone -> FAIL.
func TestBridgeReasoningPartToChat_NullEncryptedContentStillBridges(t *testing.T) {
	t.Parallel()
	rp := &aipapi.ReasoningPart{
		Dialect:                 aipapi.ReasoningDialectOpenAIResponsesItemV1,
		Summary:                 jsoncodec.RawMessage(`[{"type":"summary_text","text":"visible plan"}]`),
		SummaryPresent:          true,
		EncryptedContent:        jsoncodec.RawMessage(`null`),
		EncryptedContentPresent: true,
	}
	got, err := chatreasoning.BridgeReasoningPartToChat(rp)
	if err != nil {
		t.Fatalf("bridge: %v", err)
	}
	if got == nil || got.Text != "visible plan" {
		t.Fatalf("bridged = %+v, want plaintext %q", got, "visible plan")
	}
}

// Claim: reasoning outside assistant items has no Chat wire slot and
// fails closed in every dialect: Instructions (joined plain text or
// plain-text-only instruction encoding) and non-assistant message
// items (user/system encoders reject reasoning parts mid-attempt).
// Source: #3402 S1-2 slot rule, generalized from tool-result parts.
// Mutant: walk/convert every location regardless of role -> FAIL.
func TestBridgeReasoningCallToChat_ReasoningOutsideAssistantSlotFailsClosed(t *testing.T) {
	t.Parallel()
	foreign := &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, Text: "hidden plan"}
	native := &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "hidden plan"}
	userItem := aipapi.Item{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}
	calls := map[string]aipapi.Call{
		"instructions foreign": {
			Items:        []aipapi.Item{userItem},
			Instructions: []aipapi.Message{{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartReasoning, Reasoning: foreign}}}},
		},
		"instructions native": {
			Items:        []aipapi.Item{userItem},
			Instructions: []aipapi.Message{{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartReasoning, Reasoning: native}}}},
		},
		"user item foreign":  {Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartReasoning, Reasoning: foreign}, {Kind: aipapi.ContentPartText, Text: "hi"}}}}},
		"system item native": {Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleSystem, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartReasoning, Reasoning: native}, {Kind: aipapi.ContentPartText, Text: "hi"}}}}},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if canBridge(call) {
				t.Fatalf("%s reasoning must not satisfy the predicate (no Chat slot)", name)
			}
			if _, err := chatreasoning.BridgeReasoningCallToChat(call); err == nil {
				t.Fatalf("%s reasoning must fail the converter closed", name)
			}
		})
	}
}

// Claim: a verbatim carrier that is valid JSON but not the segment
// array (or content string) shape is unbridgeable: its plaintext
// cannot be read, so falling back to the derived Text carrier
// would silently drop it under a lossless claim.
// Source: #3402 capsule boundary — unreadable payload never crosses
// silently; mirrors the #2886 fail-closed malformed-envelope rule.
// Mutant: treat unparseable carriers as absent and bridge Text -> FAIL.
func TestBridgeReasoningPartToChat_MalformedCarrierFailsClosed(t *testing.T) {
	t.Parallel()
	for name, rp := range map[string]*aipapi.ReasoningPart{
		"summary number": {
			Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, Text: "derived plan",
			Summary: jsoncodec.RawMessage(`123`), SummaryPresent: true,
		},
		"summary object": {
			Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, Text: "derived plan",
			Summary: jsoncodec.RawMessage(`{"type":"summary_text","text":"verbatim"}`), SummaryPresent: true,
		},
		"content object": {
			Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, Text: "derived plan",
			Content: jsoncodec.RawMessage(`{"type":"reasoning_text","text":"verbatim"}`), ContentPresent: true,
		},
		"content number": {
			Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, Text: "derived plan",
			Content: jsoncodec.RawMessage(`42`), ContentPresent: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := chatreasoning.BridgeReasoningPartToChat(rp)
			if err == nil {
				t.Fatalf("malformed %s carrier must fail closed, got part %+v", name, got)
			}
			if got != nil {
				t.Fatalf("malformed %s carrier must not produce a bridged part, got %+v", name, got)
			}
		})
	}
}

// Claim: the official OpenResponses reasoning shape carries raw
// trace in content output_text segments beside summary summary_text
// segments; distinct plaintext in the two carriers is unbridgeable
// instead of silently dropping the content carrier.
// Source: OpenResponses 2026-04-24 spec Reasoning example (repo-pinned
// testdata) + #3402 capsule boundary.
// Mutant: ignore output_text segments (not in the content vocabulary)
// -> Summary wins, FULL TRACE silently dropped under lossless -> FAIL.
func TestBridgeReasoningPartToChat_OpenResponsesOutputTextDistinctFailsClosed(t *testing.T) {
	t.Parallel()
	rp := &aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectOpenResponsesItemV1,
		Summary: jsoncodec.RawMessage(`[{"type":"summary_text","text":"SUMMARY"}]`), SummaryPresent: true,
		Content: jsoncodec.RawMessage(`[{"type":"output_text","text":"FULL TRACE"}]`), ContentPresent: true,
	}
	got, err := chatreasoning.BridgeReasoningPartToChat(rp)
	if err == nil {
		t.Fatalf("distinct summary/output_text carriers must fail closed, got %+v", got)
	}
}

// Claim: OpenResponses output_text content segments bridge when they
// are the only verbatim carrier, joined with a blank line.
// Source: OpenResponses 2026-04-24 spec Reasoning example.
// Mutant: output_text not recognized -> unbridgeable, or derived Text
// fallback with single-newline glue -> FAIL.
func TestBridgeReasoningPartToChat_OpenResponsesOutputTextBridgesJoined(t *testing.T) {
	t.Parallel()
	rp := &aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectOpenResponsesItemV1,
		Content: jsoncodec.RawMessage(`[{"type":"output_text","text":"A"},{"type":"output_text","text":"B"}]`), ContentPresent: true,
	}
	got, err := chatreasoning.BridgeReasoningPartToChat(rp)
	if err != nil {
		t.Fatalf("output_text-only part must bridge: %v", err)
	}
	if got == nil || got.Text != "A\n\nB" {
		t.Fatalf("bridged = %+v, want %q", got, "A\n\nB")
	}
}

// Claim: an unrecognized segment type carrying non-empty text in a
// verbatim carrier is unbridgeable: skipping it would silently drop
// plaintext under a lossless claim.
// Mutant: filter unknown segment types and fall back to Text -> FAIL.
func TestBridgeReasoningPartToChat_UnknownSegmentTextFailsClosed(t *testing.T) {
	t.Parallel()
	rp := &aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, Text: "derived plan",
		Content: jsoncodec.RawMessage(`[{"type":"future_text","text":"verbatim"}]`), ContentPresent: true,
	}
	got, err := chatreasoning.BridgeReasoningPartToChat(rp)
	if err == nil {
		t.Fatalf("unknown segment type with text must fail closed, got %+v", got)
	}
}

// Claim: Opaque payloads are capsules for bridge purposes: the
// OpenResponses decoder maps wire opaque and legacy
// reasoning.encrypted_content into ReasoningPart.Opaque, so bridging
// Text while dropping Opaque would vanish capsule bytes under lossless.
// Source: #3402 capsule boundary; openresponses decode_item.go.
// Mutant: check only Signature/EncryptedContent fields -> FAIL.
func TestBridgeReasoningPartToChat_OpaqueCapsuleFailsClosed(t *testing.T) {
	t.Parallel()
	for name, rp := range map[string]*aipapi.ReasoningPart{
		"openresponses opaque string": {
			Dialect: aipapi.ReasoningDialectOpenResponsesItemV1, Text: "PLAN",
			Opaque: jsoncodec.RawMessage(`"SEALED-XYZ"`),
		},
		"openresponses legacy encrypted": {
			Dialect: aipapi.ReasoningDialectOpenResponsesItemV1, Text: "PLAN",
			Opaque: jsoncodec.RawMessage(`"SEALED-XYZ"`),
		},
		"responses envelope encrypted": {
			Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, Text: "plan",
			Summary: jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`), SummaryPresent: true,
			Opaque: jsoncodec.RawMessage(`{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"plan"}],"encrypted_content":"SEALED-XYZ"}`),
		},
		"anthropic opaque": {
			Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: "plan",
			Opaque: jsoncodec.RawMessage(`{"type":"thinking","thinking":"plan","signature":"sig"}`),
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := chatreasoning.BridgeReasoningPartToChat(rp)
			if err == nil {
				t.Fatalf("%s: opaque capsule must fail closed, got %+v", name, got)
			}
			if got != nil {
				t.Fatalf("%s: must not produce a bridged part, got %+v", name, got)
			}
		})
	}
}

// Claim: a native chat-dialect part carrying capsule fields
// (signature, non-null encrypted_content, opaque) is not lossless
// pass-through: the chat encoder emits only Text, so the capsule
// would vanish silently.
// Mutant: return native parts before the capsule check -> FAIL.
func TestBridgeReasoningPartToChat_NativeChatCapsuleFailsClosed(t *testing.T) {
	t.Parallel()
	for name, rp := range map[string]*aipapi.ReasoningPart{
		"signature": {
			Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "plan", Signature: "sig-blob",
		},
		"encrypted": {
			Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "plan",
			EncryptedContent: jsoncodec.RawMessage(`"cipher-blob"`), EncryptedContentPresent: true,
		},
		"opaque": {
			Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "plan",
			Opaque: jsoncodec.RawMessage(`"sealed-blob"`),
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := chatreasoning.BridgeReasoningPartToChat(rp)
			if err == nil {
				t.Fatalf("native chat %s capsule must fail closed, got part=%+v", name, got)
			}
		})
	}
}

// Claim: an explicit JSON null Summary/Content carrier carries no
// segments and behaves as absent, so Text still bridges.
// Source: presence semantics — null differs from a value but holds
// no plaintext carrier bytes.
// Mutant: fail closed on null carriers -> FAIL.
func TestBridgeReasoningPartToChat_NullCarriersBehaveAsAbsent(t *testing.T) {
	t.Parallel()
	rp := &aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, Text: "derived plan",
		Summary: jsoncodec.RawMessage(`null`), SummaryPresent: true,
		Content: jsoncodec.RawMessage(`null`), ContentPresent: true,
	}
	got, err := chatreasoning.BridgeReasoningPartToChat(rp)
	if err != nil {
		t.Fatalf("null carriers must behave as absent: %v", err)
	}
	if got == nil || got.Text != "derived plan" {
		t.Fatalf("bridged = %+v, want derived Text", got)
	}
}

// Claim: input_text content segments (accepted by the OpenResponses
// decoder's content vocabulary) bridge like output_text segments,
// joined with a blank line, instead of failing closed.
// Source: external protocol delta review INFO — decoder-accepted
// shapes should round-trip through the bridge.
// Mutant: input_text not in the bridge content vocabulary -> FAIL.
func TestBridgeReasoningPartToChat_OpenResponsesInputTextBridgesJoined(t *testing.T) {
	t.Parallel()
	rp := &aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectOpenResponsesItemV1,
		Content: jsoncodec.RawMessage(`[{"type":"input_text","text":"a"},{"type":"input_text","text":"b"}]`), ContentPresent: true,
	}
	got, err := chatreasoning.BridgeReasoningPartToChat(rp)
	if err != nil {
		t.Fatalf("input_text content must bridge: %v", err)
	}
	if got == nil || got.Text != "a\n\nb" {
		t.Fatalf("bridged = %+v, want %q", got, "a\n\nb")
	}
}

// Claim: PlaintextOf is the bridge's extraction as a single definition:
// Summary, then Content (segments or string form), then Text, with
// whitespace-only sources falling through; a present but unreadable
// verbatim carrier yields "" fail-closed instead of the derived Text.
// Source: lossy-echo eligibility compares plaintext on both sides via
// this one definition (reasoningpreservation isLossyEcho).
// Mutant: prefer Text over verbatim carriers, or fall back to Text on
// unreadable carriers -> FAIL.
func TestPlaintextOf_ExtractsBridgePlaintext(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		rp   *aipapi.ReasoningPart
		want string
	}{
		"nil": {rp: nil, want: ""},
		"summary wins": {rp: &aipapi.ReasoningPart{
			Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1,
			Summary: jsoncodec.RawMessage(`[{"type":"summary_text","text":"sum"}]`), SummaryPresent: true,
			Content: jsoncodec.RawMessage(`[{"type":"reasoning_text","text":"con"}]`), ContentPresent: true,
			Text: "txt",
		}, want: "sum"},
		"whitespace summary falls through to content": {rp: &aipapi.ReasoningPart{
			Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1,
			Summary: jsoncodec.RawMessage(`[{"type":"summary_text","text":"  "}]`), SummaryPresent: true,
			Content: jsoncodec.RawMessage(`[{"type":"reasoning_text","text":"con"}]`), ContentPresent: true,
			Text: "txt",
		}, want: "con"},
		"content string form wins over text": {rp: &aipapi.ReasoningPart{
			Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1,
			Content: jsoncodec.RawMessage(`"str"`), ContentPresent: true,
			Text: "txt",
		}, want: "str"},
		"text fallback": {rp: &aipapi.ReasoningPart{
			Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: "txt",
		}, want: "txt"},
		"whitespace only": {rp: &aipapi.ReasoningPart{
			Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: "  ",
		}, want: ""},
		"unreadable summary carrier fails closed": {rp: &aipapi.ReasoningPart{
			Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1,
			Summary: jsoncodec.RawMessage(`not-json`), SummaryPresent: true,
			Text: "txt",
		}, want: ""},
		"unreadable content carrier fails closed": {rp: &aipapi.ReasoningPart{
			Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1,
			Content: jsoncodec.RawMessage(`{"x":1}`), ContentPresent: true,
			Text: "txt",
		}, want: ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := chatreasoning.PlaintextOf(tc.rp); got != tc.want {
				t.Fatalf("PlaintextOf = %q, want %q", got, tc.want)
			}
		})
	}
}
