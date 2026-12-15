package aipapi_test

import (
	"bytes"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestRawResultPresence_CandidateRoundTrip(t *testing.T) {
	orderedTarget := aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems), aipapi.ReasoningReplaySupport{})
	legacyTarget := aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{})
	for _, raw := range []string{"", "{}", " [ 1,\"x\" ] ", "\"contents\"", "\"\"", " 1.20e+3 ", "false", " null ", " \t\r\n", "{unfinished"} {
		for _, spilled := range []bool{false, true} {
			t.Run(raw+map[bool]string{false: "/inline", true: "/blob"}[spilled], func(t *testing.T) {
				part := aipapi.Part{Kind: aipapi.PartToolResult, ToolCallID: "c", ToolName: "work", Content: []byte(raw)}
				if spilled {
					part.ContentBlob = contentBlob(t, &testBlobSource{blobString: blobString(raw)})
					part.Content = nil
				}
				messages := []aipapi.Message{
					{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartJSON, ToolCallID: "c", ToolName: "work", Content: []byte("{}")}}},
					{Role: aipapi.RoleTool, Parts: []aipapi.Part{part}},
				}
				source := envelopeCall(t, nil, messages)
				ordered, err := aipapi.AdaptCallForCandidate(aipapi.CloneCall(source), orderedTarget)
				require.NoError(t, err)
				sibling := aipapi.CloneCall(ordered)
				inline, err := aipapi.MaterializeBlobs(ordered)
				require.NoError(t, err)
				require.Equal(t, raw, inline.Items[1].ToolResult.Output, "raw bytes must not be decoded to text")
				view, err := aipapi.ProjectItemsToLegacyView(inline, legacyTarget)
				require.NoError(t, err)
				result := view.Messages[1].Parts[0]
				require.NotNil(t, result.Content, "zero-byte raw content remains present")
				require.True(t, bytes.Equal([]byte(raw), result.Content))
				require.Empty(t, result.Text)
				view.Messages[1].Parts[0].Content = append(view.Messages[1].Parts[0].Content, 'x')
				siblingInline, err := aipapi.MaterializeBlobs(sibling)
				require.NoError(t, err)
				require.Equal(t, raw, siblingInline.Items[1].ToolResult.Output, "siblings must not alias")
				require.Equal(t, int64(len(raw)), sibling.Items[1].ToolResult.OutputLen())

				text := aipapi.Call{Items: []aipapi.Item{
					{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "c", Name: "work", Arguments: "{}"}},
					{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "c", Name: "work", Output: raw}},
				}}
				textItems, err := aipapi.AdaptCallForCandidate(aipapi.CloneCall(text), orderedTarget)
				require.NoError(t, err)
				require.NotEqual(t, inline.Items[1].ToolResult, textItems.Items[1].ToolResult, "raw and equal-looking text must be distinct even when empty")
				textView, err := aipapi.ProjectItemsToLegacyView(textItems, legacyTarget)
				require.NoError(t, err)
				require.Nil(t, textView.Messages[1].Parts[0].Content)
				require.Equal(t, raw, textView.Messages[1].Parts[0].Text)
			})
		}
	}
}

func TestRawResultPresence_RejectsConflictingEmptyRawUnion(t *testing.T) {
	for _, result := range []*aipapi.ToolResultItem{
		{CallID: "c", RawOutput: true, Parts: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "conflict"}}},
		{CallID: "c", RawOutput: true, CustomOutput: []byte("\"custom\"")},
		{CallID: "c", RawOutput: true, CustomOutput: []byte{}},
		{CallID: "c", RawOutput: true, CustomOutputBlob: contentBlob(t, blobString(""))},
		{CallID: "c", RawOutput: true, ProviderItemID: "provider"},
	} {
		call := aipapi.Call{Items: []aipapi.Item{
			{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "c", Name: "work", Arguments: "{}"}},
			{Kind: aipapi.ItemKindToolResult, ToolResult: result},
		}}
		var invalid *aipapi.ValidationError
		require.ErrorAs(t, call.Validate(), &invalid)
		require.Equal(t, "Items[1].ToolResult", invalid.Field)
		_, err := aipapi.ProjectItemsToLegacyView(call, aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{}))
		require.ErrorAs(t, err, &invalid)
	}
}
