package adapter_test

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/internal/infra/backendplugins/adapter"
	"github.com/aiproxer/aiproxer/internal/testkit/blobfixture"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestInvocationFromCall_MaterializesLegacyBlobPayloads(t *testing.T) {
	t.Parallel()
	const text = " literal \"payload\" "
	const raw = ` { "x" : [1, true] } `
	textBlob, withdraw := blobfixture.New(t, text)
	rawBlob, _ := blobfixture.New(t, raw)
	inline := legacyTestCall()
	inline.Instructions = []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart(text)}}}
	inline.Messages = append(inline.Messages, aipapi.Message{Role: aipapi.RoleTool, Parts: []aipapi.Part{{
		Kind: aipapi.PartToolResult, ToolCallID: "call_1", ToolName: "lookup", Text: text, Content: json.RawMessage(raw),
	}}})
	call := aipapi.CloneCall(inline)
	call.Instructions[0].Parts[0].Text, call.Instructions[0].Parts[0].TextBlob = "", textBlob
	p := &call.Messages[1].Parts[0]
	p.Text, p.TextBlob, p.Content, p.ContentBlob = "", textBlob, nil, rawBlob
	want, err := adapter.InvocationFromCall(inline, testCand(), backendplugin.Negotiation{})
	require.NoError(t, err)
	wantWire, err := backendplugin.InvocationToProto(want)
	require.NoError(t, err)

	for range 2 {
		got, err := adapter.InvocationFromCall(call, testCand(), backendplugin.Negotiation{})
		require.NoError(t, err)
		wire, err := backendplugin.InvocationToProto(got)
		require.NoError(t, err)
		require.True(t, proto.Equal(wantWire, wire), "protobuf invocation differs from inline delivery")
		inv, err := backendplugin.InvocationFromProto(wire)
		require.NoError(t, err)
		decoded, err := backendplugin.CallFromInvocation(inv)
		require.NoError(t, err)
		require.Equal(t, text, decoded.Messages[1].Parts[0].Text)
		require.Equal(t, raw, string(decoded.Messages[1].Parts[0].Content))
	}
	require.Same(t, rawBlob, p.ContentBlob)

	withdraw()
	got, err := adapter.InvocationFromCall(call, testCand(), backendplugin.Negotiation{})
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
