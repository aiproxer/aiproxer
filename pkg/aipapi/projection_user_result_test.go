package aipapi_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestUserResultProjection_EnvelopeAndCorrelation(t *testing.T) {
	call := aipapi.Call{Messages: []aipapi.Message{
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{
			{Kind: aipapi.PartJSON, ToolCallID: "a", ToolName: "work", Content: []byte("{}")},
			{Kind: aipapi.PartJSON, ToolCallID: "b", ToolName: "work", Content: []byte("{}")},
		}},
		{Role: aipapi.RoleUser, Name: new("results"), Metadata: map[string]string{"trace": "private"}, Parts: []aipapi.Part{
			{Kind: aipapi.PartToolResult, ToolCallID: "a"},
			{Kind: aipapi.PartToolResult, ToolCallID: "b", Text: " second\n"},
			aipapi.TextPart("continue"),
		}},
	}}
	before := aipapi.CloneCall(call)
	ordered, positions, err := aipapi.AdaptCallForCandidateWithPositions(call, envelopeTarget(true))
	require.NoError(t, err)
	require.NoError(t, ordered.Validate())
	require.Nil(t, positions, "expanded messages cannot claim one-to-one positions")
	require.Len(t, ordered.Items, 5)
	require.Equal(t, &aipapi.ToolResultItem{CallID: "a"}, ordered.Items[2].ToolResult)
	require.Equal(t, &aipapi.ToolResultItem{CallID: "b", Output: " second\n"}, ordered.Items[3].ToolResult)
	require.Equal(t, aipapi.RoleUser, ordered.Items[2].MessageEnvelope.Role)
	require.Equal(t, 3, ordered.Items[2].MessageEnvelope.Count)
	restored, positions, err := aipapi.AdaptCallForCandidateWithPositions(ordered, envelopeTarget(false))
	require.NoError(t, err)
	require.NoError(t, restored.Validate())
	require.Nil(t, positions)
	require.Equal(t, before.Messages, restored.Messages)
	restored.Messages[1].Metadata["trace"] = "changed"
	require.Equal(t, "private", ordered.Items[2].MessageEnvelope.Metadata["trace"])
	require.Equal(t, before, call)

	orphan := aipapi.CloneCall(ordered)
	orphan.Items[2].ToolResult.CallID = "missing"
	require.ErrorContains(t, orphan.Validate(), "orphan tool result")
}

func TestEmptyResultValidation_RemainsNarrow(t *testing.T) {
	for _, kind := range []aipapi.ContentPartKind{aipapi.ContentPartText, aipapi.ContentPartJSON, aipapi.ContentPartToolResult} {
		part := aipapi.ContentPart{Kind: kind}
		t.Run(string(kind), func(t *testing.T) {
			call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{part}}}}
			require.ErrorContains(t, call.Validate(), "non-empty Text")
			call.Items = []aipapi.Item{
				{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "a", Name: "work", Arguments: "{}"}},
				{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "a", Parts: []aipapi.ContentPart{part}}},
			}
			require.ErrorContains(t, call.Validate(), "non-empty Text")
		})
	}
	call := aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("")}}}}
	require.ErrorContains(t, call.Validate(), "non-empty Text")
	call.Messages[0].Parts = []aipapi.Part{{Kind: aipapi.PartToolResult}}
	require.ErrorContains(t, call.Validate(), "requires ToolCallID")
}
