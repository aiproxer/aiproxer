package rewrite_test

import (
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/features/pathvirtualization"
	"github.com/aiproxer/aiproxer/internal/testkit/blobfixture"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestRawResultPresence_PathRewriteUsesJSONSelectors(t *testing.T) {
	rewriter := operatorRewriter(t, []pathvirtualization.ToolProfile{{
		Names: []string{"glob_files"}, ResultJSONPointers: []string{"/matches"},
	}}, nil)
	for _, spilled := range []bool{false, true} {
		raw := "{\"matches\":[\"" + fixtureTarget + "\"],\"unselected\":\"" + fixtureTarget + "\"}"
		result := &aipapi.ToolResultItem{CallID: "c", Name: "glob_files", Output: raw, RawOutput: true}
		if spilled {
			result.OutputBlob, _ = blobfixture.New(t, raw)
			result.Output = ""
		}
		ordered := aipapi.Call{Items: []aipapi.Item{
			{Kind: aipapi.ItemKindToolCall, ID: "m1", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "c", Name: "glob_files", Arguments: string([]byte("{}"))}},
			{Kind: aipapi.ItemKindToolResult, ID: "m2", Status: aipapi.ItemStatusCompleted, ToolResult: result},
		}}
		before := aipapi.CloneCall(ordered)
		got, stats, err := rewriter.RewriteCall(&ordered)
		require.NoError(t, err)
		require.Equal(t, 1, stats.Rewritten)
		require.True(t, got.Items[1].ToolResult.RawOutput)
		require.Contains(t, got.Items[1].ToolResult.Output, fixtureVPath)
		require.True(t, strings.Contains(got.Items[1].ToolResult.Output, "\"unselected\":\""+fixtureTarget+"\""))
		require.Equal(t, before, ordered)
	}
}
