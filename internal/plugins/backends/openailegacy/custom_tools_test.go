package openailegacy

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

// https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create
// Function tool arguments are a model-generated JSON string to validate.
// Approved req 2.2 restricts the compatibility wrapper to exactly one input.
func TestUnwrapCustomToolInputRequiresOneString(t *testing.T) {
	t.Parallel()
	for _, args := range []string{
		"", `null`, `[]`, `{}`, `{"input":null}`, `{"input":1}`, `{"input":[]}`,
		`{"Input":"case"}`, `{"input":"a","input":"b"}`, `{"input":"a","extra":"b"}`,
		`{"input":"a"}{"input":"b"}`, `{"input":"a"`,
	} {
		_, err := unwrapCustomToolInput(args)
		require.ErrorIs(t, err, errCustomToolWrapper, "args = %q", args)
	}
	for raw, want := range map[string]string{
		`{"input":""}`: "", ` { "input" : "  hello\nworld  " } `: "  hello\nworld  ",
	} {
		got, err := unwrapCustomToolInput(raw)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
}

func TestCustomToolProjectionOrdersHeldEventsAndRejectsInvalidReplies(t *testing.T) {
	t.Parallel()
	const id, name = "call_rewrite", "rewrite"
	start := aipapi.Event{Kind: aipapi.EventToolCallStarted, ToolCallID: id, ToolName: name}
	text := aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "following text"}
	finish := aipapi.Event{Kind: aipapi.EventToolCallFinished, ToolCallID: id}
	args := aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: id, Delta: `{"input":"x"}`}
	for _, test := range []struct {
		name    string
		ctargs  string
		close   aipapi.Event
		wantErr bool
	}{
		{name: "success", ctargs: args.Delta, close: finish},
		{name: "invalid wrapper", ctargs: `{"input":5}`, close: finish, wantErr: true},
		{name: "missing finish", ctargs: args.Delta, close: aipapi.Event{Kind: aipapi.EventResponseFinished}, wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			projection := newCustomToolProjection(map[string]struct{}{name: {}}, 0)
			var visible []aipapi.Event
			emit := func(ev aipapi.Event) error { visible = append(visible, ev); return nil }
			a := args
			a.Delta = test.ctargs
			for _, ev := range []aipapi.Event{start, a, text} {
				require.NoError(t, projection.push(ev, emit))
			}
			require.Empty(t, visible)
			err := projection.push(test.close, emit)
			if test.wantErr {
				require.ErrorIs(t, err, errCustomToolWrapper)
				require.Empty(t, visible)
				return
			}
			require.NoError(t, err)
			require.Equal(t, []aipapi.Event{
				{Kind: start.Kind, ToolCallID: id, ToolName: name, CustomTool: true, ProviderToolItemID: "ctc_call_rewrite"},
				text,
				{Kind: args.Kind, ToolCallID: id, ToolName: name, CustomTool: true, ProviderToolItemID: "ctc_call_rewrite", Delta: "x"},
				{Kind: finish.Kind, ToolCallID: id, ToolName: name, CustomTool: true, ProviderToolItemID: "ctc_call_rewrite"},
			}, visible)
			ordinary, err := restoreCustomCompletions([]aipapi.Event{start, a, finish}, map[string]struct{}{"other": {}})
			require.NoError(t, err)
			require.Equal(t, []aipapi.Event{start, a, finish}, ordinary)
		})
	}
}
