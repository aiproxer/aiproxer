package rewrite_test

import (
	"encoding/json"
	"runtime"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/plugins/features/pathvirtualization"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestSpillPathRewriteMatchesInline(t *testing.T) {
	session := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(session.Close)
	store := func(text string) *aipapi.ContentBlob {
		src, err := session.Store(strings.NewReader(text), int64(len(text)))
		require.NoError(t, err)
		blob, err := aipapi.NewContentBlob(src)
		require.NoError(t, err)
		return blob
	}
	text := strings.Repeat(fixtureTarget+"\n", 6000)
	document := `{"path":"` + fixtureTarget + `","label":"` + strings.Repeat("sample ", 10000) + `"}`
	originalText, originalJSON := store(text), store(document)
	inline := &aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleTool, Parts: []aipapi.Part{{Kind: aipapi.PartToolResult, ToolName: "list_paths", Text: text, Content: json.RawMessage(document)}}}}}
	spilled := &aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleTool, Parts: []aipapi.Part{{Kind: aipapi.PartToolResult, ToolName: "list_paths", TextBlob: originalText, ContentBlob: originalJSON}}}}}
	rewriter := operatorRewriter(t, []pathvirtualization.ToolProfile{{Names: []string{"list_paths"}, OpaqueResultMode: pathvirtualization.OpaqueResultModePathLines, ResultJSONPointers: []string{"/path"}}}, nil)
	want, inlineStats, err := rewriter.RewriteCall(inline)
	require.NoError(t, err)
	require.NotSame(t, inline, want)
	got, spilledStats, err := rewriter.RewriteCall(spilled)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, inlineStats, spilledStats)
	require.Same(t, originalText, spilled.Messages[0].Parts[0].TextBlob)
	require.Same(t, originalJSON, spilled.Messages[0].Parts[0].ContentBlob)

	noMatch := store(strings.Repeat("sample text\n", 6000))
	spilled.Messages[0].Parts[0].TextBlob = noMatch
	spilled.Messages[0].Parts[0].ContentBlob = nil
	got, _, err = rewriter.RewriteCall(spilled)
	require.NoError(t, err)
	require.Same(t, spilled, got)
	require.Same(t, noMatch, got.Messages[0].Parts[0].TextBlob)

	session.Close()
	got, _, err = rewriter.RewriteCall(spilled)
	require.ErrorIs(t, err, aipapi.ErrContentBlobRead)
	require.Same(t, spilled, got)
}

func TestSpilledPathRewriteInspectionDoesNotAllocatePayload(t *testing.T) {
	session := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(session.Close)
	rewriter := operatorRewriter(t, []pathvirtualization.ToolProfile{{Names: []string{"list_paths"}, OpaqueResultMode: pathvirtualization.OpaqueResultModePathLines, ResultJSONPointers: []string{"/path"}}}, nil)
	filler := strings.Repeat("x", 4<<20)
	for _, tc := range []struct {
		name, payload string
		raw           bool
	}{
		{"opaque", filler + "\n", false},
		{"JSON", `{"path":"unrelated","payload":"` + filler + `","unselected":"` + fixtureTarget + `"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src, err := session.Store(strings.NewReader(tc.payload), int64(len(tc.payload)))
			require.NoError(t, err)
			blob, err := aipapi.NewContentBlob(src)
			require.NoError(t, err)
			in, out := aipapi.Part{Kind: aipapi.PartToolResult, ToolName: "list_paths"}, aipapi.Part{Kind: aipapi.PartToolResult, ToolName: "list_paths"}
			if tc.raw {
				in.Content = json.RawMessage(tc.payload)
				out.ContentBlob = blob
			} else {
				in.Text = tc.payload
				out.TextBlob = blob
			}
			call := func(p aipapi.Part) *aipapi.Call {
				return &aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleTool, Parts: []aipapi.Part{p}}}}
			}
			_, want, err := rewriter.RewriteCall(call(in))
			require.NoError(t, err)
			spilled := call(out)
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			got, stats, err := rewriter.RewriteCall(spilled)
			runtime.ReadMemStats(&after)
			require.NoError(t, err)
			require.Same(t, spilled, got)
			require.Equal(t, want, stats)
			require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(2<<20), "unchanged payload was copied into heap memory")
		})
	}
}
