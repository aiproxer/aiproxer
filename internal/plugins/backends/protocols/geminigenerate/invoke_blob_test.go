package geminigenerate_test

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/geminigenerate"
	"github.com/aiproxer/aiproxer/internal/testkit/blobfixture"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestStreamParamsForCall_MaterializesBlobPayloads(t *testing.T) {
	t.Parallel()
	text, withdraw := blobfixture.New(t, " ☃ \"payload\"\n")
	raw, _ := blobfixture.New(t, `[1,true]`)
	call := aipapi.Call{
		Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{{Kind: aipapi.PartText, TextBlob: text}}}},
		Messages: []aipapi.Message{
			{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartText, TextBlob: text}}},
			{Role: aipapi.RoleTool, Parts: []aipapi.Part{{Kind: aipapi.PartToolResult, ToolCallID: "call_1", ToolName: "lookup", TextBlob: text}}},
			{Role: aipapi.RoleTool, Parts: []aipapi.Part{{Kind: aipapi.PartToolResult, ToolCallID: "call_2", ToolName: "lookup", ContentBlob: raw}}},
		},
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.5-flash"}}
	inline := aipapi.CloneCall(call)
	for _, p := range []*aipapi.Part{&inline.Instructions[0].Parts[0], &inline.Messages[0].Parts[0], &inline.Messages[1].Parts[0]} {
		p.Text, p.TextBlob = " ☃ \"payload\"\n", nil
	}
	inline.Messages[2].Parts[0].Content, inline.Messages[2].Parts[0].ContentBlob = json.RawMessage(`[1,true]`), nil
	want, err := geminigenerate.StreamParamsForCall(&inline, cand)
	require.NoError(t, err)
	for range 2 {
		got, err := geminigenerate.StreamParamsForCall(&call, cand)
		require.NoError(t, err)
		require.Equal(t, want, got)
		require.Equal(t, map[string]any{"output": " ☃ \"payload\"\n"}, got.Contents[1].Parts[0].FunctionResponse.Response)
		require.Equal(t, map[string]any{"output": []any{float64(1), true}}, got.Contents[2].Parts[0].FunctionResponse.Response)
	}
	require.Same(t, text, call.Messages[0].Parts[0].TextBlob)

	withdraw()
	got, err := geminigenerate.StreamParamsForCall(&call, cand)
	require.ErrorIs(t, err, aipapi.ErrContentBlobRead)
	require.NotContains(t, err.Error(), "private-fixture")
	require.Zero(t, got)
}
