package canonicaljson_test

import (
	"bytes"
	"testing"

	"github.com/aiproxer/aiproxer/internal/canonicaljson"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestCustomSpelling_IdentityRetainsDocument(t *testing.T) {
	call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "c", Name: "work", CustomTool: true, Arguments: "a", CustomArgumentJSON: `"\u0061"`}}}}
	plain := aipapi.CloneCall(call)
	plain.Items[0].ToolCall.CustomArgumentJSON = `"a"`
	for _, metering := range []bool{false, true} {
		a, ok := canonicaljson.SumCall(&call, metering)
		require.True(t, ok)
		b, ok := canonicaljson.SumCall(&plain, metering)
		require.True(t, ok)
		require.NotEqual(t, a, b, "equal decoded text must not erase the retained document")
	}
	var encoded bytes.Buffer
	_, err := canonicaljson.WriteItemJSON(&encoded, call.Items[0])
	require.NoError(t, err)
	require.Equal(t, `{"kind":"tool_call","tool_call":{"call_id":"c","name":"work","arguments":"a","custom_argument_json":"\"\\u0061\"","custom_tool":true}}`, encoded.String())
}

func TestCustomSpelling_UnmarkedPreimagesStayByteIdentical(t *testing.T) {
	for _, tc := range []struct {
		item aipapi.Item
		want string
	}{
		{aipapi.Item{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "c", Name: "work", Arguments: ` { "x":1 } `}}, `{"kind":"tool_call","tool_call":{"call_id":"c","name":"work","arguments":" { \"x\":1 } "}}`},
		{aipapi.Item{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "c", Name: "work", Arguments: "a", CustomTool: true}}, `{"kind":"tool_call","tool_call":{"call_id":"c","name":"work","arguments":"a","custom_tool":true}}`},
		{aipapi.Item{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "c", Name: "work", Output: ` "a" `, RawOutput: true}}, `{"kind":"tool_result","tool_result":{"call_id":"c","name":"work","output":" \"a\" ","raw_output":true}}`},
		{aipapi.Item{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "c", Name: "work", CustomOutput: []byte(`"\u0061"`)}}, `{"kind":"tool_result","tool_result":{"call_id":"c","name":"work","custom_output":"\u0061"}}`},
	} {
		var encoded bytes.Buffer
		_, err := canonicaljson.WriteItemJSON(&encoded, tc.item)
		require.NoError(t, err)
		require.Equal(t, tc.want, encoded.String())
	}
}
