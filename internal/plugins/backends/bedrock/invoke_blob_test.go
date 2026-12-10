package bedrock_test

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/bedrock"
	"github.com/aiproxer/aiproxer/internal/testkit/blobfixture"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/stretchr/testify/require"
)

func TestConverseStreamInputForCall_MaterializesBlobPayloads(t *testing.T) {
	t.Parallel()
	text, withdraw := blobfixture.New(t, " ☃ \"payload\"\n")
	raw, _ := blobfixture.New(t, ` { "x" : [1, true] } `)
	call := aipapi.Call{
		Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{{Kind: aipapi.PartText, TextBlob: text}}}},
		Messages: []aipapi.Message{
			{Role: aipapi.RoleSystem, Parts: []aipapi.Part{{Kind: aipapi.PartText, TextBlob: text}}},
			{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartText, TextBlob: text}}},
			{Role: aipapi.RoleTool, Parts: []aipapi.Part{{Kind: aipapi.PartToolResult, ToolCallID: "call_1", ContentBlob: raw}}},
		},
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "model"}}
	inline := aipapi.CloneCall(call)
	for _, p := range []*aipapi.Part{&inline.Instructions[0].Parts[0], &inline.Messages[0].Parts[0], &inline.Messages[1].Parts[0]} {
		p.Text, p.TextBlob = " ☃ \"payload\"\n", nil
	}
	inline.Messages[2].Parts[0].Content, inline.Messages[2].Parts[0].ContentBlob = json.RawMessage(` { "x" : [1, true] } `), nil
	want, err := backend.ConverseStreamInputForCall(&inline, cand)
	require.NoError(t, err)
	for range 2 {
		got, err := backend.ConverseStreamInputForCall(&call, cand)
		require.NoError(t, err)
		require.Equal(t, want, got)
		result, ok := got.Messages[1].Content[0].(*types.ContentBlockMemberToolResult)
		require.True(t, ok)
		require.Equal(t, &types.ToolResultContentBlockMemberText{Value: ` { "x" : [1, true] } `}, result.Value.Content[0])
	}
	require.Same(t, text, call.Messages[1].Parts[0].TextBlob)

	withdraw()
	got, err := backend.ConverseStreamInputForCall(&call, cand)
	require.ErrorIs(t, err, aipapi.ErrContentBlobRead)
	require.NotContains(t, err.Error(), "private-fixture")
	require.Nil(t, got)
}
