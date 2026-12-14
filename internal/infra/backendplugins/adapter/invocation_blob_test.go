package adapter_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/infra/backendplugins/adapter"
	"github.com/aiproxer/aiproxer/internal/testkit/blobfixture"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestInvocationFromCall_MaterializesItemBlobPayloads(t *testing.T) {
	t.Parallel()
	const text = " literal \"payload\" "
	textBlob, withdraw := blobfixture.New(t, text)
	inline := aipapi.Call{
		ID:           "req-1",
		Session:      aipapi.SessionRef{ALegID: "aleg-1"},
		Invocation:   aipapi.Invocation{Operation: aipapi.OperationOpenAIResponses},
		Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart(text)}}},
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, ID: "msg-1", Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}},
			{Kind: aipapi.ItemKindToolCall, ID: "tc-1", ToolCall: &aipapi.ToolCallItem{CallID: "call_1", Name: "lookup", Arguments: `{"id":"w1"}`}},
			{Kind: aipapi.ItemKindToolResult, ID: "tr-1", ToolResult: &aipapi.ToolResultItem{CallID: "call_1", Name: "lookup", Output: text}},
		},
	}
	call := aipapi.CloneCall(inline)
	call.Instructions[0].Parts[0].Text, call.Instructions[0].Parts[0].TextBlob = "", textBlob
	result := call.Items[2].ToolResult
	result.Output, result.OutputBlob = "", textBlob
	want, err := adapter.InvocationFromCall(inline, testCand(), orderedNegotiation())
	require.NoError(t, err)
	wantWire, err := backendplugin.InvocationToProto(want)
	require.NoError(t, err)

	for range 2 {
		got, err := adapter.InvocationFromCall(call, testCand(), orderedNegotiation())
		require.NoError(t, err)
		wire, err := backendplugin.InvocationToProto(got)
		require.NoError(t, err)
		require.True(t, proto.Equal(wantWire, wire), "protobuf invocation differs from inline delivery")
		inv, err := backendplugin.InvocationFromProto(wire)
		require.NoError(t, err)
		decoded, err := backendplugin.CallFromInvocation(inv)
		require.NoError(t, err)
		require.True(t, decoded.HasItemAuthority())
		require.Len(t, decoded.Items, 3)
		require.Equal(t, aipapi.ItemKindToolResult, decoded.Items[2].Kind)
		require.NotNil(t, decoded.Items[2].ToolResult)
		require.Equal(t, text, decoded.Items[2].ToolResult.Output)
	}
	require.Same(t, textBlob, result.OutputBlob)

	withdraw()
	got, err := adapter.InvocationFromCall(call, testCand(), orderedNegotiation())
	require.ErrorIs(t, err, aipapi.ErrContentBlobRead)
	require.NotContains(t, err.Error(), "private-fixture")
	require.Zero(t, got)
}

func TestInvocationFromCall_RejectsUnsupportedCustomBlobWithoutReadingIt(t *testing.T) {
	t.Parallel()
	blob, withdraw := blobfixture.New(t, `"custom result"`)
	withdraw()
	call := aipapi.Call{Items: []aipapi.Item{{
		Kind:       aipapi.ItemKindToolResult,
		ToolResult: &aipapi.ToolResultItem{CallID: "call_1", Name: "lookup", CustomOutputBlob: blob},
	}}}
	got, err := adapter.InvocationFromCall(call, testCand(), backendplugin.Negotiation{})
	var reject *aipapi.RejectError
	require.ErrorAs(t, err, &reject)
	require.Equal(t, []aipapi.Capability{aipapi.CapabilityCustomTools}, reject.Missing)
	require.Zero(t, got)
}
