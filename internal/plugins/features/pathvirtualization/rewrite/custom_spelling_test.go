package rewrite_test

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/features/pathvirtualization"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestCustomSpelling_RewriteCannotRestoreObsoleteArguments(t *testing.T) {
	rewriter := operatorRewriter(t, []pathvirtualization.ToolProfile{{Names: []string{"work"}, ArgPointers: []string{"/path"}}}, nil)
	args := `{"path":"` + fixtureTarget + `"}`
	raw, err := json.Marshal(args)
	require.NoError(t, err)
	tc := &aipapi.ToolCallItem{CallID: "c", Name: "work", CustomTool: true, Arguments: args, CustomArgumentJSON: string(raw)}
	call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolCall, ToolCall: tc}}}
	before := aipapi.CloneCall(call)
	got, stats, err := rewriter.RewriteCall(&call)
	require.NoError(t, err)
	require.Equal(t, 1, stats.Rewritten)
	require.Contains(t, got.Items[0].ToolCall.Arguments, fixtureVPath)
	require.Empty(t, got.Items[0].ToolCall.CustomArgumentJSON)
	require.NoError(t, got.Validate())
	view, err := aipapi.ProjectItemsToLegacyView(*got, aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{}))
	require.NoError(t, err)
	var text string
	require.NoError(t, json.Unmarshal(view.Messages[0].Parts[0].Content, &text))
	require.Equal(t, got.Items[0].ToolCall.Arguments, text)
	require.Equal(t, before, call)
	unchanged, _, err := rewriter.RewriteCall(got)
	require.NoError(t, err)
	require.Equal(t, got, unchanged)
}
