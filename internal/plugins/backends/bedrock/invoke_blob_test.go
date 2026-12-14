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
		Items:        []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleSystem, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: text}}}, {Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: text}}}, {Kind: aipapi.ItemKindToolCall, ID: "m3", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "call_1", Name: "lookup", Arguments: "{}"}}, {Kind: aipapi.ItemKindToolResult, ID: "m4", Status: aipapi.ItemStatusCompleted, ToolResult: &aipapi.ToolResultItem{CallID: "call_1", OutputBlob: raw, RawOutput: true}}},
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "model"}}
	inline := aipapi.CloneCall(call)
	inline.Instructions[0].Parts[0].Text, inline.Instructions[0].Parts[0].TextBlob = " ☃ \"payload\"\n", nil
	for i := range 2 {
		inline.Items[i].Content[0].Text, inline.Items[i].Content[0].TextBlob = " ☃ \"payload\"\n", nil
	}
	inline.Items[3].ToolResult.Output, inline.Items[3].ToolResult.OutputBlob = string(json.RawMessage(` { "x" : [1, true] } `)), nil
	want, err := backend.ConverseStreamInputForCall(&inline, cand)
	require.NoError(t, err)
	for range 2 {
		got, err := backend.ConverseStreamInputForCall(&call, cand)
		require.NoError(t, err)
		require.Equal(t, want, got)
		result, ok := got.Messages[2].Content[0].(*types.ContentBlockMemberToolResult)
		require.True(t, ok)
		require.Equal(t, &types.ToolResultContentBlockMemberText{Value: ` { "x" : [1, true] } `}, result.Value.Content[0])
	}
	require.Same(t, text, call.Items[1].Content[0].TextBlob)

	withdraw()
	got, err := backend.ConverseStreamInputForCall(&call, cand)
	require.ErrorIs(t, err, aipapi.ErrContentBlobRead)
	require.NotContains(t, err.Error(), "private-fixture")
	require.Nil(t, got)
}
