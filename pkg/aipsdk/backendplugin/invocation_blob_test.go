package backendplugin_test

import (
	"strconv"
	"testing"

	"github.com/aiproxer/aiproxer/internal/testkit/blobfixture"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestApplyCallWireMetadataWithNegotiation_MaterializesOrderedBlobPayloads(t *testing.T) {
	t.Parallel()
	text, _ := blobfixture.New(t, " literal \"payload\" ")
	data, withdraw := blobfixture.New(t, "aGVsbG8=")
	inline := aipapi.Call{Items: []aipapi.Item{
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{
			{Kind: aipapi.ContentPartText, Text: " literal \"payload\" "},
			{Kind: aipapi.ContentPartFileRef, FileRef: "https://example.test/report.pdf", FileName: "report.pdf", FileMIME: "application/pdf", FileData: "aGVsbG8="},
			{Kind: aipapi.ContentPartFileRef, FileName: "report.pdf", FileMIME: "application/pdf", FileData: "aGVsbG8="},
		}},
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{
			{Kind: aipapi.ContentPartRefusal, Refusal: " literal \"payload\" "},
		}},
		{Kind: aipapi.ItemKindToolCall, ToolCall: toolCallItem("call_1", "lookup", []byte(`{}`))},
		{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "call_1", Name: "lookup", Output: " literal \"payload\" "}},
		{Kind: aipapi.ItemKindToolCall, ToolCall: toolCallItem("call_2", "lookup", []byte(`{}`))},
		{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "call_2", Name: "lookup", Parts: []aipapi.ContentPart{
			{Kind: aipapi.ContentPartText, Text: " literal \"payload\" "},
		}}},
	}}
	for i := range inline.Items {
		inline.Items[i].ID = "item-" + strconv.Itoa(i)
		inline.Items[i].Status = aipapi.ItemStatusCompleted
	}
	call := aipapi.CloneCall(inline)
	parts := call.Items[0].Content
	parts[0].Text, parts[0].TextBlob = "", text
	for i := 1; i < len(parts); i++ {
		parts[i].FileData, parts[i].FileDataBlob = "", data
	}
	refusal := &call.Items[1].Content[0]
	refusal.Refusal, refusal.RefusalBlob = "", text
	result := call.Items[3].ToolResult
	result.Output, result.OutputBlob = "", text
	resultPart := &call.Items[5].ToolResult.Parts[0]
	resultPart.Text, resultPart.TextBlob = "", text

	base := backendplugin.Invocation{RequestID: "req", AttemptID: "att", ALegID: "a", BLegID: "b", CanonicalModelID: "m"}
	want := base
	require.NoError(t, backendplugin.ApplyCallWireMetadataWithNegotiation(&want, inline, nil, exactNegotiation()))
	wantWire, err := backendplugin.InvocationToProto(want)
	require.NoError(t, err)
	for range 2 {
		got := base
		require.NoError(t, backendplugin.ApplyCallWireMetadataWithNegotiation(&got, call, nil, exactNegotiation()))
		wire, err := backendplugin.InvocationToProto(got)
		require.NoError(t, err)
		require.True(t, proto.Equal(wantWire, wire), "protobuf invocation differs from inline delivery")
	}
	got := base
	require.ErrorIs(t, backendplugin.ApplyCallWireMetadataWithNegotiation(&got, call, nil, orderedItemNegotiation()), backendplugin.ErrExactOpenResponsesUnsupported)
	require.Equal(t, base, got)
	withdraw()
	require.ErrorIs(t, backendplugin.ApplyCallWireMetadataWithNegotiation(&got, call, nil, orderedItemNegotiation()), backendplugin.ErrExactOpenResponsesUnsupported)
	err = backendplugin.ApplyCallWireMetadataWithNegotiation(&got, call, nil, exactNegotiation())
	require.ErrorIs(t, err, aipapi.ErrContentBlobRead)
	require.NotContains(t, err.Error(), "private-fixture")
	require.Equal(t, base, got)
}
