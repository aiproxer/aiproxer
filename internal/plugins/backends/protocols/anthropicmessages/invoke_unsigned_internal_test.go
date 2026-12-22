package anthropicmessages

import (
	"slices"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func reasoningMessage3402(parts ...aipapi.Part) aipapi.Message {
	return aipapi.Message{Role: aipapi.RoleAssistant, Parts: parts}
}

// Claim: an unsigned anthropic.thinking.v1 part that reaches the encoder
// (bypassing admission) fails closed with a non-leaking error, exactly like
// a foreign dialect — it is never silently dropped. Admission
// (ModelReplaySupport) remains the only explicit degradation path.
// Source: VISION.md "No hidden degradation"; reasoningPartToAnthropicBlock
// default branch hard-errors on unrepresentable reasoning.
// Mutant: silently skipping the unsigned block -> FAIL (err == nil).
func TestAssistantMessageParam_UnsignedThinkingFailsClosed3402(t *testing.T) {
	t.Parallel()
	unsigned := aipapi.Part{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: "secret-plan"}}
	signed := aipapi.Part{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: "signed-plan", Signature: "sig-a"}}
	text := aipapi.Part{Kind: aipapi.PartText, Text: "answer"}
	for _, tc := range []struct {
		name string
		msg  aipapi.Message
	}{
		{name: "unsigned alongside text", msg: reasoningMessage3402(unsigned, text)},
		{name: "mixed unsigned and signed", msg: reasoningMessage3402(unsigned, signed, text)},
		{name: "unsigned alone", msg: reasoningMessage3402(unsigned)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := assistantMessageParam(tc.msg); err == nil {
				t.Fatalf("unsigned thinking must fail closed at the encoder, got nil error")
			} else if strings.Contains(err.Error(), "secret-plan") {
				t.Fatalf("encoder error must not leak thinking content, got %v", err)
			}
		})
	}
}

func TestAssistantMessageParam_SignedThinkingByteExact3402(t *testing.T) {
	t.Parallel()
	msg := reasoningMessage3402(
		aipapi.Part{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: "plan", Signature: " sig-a "}},
		aipapi.Part{Kind: aipapi.PartText, Text: "answer"},
	)
	got, err := assistantMessageParam(msg)
	if err != nil {
		t.Fatalf("assistantMessageParam: %v", err)
	}
	if len(got.Content) != 2 || got.Content[0].OfThinking == nil {
		t.Fatalf("signed thinking block must be first, got %+v", got.Content)
	}
	if got.Content[0].OfThinking.Thinking != "plan" || got.Content[0].OfThinking.Signature != " sig-a " {
		t.Fatalf("signed thinking must encode byte-exact (signature stored form preserved), got %+v", got.Content[0].OfThinking)
	}
}

func TestAssistantMessageParam_ForeignDialectStillErrors3402(t *testing.T) {
	t.Parallel()
	msg := reasoningMessage3402(
		aipapi.Part{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "plan"}},
		aipapi.Part{Kind: aipapi.PartText, Text: "answer"},
	)
	_, err := assistantMessageParam(msg)
	if err == nil || !strings.Contains(err.Error(), "not supported for anthropic replay") {
		t.Fatalf("foreign reasoning dialect must keep the hard error, got %v", err)
	}
}

// Claim: ModelReplaySupport withholds the anthropic.thinking.v1 dialect
// when the call carries unsigned thinking (the redacted claim survives),
// keeps both dialects for signed thinking, and declares none for a
// pre-thinking model.
// Source: #3402 admission narrowing; ModelReplaySupport is the single
// entry point.
// Mutant: narrowing that drops every dialect, or that keeps the thinking
// dialect for unsigned parts -> FAIL.
func TestUnsignedThinkingNarrowsReplaySupport3402(t *testing.T) {
	t.Parallel()
	thinkingCall := func(signature string) aipapi.Call {
		return aipapi.Call{Items: []aipapi.Item{{
			Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: "plan", Signature: signature}}},
		}}}
	}
	both := []aipapi.ReasoningDialect{aipapi.ReasoningDialectAnthropicThinkingV1, aipapi.ReasoningDialectAnthropicRedactedThinkingV1}
	for _, tc := range []struct {
		name         string
		model        string
		call         aipapi.Call
		wantDialects []aipapi.ReasoningDialect
	}{
		{name: "unsigned thinking withholds thinking dialect", model: "claude-3-7-sonnet-20250219", call: thinkingCall(""), wantDialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectAnthropicRedactedThinkingV1}},
		{name: "signed thinking keeps both dialects", model: "claude-3-7-sonnet-20250219", call: thinkingCall("sig-a"), wantDialects: both},
		{name: "pre-thinking model declares no dialects", model: "claude-3-5-haiku-20241022", call: thinkingCall("sig-a"), wantDialects: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := ModelReplaySupport(tc.model, tc.call)
			if !slices.Equal(got.Dialects, tc.wantDialects) {
				t.Fatalf("dialects = %v, want %v", got.Dialects, tc.wantDialects)
			}
		})
	}
}

func TestAssistantMessageParam_RedactedEmptyDataUnchanged3402(t *testing.T) {
	t.Parallel()
	msg := reasoningMessage3402(
		aipapi.Part{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectAnthropicRedactedThinkingV1}},
		aipapi.Part{Kind: aipapi.PartText, Text: "answer"},
	)
	got, err := assistantMessageParam(msg)
	if err != nil {
		t.Fatalf("assistantMessageParam: %v", err)
	}
	if len(got.Content) != 2 || got.Content[0].OfRedactedThinking == nil || got.Content[0].OfRedactedThinking.Data != "" {
		t.Fatalf("redacted block must keep existing behavior, got %+v", got.Content)
	}
}
