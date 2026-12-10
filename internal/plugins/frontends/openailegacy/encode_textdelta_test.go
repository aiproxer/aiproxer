package openailegacy

import (
	"bytes"
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// sseDataFrame renders one frame exactly as the struct-encoded path did:
// "data: <json\n>\n" from a SetEscapeHTML(false) encoder.
func sseDataFrame(t *testing.T, payload any) string {
	t.Helper()
	var buf bytes.Buffer
	enc := jsoncodec.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		t.Fatal(err)
	}
	return "data: " + buf.String() + "\n"
}

func mustModelRaw(t *testing.T, model string) jsoncodec.RawMessage {
	t.Helper()
	raw, err := jsoncodec.Marshal(model)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// Claim: a mixed stream's SSE bytes are unchanged by the plain text-delta
// fast path, including plain deltas at/over the bound, escape-heavy, empty,
// and tool-interleaved text deltas, and quote/HTML/control/non-ASCII header
// ids and models. Source: #2555 byte-preservation constraint.
// Mutant: wrong prefix/suffix, HTML escaping, or fast path taken for
// empty/escaped/over-bound deltas that renders differently -> FAIL.
func TestWriteStreamSSE_textDeltaFastPathBytesUnchanged(t *testing.T) {
	t.Parallel()
	// Header values exercise the prefix encoding: quotes, backslashes,
	// HTML characters, a control byte, a newline, and non-ASCII.
	cid := "chatcmpl_\"<&>\\é\x01\nid"
	model := "gpt<\"&>\\é\x01\nmini"
	escapeHeavy := "q\"bs\\nl\n\t\x01\x7f<>&\u2028\u2029é😀\xff\xe2\x82"
	atBound := strings.Repeat("ab", 32) // exactly maxPlainTextDeltaBytes, plain
	overBound := strings.Repeat("a", 65)
	events := []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventReasoningDelta, Delta: "think<&>"},
		{Kind: aipapi.EventTextDelta, Delta: "0123456789abcdefghijklmnopqrstuvwxyzABCD"}, // measured 40B plain
		{Kind: aipapi.EventTextDelta, Delta: "a <b> & \x7f~!"},                           // plain with HTML chars + DEL
		{Kind: aipapi.EventTextDelta, Delta: atBound},
		{Kind: aipapi.EventTextDelta, Delta: overBound},
		{Kind: aipapi.EventTextDelta, Delta: escapeHeavy},
		{Kind: aipapi.EventTextDelta, Delta: ""},
		{Kind: aipapi.EventToolCallStarted, ToolCallID: "call_1", ToolName: "fn"},
		{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "call_1", Delta: `{"a":1}`},
		{Kind: aipapi.EventToolCallFinished, ToolCallID: "call_1"},
		{Kind: aipapi.EventTextDelta, Delta: "tail"},
		{Kind: aipapi.EventResponseFinished},
	}
	call := &aipapi.Call{Extensions: map[string]jsoncodec.RawMessage{
		"openailegacy.model": mustModelRaw(t, model),
	}}
	rec := httptest.NewRecorder()
	opts := EncodeOptions{CompletionID: cid, CreatedAt: 1715620000}
	if err := WriteStreamSSE(context.Background(), rec, call, aipapi.NewFixedEventStream(events), opts); err != nil {
		t.Fatal(err)
	}

	chunkFrame := func(delta wireDelta, finish *string) wireChatCompletion {
		return wireChatCompletion{
			ID:      cid,
			Object:  "chat.completion.chunk",
			Created: 1715620000,
			Model:   model,
			Choices: []wireChatChoice{{Index: 0, Delta: &delta, FinishReason: finish}},
		}
	}
	stop := "tool_calls"
	fnName := wireLegacyToolDeltaFn{Name: "fn"}
	fnArgs := wireLegacyToolDeltaFn{Arguments: `{"a":1}`}
	want := sseDataFrame(t, chunkFrame(wireDelta{Role: "assistant"}, nil))
	want += sseDataFrame(t, chunkFrame(wireDelta{ReasoningContent: "think<&>", Reasoning: "think<&>"}, nil))
	for _, delta := range []string{
		"0123456789abcdefghijklmnopqrstuvwxyzABCD",
		"a <b> & \x7f~!",
		atBound,
		overBound,
		escapeHeavy,
		"",
	} {
		want += sseDataFrame(t, chunkFrame(wireDelta{Content: delta}, nil))
	}
	want += sseDataFrame(t, chunkFrame(wireDelta{ToolCalls: []wireLegacyToolDelta{{Index: 0, ID: "call_1", Type: "function", Function: &fnName}}}, nil))
	want += sseDataFrame(t, chunkFrame(wireDelta{ToolCalls: []wireLegacyToolDelta{{Index: 0, Function: &fnArgs}}}, nil))
	want += sseDataFrame(t, chunkFrame(wireDelta{Content: "tail"}, nil))
	want += sseDataFrame(t, chunkFrame(wireDelta{}, &stop))
	want += "data: [DONE]\n\n"

	if rec.Body.String() != want {
		t.Fatalf("wire bytes changed:\ngot  %q\nwant %q", rec.Body.String(), want)
	}
}

// Claim: only non-empty bounded plain-ASCII deltas take the fast path;
// empty, escaped, non-ASCII, invalid-UTF-8, and over-bound deltas fall back
// to the struct encoder. Source: #2555 narrowing (measured 40B plain text).
// Mutant: HTML chars treated as escaped, or bound/empty check dropped -> FAIL.
func TestIsPlainTextDelta(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		s    string
		want bool
	}{
		{"empty", "", false},
		{"one byte", "x", true},
		{"measured 40B", "0123456789abcdefghijklmnopqrstuvwxyzABCD", true},
		{"at bound", strings.Repeat("a", maxPlainTextDeltaBytes), true},
		{"over bound", strings.Repeat("a", maxPlainTextDeltaBytes+1), false},
		{"html chars and DEL pass", "a <b> & \x7f~!", true},
		{"quote", `a"b`, false},
		{"backslash", `a\\b`, false},
		{"newline", "a\nb", false},
		{"control", "a\x01b", false},
		{"non-ascii", "é", false},
		{"invalid utf8", "\xff", false},
		{"line separator", "\u2028", false},
	}
	for _, tc := range cases {
		if got := isPlainTextDelta(tc.s); got != tc.want {
			t.Fatalf("%s: isPlainTextDelta(%q) = %v, want %v", tc.name, tc.s, got, tc.want)
		}
	}
}
