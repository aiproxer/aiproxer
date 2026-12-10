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
		part := aipapi.Part{Kind: aipapi.PartToolResult, ToolCallID: "c", ToolName: "glob_files", Content: []byte(raw)}
		if spilled {
			part.ContentBlob, _ = blobfixture.New(t, raw)
			part.Content = nil
		}
		source := aipapi.Call{Messages: []aipapi.Message{
			{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartJSON, ToolCallID: "c", ToolName: "glob_files", Content: []byte("{}")}}},
			{Role: aipapi.RoleTool, Parts: []aipapi.Part{part}},
		}}
		items, _, err := aipapi.ProjectLegacyToOrderedItems(source, aipapi.DefaultOrderedItemProjectionTarget())
		require.NoError(t, err)
		ordered := aipapi.Call{Items: items}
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
