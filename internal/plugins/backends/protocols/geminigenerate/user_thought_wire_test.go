package geminigenerate_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/geminigenerate"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func geminiStreamParams(t *testing.T, call *aipapi.Call) (geminigenerate.StreamParams, error) {
	t.Helper()
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.0-flash"}}
	return geminigenerate.StreamParamsForCall(call, cand)
}

// User-turn thought emission is only legitimate via the functionResponse
// attachment path: a signature-only reasoning part immediately preceding a
// tool result attaches to the functionResponse part. Any thought part that
// survives attachment in a user content fails closed instead of emitting a
// user-role thought part on the wire.
func TestGeminiWire_userThoughtTextFailsClosed(t *testing.T) {
	t.Parallel()
	call := &aipapi.Call{Items: []aipapi.Item{
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{
			geminiReasoningPart("user thought", []byte("sig-1")),
			{Kind: aipapi.ContentPartText, Text: "hi"},
		}},
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "answer"}}},
	}}
	_, err := geminiStreamParams(t, call)
	require.Error(t, err)
	require.Contains(t, err.Error(), "thought part in user")
	var rej *aipapi.RejectError
	require.ErrorAs(t, err, &rej, "surviving user thought parts are a client-class reject, not an unclassified attempt error")
}

// A user-turn signature-only part immediately before an inline-data part
// rides that media part (stock {inlineData, thoughtSignature} shape).
func TestGeminiWire_userSignatureOnlyBeforeInlineAttachesToInlineData(t *testing.T) {
	t.Parallel()
	call := &aipapi.Call{Items: []aipapi.Item{
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{
			geminiReasoningPart("", []byte("sig-1")),
			{Kind: aipapi.ContentPartImageRef, ImageRef: "data:image/png;base64,QUJD", ImageMIME: "image/png"},
		}},
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "answer"}}},
	}}
	sp, err := geminiStreamParams(t, call)
	require.NoError(t, err)
	require.Len(t, sp.Contents[0].Parts, 1)
	p := sp.Contents[0].Parts[0]
	require.NotNil(t, p.InlineData)
	require.Equal(t, []byte("sig-1"), p.ThoughtSignature)
}

// A user-turn signature-only part immediately before a text part rides
// that text part (the vendor same-part shape decode split apart), so no
// thought part survives in user content. (Admission does not
// placement-check native-dialect reasoning; decode/encoder own placement.)
func TestGeminiWire_userSignatureOnlyBeforeTextAttachesToTextPart(t *testing.T) {
	t.Parallel()
	call := &aipapi.Call{Items: []aipapi.Item{
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{
			geminiReasoningPart("", []byte("sig-1")),
			{Kind: aipapi.ContentPartText, Text: "hi"},
		}},
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "answer"}}},
	}}
	sp, err := geminiStreamParams(t, call)
	require.NoError(t, err)
	require.Len(t, sp.Contents, 2)
	require.Len(t, sp.Contents[0].Parts, 1)
	p := sp.Contents[0].Parts[0]
	require.False(t, p.Thought)
	require.Equal(t, "hi", p.Text)
	require.Equal(t, []byte("sig-1"), p.ThoughtSignature)
}

func TestGeminiWire_twoUserSignaturesBeforeOneToolResultFailClosed(t *testing.T) {
	t.Parallel()
	call := &aipapi.Call{Items: []aipapi.Item{
		geminiUserItem("hi"),
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{
			geminiReasoningPart("", []byte("sig-call")),
		}},
		{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "c1", Name: "search", Arguments: `{}`}},
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{
			geminiReasoningPart("", []byte("sig-a")),
			geminiReasoningPart("", []byte("sig-b")),
		}},
		{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "c1", Name: "search", Output: `{"r":1}`}},
	}}
	_, err := geminiStreamParams(t, call)
	require.Error(t, err)
	require.Contains(t, err.Error(), "thought part in user")
}
