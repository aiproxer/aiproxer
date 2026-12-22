package geminigenerate_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/geminigenerate"
	geminife "github.com/aiproxer/aiproxer/internal/plugins/frontends/gemini"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
	"google.golang.org/genai"
)

func geminiSigCarrier(sig []byte) []byte {
	raw, _ := json.Marshal(base64.StdEncoding.EncodeToString(sig))
	return raw
}

func geminiReasoningPart(text string, sig []byte) aipapi.ContentPart {
	rp := &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectGeminiThoughtV1, Text: text}
	if sig != nil {
		rp.Opaque = geminiSigCarrier(sig)
	}
	return aipapi.ContentPart{Kind: aipapi.ContentPartReasoning, Reasoning: rp}
}

func geminiUserItem(text string) aipapi.Item {
	return aipapi.Item{
		Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser,
		Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}},
	}
}

func TestGeminiBackend_declaresThoughtReplaySupport(t *testing.T) {
	t.Parallel()
	be := geminigenerate.NewBackend(geminigenerate.Config{APIKey: "test-key"})
	call := aipapi.Call{}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.5-flash"}}
	support := execbackend.EffectiveReplaySupport(context.Background(), be, call, cand)
	require.Contains(t, support.Dialects, aipapi.ReasoningDialectGeminiThoughtV1)
	require.Contains(t, geminigenerate.ModelCapabilities("gemini-2.5-flash"), aipapi.CapabilityReasoningReplay)
}

func partWireMap(t *testing.T, p *genai.Part) map[string]any {
	t.Helper()
	raw, err := json.Marshal(p)
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m))
	return m
}

func TestGeminiWire_thoughtTextAndSignature(t *testing.T) {
	t.Parallel()
	call := &aipapi.Call{Items: []aipapi.Item{
		geminiUserItem("hi"),
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{
			geminiReasoningPart("plan", []byte("sig-1")),
			{Kind: aipapi.ContentPartText, Text: "answer"},
		}},
	}}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.0-flash"}}
	sp, err := geminigenerate.StreamParamsForCall(call, cand)
	require.NoError(t, err)
	require.Len(t, sp.Contents, 2)
	require.Len(t, sp.Contents[1].Parts, 2)
	require.Equal(t, map[string]any{
		"text":             "plan",
		"thought":          true,
		"thoughtSignature": base64.StdEncoding.EncodeToString([]byte("sig-1")),
	}, partWireMap(t, sp.Contents[1].Parts[0]))
	require.Equal(t, map[string]any{"text": "answer"}, partWireMap(t, sp.Contents[1].Parts[1]))
}

func TestGeminiWire_signatureOnlyBeforeToolCallAttachesToFunctionCall(t *testing.T) {
	t.Parallel()
	call := &aipapi.Call{Items: []aipapi.Item{
		geminiUserItem("hi"),
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{
			geminiReasoningPart("", []byte("sig-call")),
		}},
		{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "c1", Name: "search", Arguments: `{"q":"x"}`}},
	}}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.0-flash"}}
	sp, err := geminigenerate.StreamParamsForCall(call, cand)
	require.NoError(t, err)
	require.Len(t, sp.Contents, 2)
	// No standalone empty thought part: the signature rides the functionCall part.
	require.Len(t, sp.Contents[1].Parts, 1)
	require.Equal(t, map[string]any{
		"functionCall":     map[string]any{"id": "c1", "name": "search", "args": map[string]any{"q": "x"}},
		"thoughtSignature": base64.StdEncoding.EncodeToString([]byte("sig-call")),
	}, partWireMap(t, sp.Contents[1].Parts[0]))
}

// A signature-only part immediately before a text part rides that text
// part (the vendor same-part {text, thoughtSignature} shape FE decode
// split apart), instead of a standalone data-less thought part.
func TestGeminiWire_signatureOnlyBeforeTextAttachesToTextPart(t *testing.T) {
	t.Parallel()
	call := &aipapi.Call{Items: []aipapi.Item{
		geminiUserItem("hi"),
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{
			geminiReasoningPart("", []byte("sig-solo")),
			{Kind: aipapi.ContentPartText, Text: "answer"},
		}},
	}}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.0-flash"}}
	sp, err := geminigenerate.StreamParamsForCall(call, cand)
	require.NoError(t, err)
	require.Len(t, sp.Contents[1].Parts, 1)
	p := sp.Contents[1].Parts[0]
	require.False(t, p.Thought)
	require.Equal(t, "answer", p.Text)
	require.Equal(t, []byte("sig-solo"), p.ThoughtSignature)
}

func TestGeminiWire_functionResponseSignatureDistinctAndAttached(t *testing.T) {
	t.Parallel()
	call := &aipapi.Call{Items: []aipapi.Item{
		geminiUserItem("hi"),
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{
			geminiReasoningPart("", []byte("sig-call")),
		}},
		{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "c1", Name: "search", Arguments: `{}`}},
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{
			geminiReasoningPart("", []byte("sig-response")),
		}},
		{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "c1", Name: "search", Output: `{"r":1}`}},
	}}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.0-flash"}}
	sp, err := geminigenerate.StreamParamsForCall(call, cand)
	require.NoError(t, err)
	// Model content: signature attached to functionCall.
	require.Equal(t, base64.StdEncoding.EncodeToString([]byte("sig-call")),
		partWireMap(t, sp.Contents[1].Parts[0])["thoughtSignature"])
	// User content: response signature on the functionResponse part, not merged.
	last := sp.Contents[len(sp.Contents)-1]
	require.Len(t, last.Parts, 1)
	require.Equal(t, map[string]any{
		"functionResponse": map[string]any{"id": "c1", "name": "search", "response": map[string]any{"r": float64(1)}},
		"thoughtSignature": base64.StdEncoding.EncodeToString([]byte("sig-response")),
	}, partWireMap(t, last.Parts[0]))
}

func TestGeminiRoundTrip_FEDecodeToBEParams(t *testing.T) {
	t.Parallel()
	callSig := base64.StdEncoding.EncodeToString([]byte("sig-call"))
	respSig := base64.StdEncoding.EncodeToString([]byte("sig-response"))
	body := []byte(`{"contents":[` +
		`{"role":"user","parts":[{"text":"hi"}]},` +
		`{"role":"model","parts":[{"text":"plan","thought":true},{"functionCall":{"name":"search","args":{"q":"x"}},"thoughtSignature":"` + callSig + `"}]},` +
		`{"role":"user","parts":[{"functionResponse":{"name":"search","response":{"r":1}},"thoughtSignature":"` + respSig + `"}]}` +
		`]}`)
	dec, err := geminife.DecodeGenerateContentRequest(body, geminife.DecodeOptions{
		RouteSelector: "stub:gemini-2.0-flash", Model: "gemini-2.0-flash",
	})
	require.NoError(t, err)
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.0-flash"}}
	sp, err := geminigenerate.StreamParamsForCall(dec.Call, cand)
	require.NoError(t, err)
	require.Len(t, sp.Contents, 3)
	// Model turn: thought part, then functionCall carrying its signature.
	require.Len(t, sp.Contents[1].Parts, 2)
	require.Equal(t, map[string]any{"text": "plan", "thought": true}, partWireMap(t, sp.Contents[1].Parts[0]))
	fc := partWireMap(t, sp.Contents[1].Parts[1])
	require.Equal(t, callSig, fc["thoughtSignature"])
	require.Contains(t, fc, "functionCall")
	// User turn: response signature distinct, on the functionResponse part.
	require.Len(t, sp.Contents[2].Parts, 1)
	fr := partWireMap(t, sp.Contents[2].Parts[0])
	require.Equal(t, respSig, fr["thoughtSignature"])
	require.Contains(t, fr, "functionResponse")
}

func TestGeminiWire_thoughtTextWithoutSignature(t *testing.T) {
	t.Parallel()
	call := &aipapi.Call{Items: []aipapi.Item{
		geminiUserItem("hi"),
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{
			geminiReasoningPart("plan only", nil),
			{Kind: aipapi.ContentPartText, Text: "answer"},
		}},
	}}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.0-flash"}}
	sp, err := geminigenerate.StreamParamsForCall(call, cand)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"text": "plan only", "thought": true}, partWireMap(t, sp.Contents[1].Parts[0]))
}

// Reasoning in system instructions has no wire representation: the encoder
// must refuse it explicitly (admission strips/rejects upstream; direct
// callers bypassing admission fail closed) instead of silently joining
// only the text parts and dropping thought/signature content.
func TestGeminiWire_reasoningInSystemInstructionFailsClosed(t *testing.T) {
	t.Parallel()
	call := &aipapi.Call{
		// Assistant-role instructions pass call validation (reasoning is
		// allowed on assistant messages), so this is the shape that reached
		// buildSystemInstruction and was silently dropped.
		Instructions: []aipapi.Message{{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{
			{Kind: aipapi.PartText, Text: "be kind"},
			{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{
				Dialect:   aipapi.ReasoningDialectGeminiThoughtV1,
				Text:      "secret-thought",
				Signature: "secret-sig",
			}},
		}}},
		Items: []aipapi.Item{
			geminiUserItem("hi"),
			{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "answer"}}},
		},
	}
	_, err := geminiStreamParams(t, call)
	require.Error(t, err)
	require.Contains(t, err.Error(), "system instruction")
	require.NotContains(t, err.Error(), "secret")
}
