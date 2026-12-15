package secretguard

import (
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/testkit/blobfixture"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestRawResultPresence_EmptyRawDoesNotHideLaterToolOutput(t *testing.T) {
	t.Parallel()
	for _, spilled := range []bool{false, true} {
		empty := &aipapi.ToolResultItem{CallID: "a", RawOutput: true}
		if spilled {
			empty.OutputBlob, _ = blobfixture.New(t, "")
		}
		call := &aipapi.Call{Items: []aipapi.Item{
			{Kind: aipapi.ItemKindToolResult, ToolResult: empty},
			{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "b", Output: "later"}},
		}}
		fragments := walkLogicalFragments(call, newScanBudget(1024))
		require.Len(t, fragments, 1)
		require.Equal(t, "later", fragments[0].Text)
	}
}

func TestRawResultPresence_SecretRedactionKeepsJSONCarrier(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{"\"secret\\u0031\"", "{\"key\":\"secret\"}", "[\"secret\"]"} {
		for _, spilled := range []bool{false, true} {
			result := &aipapi.ToolResultItem{CallID: "c", Output: raw, RawOutput: true}
			if spilled {
				result.OutputBlob, _ = blobfixture.New(t, raw)
				result.Output = ""
			}
			call := &aipapi.Call{Items: []aipapi.Item{
				{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "c", Name: "work", Arguments: "{}"}},
				{Kind: aipapi.ItemKindToolResult, ToolResult: result},
			}}
			budget := newScanBudget(1024)
			fragments := walkLogicalFragments(call, budget)
			require.Len(t, fragments, 1)
			require.Equal(t, FragmentJSON, fragments[0].Kind, "raw JSON needs existing decoded-scalar matching and JSON-safe replacement")
			require.Equal(t, len(raw), budget.used)
			replacement := strings.ReplaceAll(raw, "secret", "redacted")
			fragments[0].replace([]byte(replacement))
			require.True(t, result.RawOutput)
			require.Equal(t, replacement, result.Output)
			require.Nil(t, result.OutputBlob)
			view, err := aipapi.ProjectItemsToLegacyView(*call, aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{}))
			require.NoError(t, err)
			require.Equal(t, replacement, string(view.Messages[1].Parts[0].Content))
			require.Empty(t, view.Messages[1].Parts[0].Text)
		}
	}
}
