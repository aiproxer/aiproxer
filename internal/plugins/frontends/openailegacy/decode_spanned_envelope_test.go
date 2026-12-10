package openailegacy

import (
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/jsonshape"
	"github.com/stretchr/testify/require"
)

func TestDecodeChatColdSpannedEnvelopeMatchesFullDecode(t *testing.T) {
	messages := make([]string, 0, 173)
	for i := range 172 {
		role := "user"
		if i%3 == 2 {
			role = "assistant"
		}
		messages = append(messages, `{"role":"`+role+`","content":"`+strings.Repeat("x", 1024+i)+`"}`)
	}
	messages = append(messages, `{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"path\":\"README.md\"}"}}]}`)
	messages = append(messages, `{"role":"tool","tool_call_id":"call_1","content":"`+strings.Repeat("z", 512)+`"}`)
	body, opts, _ := capturedEnvelopeFixture(t, messages, 0, `"model":"fixture",`, `,"temperature":0.25,"stream":true,"tools":[{"type":"function","function":{"name":"lookup","parameters":{}}}]`)

	_, spanned := spannedChatEnvelope(body, opts)
	require.True(t, spanned, "fixture layout must engage the spanned envelope")

	fullOpts := opts
	fullOpts.historySpan, fullOpts.historyItems = jsonshape.Span{}, nil
	want, _, wantErr := decodeChatRequest(body, fullOpts, nil, func() bool { return true })
	got, _, gotErr := decodeChatRequest(body, opts, nil, func() bool { return true })
	require.Equal(t, wantErr, gotErr)
	require.Equal(t, want, got)
	require.Len(t, got.Call.Items, 174)
}

func TestDecodeChatColdSpannedEnvelopeCopiesOutOfBody(t *testing.T) {
	text := strings.Repeat("x", 2048)
	toolText := strings.Repeat("z", 512)
	messages := []string{
		`{"role":"user","content":"` + text + `"}`,
		`{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"path\":\"README.md\"}"}}]}`,
		`{"role":"tool","tool_call_id":"call_1","content":"` + toolText + `"}`,
	}
	body, opts, _ := capturedEnvelopeFixture(t, messages, 0, `"model":"fixture",`, `,"stream":true`)
	decoded, _, err := decodeChatRequest(body, opts, nil, func() bool { return true })
	require.NoError(t, err)

	for i := range body {
		body[i] = 'y'
	}
	require.Equal(t, text, decoded.Call.Items[0].Content[0].Text)
	require.Equal(t, `{"path":"README.md"}`, decoded.Call.Items[1].ToolCall.Arguments)
	require.Equal(t, `"`+toolText+`"`, decoded.Call.Items[2].ToolResult.Output)
	require.True(t, decoded.Call.Items[2].ToolResult.RawOutput)
}

func TestDecodeChatColdSpannedEnvelopeErrorsMatchFullDecode(t *testing.T) {
	messages := []string{
		`{"role":"user","content":"` + strings.Repeat("x", 2048) + `"}`,
		`{"role":"user","content":"suffix"}`,
	}
	for _, tc := range []struct{ name, before, after string }{
		{"typed-before", `"stream":123,"model":"fixture",`, `,"temperature":false`},
		{"conflicting-caps", `"model":"fixture","max_tokens":1,`, `,"max_completion_tokens":2`},
		{"bad-stop", `"model":"fixture",`, `,"stop":[null]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, opts, _ := capturedEnvelopeFixture(t, messages, 0, tc.before, tc.after)
			fullOpts := opts
			fullOpts.historySpan, fullOpts.historyItems = jsonshape.Span{}, nil
			want, _, wantErr := decodeChatRequest(body, fullOpts, nil, func() bool { return true })
			got, _, gotErr := decodeChatRequest(body, opts, nil, func() bool { return true })
			require.Equal(t, wantErr, gotErr)
			require.Equal(t, want, got)
		})
	}
}

func TestSpannedChatEnvelopeRefusesOversizedControls(t *testing.T) {
	body, opts, _ := capturedEnvelopeFixture(t, []string{`{"role":"user","content":"small"}`}, 0, `"model":"fixture",`, `,"prompt_cache_key":"`+strings.Repeat("x", 4096)+`"`)
	_, ok := spannedChatEnvelope(body, opts)
	require.False(t, ok, "controls copy must not outweigh eliminated history copies")
}
