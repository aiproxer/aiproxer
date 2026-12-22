package geminigenerate_test

import (
	"context"
	"encoding/base64"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/geminigenerate"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

// geminiContentCall wraps one reasoning part in an assistant message item.
func geminiContentCall(rp *aipapi.ReasoningPart) aipapi.Call {
	return aipapi.Call{Items: []aipapi.Item{
		geminiUserItem("hi"),
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{
			{Kind: aipapi.ContentPartReasoning, Reasoning: rp},
			{Kind: aipapi.ContentPartText, Text: "answer"},
		}},
	}}
}

func geminiReplayClaimed(t *testing.T, call aipapi.Call) bool {
	t.Helper()
	be := geminigenerate.NewBackend(geminigenerate.Config{APIKey: "test-key"})
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.0-flash"}}
	support := execbackend.EffectiveReplaySupport(context.Background(), be, call, cand)
	for _, d := range support.Dialects {
		if aipapi.NormalizeReasoningDialect(d) == aipapi.ReasoningDialectGeminiThoughtV1 {
			return true
		}
	}
	return false
}

func TestGeminiReplaySupportWithheldForMalformedSignatureCarrier(t *testing.T) {
	t.Parallel()
	validSig := base64.StdEncoding.EncodeToString([]byte("sig-1"))
	cases := []struct {
		name    string
		rp      *aipapi.ReasoningPart
		claimed bool
	}{
		{
			name:    "non-string opaque withheld",
			rp:      &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectGeminiThoughtV1, Text: "plan", Opaque: []byte(`123`)},
			claimed: false,
		},
		{
			name:    "invalid-json opaque withheld",
			rp:      &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectGeminiThoughtV1, Text: "plan", Opaque: []byte(`not-json`)},
			claimed: false,
		},
		{
			name:    "non-base64 opaque withheld",
			rp:      &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectGeminiThoughtV1, Text: "plan", Opaque: []byte(`"!!!not-base64!!!"`)},
			claimed: false,
		},
		{
			name:    "malformed opaque with valid signature withheld (fail-closed dual carrier)",
			rp:      &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectGeminiThoughtV1, Text: "plan", Opaque: []byte(`{"sig":"x"}`), Signature: validSig},
			claimed: false,
		},
		{
			name:    "non-base64 signature withheld",
			rp:      &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectGeminiThoughtV1, Text: "plan", Signature: "!!!not-base64!!!"},
			claimed: false,
		},
		{
			name:    "valid opaque claimed",
			rp:      &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectGeminiThoughtV1, Text: "plan", Opaque: geminiSigCarrier([]byte("sig-1"))},
			claimed: true,
		},
		{
			name:    "valid signature fallback claimed",
			rp:      &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectGeminiThoughtV1, Text: "plan", Signature: validSig},
			claimed: true,
		},
		{
			name:    "empty-string opaque falls back to valid signature claimed",
			rp:      &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectGeminiThoughtV1, Text: "plan", Opaque: []byte(`""`), Signature: validSig},
			claimed: true,
		},
		{
			name:    "text-only no carrier claimed",
			rp:      &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectGeminiThoughtV1, Text: "plan only"},
			claimed: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.claimed, geminiReplayClaimed(t, geminiContentCall(tc.rp)), "call: %+v", tc.rp)
		})
	}
}

func TestGeminiReplaySupportWithheldForMalformedCarrierInReasoningItemAndInstructions(t *testing.T) {
	t.Parallel()
	malformed := &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectGeminiThoughtV1, Opaque: []byte(`123`)}

	reasoningItemCall := aipapi.Call{Items: []aipapi.Item{
		geminiUserItem("hi"),
		{Kind: aipapi.ItemKindReasoning, ID: "r1", Status: aipapi.ItemStatusCompleted, Reasoning: &aipapi.ReasoningItem{Reasoning: malformed}},
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "answer"}}},
	}}
	require.False(t, geminiReplayClaimed(t, reasoningItemCall), "standalone reasoning item carrier must narrow")

	instructionsCall := aipapi.Call{
		Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{{Kind: aipapi.PartReasoning, Reasoning: malformed}}}},
		Items: []aipapi.Item{
			geminiUserItem("hi"),
			{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{
				geminiReasoningPart("plan", []byte("sig-1")),
				{Kind: aipapi.ContentPartText, Text: "answer"},
			}},
		},
	}
	require.False(t, geminiReplayClaimed(t, instructionsCall), "instruction part carrier must narrow")

	toolResultCall := aipapi.Call{Items: []aipapi.Item{
		geminiUserItem("hi"),
		{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "c1", Name: "search", Parts: []aipapi.ContentPart{
			{Kind: aipapi.ContentPartReasoning, Reasoning: malformed},
		}}},
	}}
	require.False(t, geminiReplayClaimed(t, toolResultCall), "tool-result part carrier must narrow")
}

func TestGeminiReplaySupportKeptWhenOnlyForeignCarrierMalformed(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{Items: []aipapi.Item{
		geminiUserItem("hi"),
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{
			{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: "foreign", Opaque: []byte(`123`)}},
			geminiReasoningPart("plan", []byte("sig-1")),
			{Kind: aipapi.ContentPartText, Text: "answer"},
		}},
	}}
	require.True(t, geminiReplayClaimed(t, call), "foreign-dialect carriers must not withhold the gemini claim")
}

func TestGeminiWire_malformedOpaqueHardErrorsEvenWithValidSignature(t *testing.T) {
	t.Parallel()
	// Encoder defense (dual-carrier fail-closed): admission narrowing now
	// covers admission, but a direct encoder call still fails closed.
	call := geminiContentCall(&aipapi.ReasoningPart{
		Dialect:   aipapi.ReasoningDialectGeminiThoughtV1,
		Text:      "plan",
		Opaque:    []byte(`123`),
		Signature: base64.StdEncoding.EncodeToString([]byte("sig-1")),
	})
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.0-flash"}}
	_, err := geminigenerate.StreamParamsForCall(&call, cand)
	requireReasoningReplayUnsupported(t, err)
}

// Gemini reasoning in system instructions has no wire home (the encoder
// refuses it), so the per-call claim must withhold the dialect for such
// calls: admission then strips/rejects explicitly instead of admitting
// losslessly and failing in the encoder.
func TestGeminiReplaySupportWithheldForInstructionsReasoning(t *testing.T) {
	t.Parallel()
	validSig := base64.StdEncoding.EncodeToString([]byte("sig-1"))
	call := geminiContentCall(&aipapi.ReasoningPart{
		Dialect:   aipapi.ReasoningDialectGeminiThoughtV1,
		Text:      "plan",
		Signature: validSig,
	})
	call.Instructions = []aipapi.Message{{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{
		{Kind: aipapi.PartText, Text: "be kind"},
		{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{
			Dialect:   aipapi.ReasoningDialectGeminiThoughtV1,
			Text:      "secret",
			Signature: validSig,
		}},
	}}}
	require.False(t, geminiReplayClaimed(t, call), "instructions reasoning must withhold the claim")

	control := geminiContentCall(&aipapi.ReasoningPart{
		Dialect:   aipapi.ReasoningDialectGeminiThoughtV1,
		Text:      "plan",
		Signature: validSig,
	})
	require.True(t, geminiReplayClaimed(t, control), "message reasoning alone keeps the claim")
}
