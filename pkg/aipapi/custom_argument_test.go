package aipapi_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestCustomSpelling_RejectsAmbiguousDocument(t *testing.T) {
	for _, tc := range []aipapi.ToolCallItem{
		{Arguments: "a", CustomArgumentJSON: `"a"`},
		{CustomTool: true, Arguments: "a", CustomArgumentJSON: `"b"`},
		{CustomTool: true, CustomArgumentJSON: "null"},
		{CustomTool: true, CustomArgumentJSON: `[""]`},
		{CustomTool: true, Arguments: "a", CustomArgumentJSON: `"a" "a"`},
		{CustomTool: true, CustomArgumentJSON: string([]byte{'"', 0xff, '"'})},
		{CustomTool: true, Arguments: "a", CustomArgumentJSON: strings.Repeat(" ", aipapi.MaxPartJSONBytes) + `"a"`},
	} {
		tc.CallID, tc.Name = "c", "work"
		call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolCall, ToolCall: &tc}}}
		require.Error(t, call.Validate())
		_, err := aipapi.ProjectItemsToLegacyView(call, aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{}))
		require.Error(t, err)
	}
	tc := &aipapi.ToolCallItem{CallID: "c", Name: "work", CustomTool: true, Arguments: "a", CustomArgumentJSON: `"\u0061"`}
	item := aipapi.Item{Kind: aipapi.ItemKindToolCall, ToolCall: tc}
	full := item.PayloadBytes()
	tc.CustomArgumentJSON = ""
	require.Equal(t, 8, full-item.PayloadBytes())
	require.NoError(t, (aipapi.Call{Items: []aipapi.Item{item}}).Validate(), "native custom text has no original document")
}

func TestCustomSpelling_ExactInverse(t *testing.T) {
	for _, raw := range []string{`"\u0061"`, " \t\"a\"\n", `"\\\""`, `""`} {
		call := aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartJSON, ToolCallID: "c", ToolName: "work", CustomTool: true, Content: []byte(raw)}}}}}
		items, _, err := aipapi.ProjectLegacyToOrderedItems(call, aipapi.DefaultOrderedItemProjectionTarget())
		require.NoError(t, err)
		call.Messages[0].Parts[0].Content[0] = 'x'
		view, err := aipapi.ProjectItemsToLegacyView(aipapi.CloneCall(aipapi.Call{Items: items}), aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{}))
		require.NoError(t, err)
		require.Equal(t, raw, string(view.Messages[0].Parts[0].Content))
	}
}

func TestValidateCustomArgumentJSONEnforcesDecodedLimit(t *testing.T) {
	atLimit := strings.Repeat("a", aipapi.MaxToolParametersBytes)
	overLimit := atLimit + "a"
	for _, tc := range []struct {
		name string
		text string
		ok   bool
	}{
		{"at limit", atLimit, true},
		{"over limit", overLimit, false},
	} {
		encoded, err := json.Marshal(tc.text)
		require.NoError(t, err)
		item := aipapi.ToolCallItem{CallID: "c", Name: "f", CustomTool: true, Arguments: tc.text, CustomArgumentJSON: string(encoded)}
		err = item.ValidateCustomArgumentJSON()
		if tc.ok && err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !tc.ok && err == nil {
			t.Fatalf("%s must be rejected", tc.name)
		}
	}
}
