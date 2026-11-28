package acp

import (
	"io"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestPromptStream_preservesNativeActivityArrivalOrder(t *testing.T) {
	t.Parallel()
	const input = `
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"before"}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"tool_call","toolCallId":"a","kind":"read","title":"private-a","rawInput":"private-input","status":"pending"}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"between"}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"tool_call","toolCallId":"b","kind":"search","title":"private-b","status":"pending"}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"tool_call_update","toolCallId":"b","status":"completed"}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"after b"}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"tool_call_update","toolCallId":"a","status":"completed"}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"answer"}}}}
{"jsonrpc":"2.0","id":1,"result":{"stopReason":"end_turn"}}
`
	for _, tc := range []struct {
		name   string
		mapper SessionUpdateMapperOptions
		a, b   string
	}{
		{"http", mergeMapperOptions(Config{}), "read", "search"},
		{"stdio", SessionUpdateMapperOptions{ToolSink: NewToolSummarySink(nil)}, "private-a", "private-b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := newPromptNDJSONStream(t.Context(), io.NopCloser(strings.NewReader(input)), &client{}, "s", 1, "msg", tc.mapper, nil, CancelProfile{}, 0)
			t.Cleanup(func() { _ = stream.Close() })
			for _, want := range []struct {
				kind  aipapi.EventKind
				delta string
			}{
				{aipapi.EventResponseStarted, ""},
				{aipapi.EventMessageStarted, ""},
				{aipapi.EventReasoningDelta, "before"},
				{aipapi.EventTextDelta, "Tool: " + tc.a + "\nStatus: started"},
				{aipapi.EventReasoningDelta, "between"},
				{aipapi.EventTextDelta, "Tool: " + tc.b + "\nStatus: started"},
				{aipapi.EventTextDelta, "Tool: " + tc.b + "\n"},
				{aipapi.EventReasoningDelta, "after b"},
				{aipapi.EventTextDelta, "Tool: " + tc.a + "\n"},
				{aipapi.EventTextDelta, "answer"},
				{aipapi.EventResponseFinished, ""},
			} {
				ev, err := stream.Recv(t.Context())
				if err != nil || ev.Kind != want.kind || !strings.Contains(ev.Delta, want.delta) {
					t.Fatalf("want %v %q; got %+v, %v", want.kind, want.delta, ev, err)
				}
				if tc.name == "http" && strings.Contains(ev.Delta, "private-") {
					t.Fatalf("HTTP summary exposed raw tool title or argument: %q", ev.Delta)
				}
			}
		})
	}
}
