package openailegacy

import (
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func TestScanPlainChatDelta_Accepted(t *testing.T) {
	t.Parallel()
	cases := []struct{ frame, want string }{
		{`{"choices":[{"delta":{"content":"hi"}}]}`, "hi"},
		{`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1710000000,"model":"gpt-x","choices":[{"index":0,"delta":{"content":"hello world, this is a delta"},"finish_reason":null}]}` + "\n", "hello world, this is a delta"},
		// Field order is irrelevant at every level.
		{`{"choices":[{"finish_reason":null,"delta":{"content":"reordered"},"index":0}],"model":"m","id":"c1"}`, "reordered"},
		// Inert nulls the lean decoder also treats as absent.
		{`{"id":null,"object":null,"model":null,"system_fingerprint":null,"service_tier":null,"usage":null,"error":null,"choices":[{"index":2,"delta":{"content":"nulls"},"logprobs":null,"finish_reason":null}]}`, "nulls"},
		// Raw (unescaped) unicode content.
		{"{\"choices\":[{\"delta\":{\"content\":\"héllo → 世界 🚀\"}}]}", "héllo → 世界 🚀"},
		// Arbitrary JSON whitespace, including the newline the SSE join adds.
		{" {\n\t\"choices\" : [\n { \"delta\" : { \"content\" : \"ws\" } }\n]\n}\n", "ws"},
		// Negative and large index values are inert.
		{`{"choices":[{"index":-3,"delta":{"content":"neg"}}]}`, "neg"},
		{`{"choices":[{"index":9223372036854775807,"delta":{"content":"max"}}]}`, "max"},
		// Created may use full JSON number syntax.
		{`{"created":1.71e9,"choices":[{"delta":{"content":"num"}}]}`, "num"},
		// Long plain delta.
		{`{"choices":[{"delta":{"content":"` + strings.Repeat("abcd ", 2000) + `"}}]}`, strings.Repeat("abcd ", 2000)},
	}
	for _, tc := range cases {
		got, ok := scanPlainChatDelta([]byte(tc.frame))
		if !ok {
			t.Errorf("scan rejected accepted frame %.60q", tc.frame)
			continue
		}
		if got != tc.want {
			t.Errorf("scan(%.60q) = %q, want %q", tc.frame, got, tc.want)
		}
		// Accepted frames must decode identically through the lean path.
		var chunk leanChatChunk
		if err := jsoncodec.Unmarshal([]byte(tc.frame), &chunk); err != nil {
			t.Fatalf("lean decode of accepted frame %.60q: %v", tc.frame, err)
		}
		if len(chunk.Choices) != 1 || chunk.Choices[0].Delta.Content != got {
			t.Errorf("lean decode of %.60q differs: %+v", tc.frame, chunk.Choices)
		}
	}
}

func TestScanPlainChatDelta_Rejected(t *testing.T) {
	t.Parallel()
	invalidUTF8 := "{\"choices\":[{\"delta\":{\"content\":\"a\xff\xfe\"}}]}"
	rawControl := "{\"choices\":[{\"delta\":{\"content\":\"a\x01b\"}}]}"
	cases := []string{
		``,               // empty
		`{}`,             // no choices
		`[]`,             // not an object
		`{"choices":[]}`, // zero choices
		`{"choices":[{"delta":{"content":"a"}},{"delta":{"content":"b"}}]}`, // two choices
		`{"choices":[{"delta":{"content":""}}]}`,                            // empty content
		`{"choices":[{"delta":{"content":null}}]}`,
		`{"choices":[{"delta":{"content":123}}]}`,
		`{"choices":[{"delta":{}}]}`,   // no content key
		`{"choices":[{"delta":null}]}`, // null delta
		`{"choices":[{"index":0}]}`,    // no delta
		`{"choices":[{"delta":{"role":"assistant","content":"x"}}]}`,
		`{"choices":[{"delta":{"content":"x","role":""}}]}`,
		`{"choices":[{"delta":{"content":"x","tool_calls":[]}}]}`,
		`{"choices":[{"delta":{"content":"x","tool_calls":null}}]}`,
		`{"choices":[{"delta":{"content":"x","refusal":"no"}}]}`,
		`{"choices":[{"delta":{"content":"x","reasoning_content":"t"}}]}`,
		`{"choices":[{"delta":{"content":"x","reasoning":"t"}}]}`,
		`{"choices":[{"delta":{"content":"x","function_call":{}}}]}`,
		`{"choices":[{"delta":{"content":"x"},"finish_reason":"stop"}]}`,
		`{"choices":[{"delta":{"content":"x"},"finish_reason":"length"}]}`,
		`{"choices":[{"delta":{"content":"x"},"logprobs":{}}]}`,
		`{"choices":[{"delta":{"content":"x"},"logprobs":[]}]}`,
		`{"choices":[{"delta":{"content":"x"},"unknown":1}]}`,
		`{"choices":[{"delta":{"content":"x"}}],"usage":{"prompt_tokens":1}}`,
		`{"choices":[{"delta":{"content":"x"}}],"error":{"message":"boom"}}`,
		`{"choices":[{"delta":{"content":"x"}}],"error":"boom"}`,
		`{"choices":[{"delta":{"content":"x"}}],"unknown_top":1}`,
		`{"choices":[{"delta":{"content":"x"}}],"id":{}}`,
		`{"choices":[{"delta":{"content":"x"}}],"created":"now"}`,
		`{"choices":[{"index":1.5,"delta":{"content":"x"}}]}`,
		`{"choices":[{"index":"0","delta":{"content":"x"}}]}`,
		`{"choices":[{"index":01,"delta":{"content":"x"}}]}`,
		`{"choices":[{"index":9223372036854775808,"delta":{"content":"x"}}]}`,
		// Escapes anywhere force the lean path, even semantically plain ones.
		`{"choices":[{"delta":{"content":"a\nb"}}]}`,
		`{"choices":[{"delta":{"content":"a\"b"}}]}`,
		`{"choices":[{"delta":{"content":"a\\b"}}]}`,
		`{"choices":[{"delta":{"content":"a\u0041b"}}]}`,
		`{"choices":[{"delta":{"content":"a\ud83d\ude00b"}}]}`,
		`{"id":"a\nb","choices":[{"delta":{"content":"x"}}]}`,
		`{"choices":[{"delta":{"contnt":"x"}}]}`,
		// Duplicate keys at any level.
		`{"choices":[{"delta":{"content":"a","content":"b"}}]}`,
		`{"choices":[{"delta":{"content":"a"}}],"choices":[{"delta":{"content":"b"}}]}`,
		`{"choices":[{"delta":{"content":"a"},"index":0,"index":1}]}`,
		// Case variants are unknown keys.
		`{"Choices":[{"delta":{"content":"x"}}]}`,
		`{"choices":[{"delta":{"Content":"x"}}]}`,
		// Malformed.
		`{"choices":[{"delta":{"content":"x"}}]`,
		`{"choices":[{"delta":{"content":"x"}}]} trailing`,
		`{"choices":[{"delta":{"content":"x"},}]}`,
		`{"choices":[{"delta":{"content":"x"}}]} {}`,
		`{"choices":[{"delta":{"content":"unterminated}}]}`,
		invalidUTF8,
		rawControl,
		"\xef\xbb\xbf{\"choices\":[{\"delta\":{\"content\":\"x\"}}]}", // BOM
	}
	for _, frame := range cases {
		if got, ok := scanPlainChatDelta([]byte(frame)); ok {
			t.Errorf("scan accepted rejected frame %q -> %q", frame, got)
		}
	}
}

// TestScanPlainChatDelta_DifferentialRandomized feeds randomized plain
// frames to both the scanner and the lean decoder and requires identical
// content.
func TestScanPlainChatDelta_DifferentialRandomized(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(0x3130, 7))
	alphabet := []rune("abcXYZ 09é→世界🚀.,;:!?()[]{}<>/-_")
	plain := func(max int) string {
		n := rng.IntN(max) + 1
		var b strings.Builder
		for range n {
			b.WriteRune(alphabet[rng.IntN(len(alphabet))])
		}
		return b.String()
	}
	for iter := range 600 {
		content := plain(80)
		// Content is emitted as a raw JSON string; the alphabet contains no
		// quote, backslash, or control characters, so this is the plain shape.
		var frame strings.Builder
		frame.WriteString("{")
		sep := ""
		// Randomly include optional inert envelope fields.
		if rng.IntN(2) == 0 {
			fmt.Fprintf(&frame, `%s"id":"%s"`, sep, plain(8))
			sep = ","
		}
		if rng.IntN(2) == 0 {
			fmt.Fprintf(&frame, `%s"created":%d`, sep, rng.Int64N(2_000_000_000))
			sep = ","
		}
		if rng.IntN(2) == 0 {
			fmt.Fprintf(&frame, `%s"model":"%s"`, sep, plain(6))
			sep = ","
		}
		fmt.Fprintf(&frame, `%s"choices":[{"index":%d,"delta":{"content":"%s"},"finish_reason":null}]`, sep, rng.IntN(4), content)
		frame.WriteString("}")
		data := []byte(frame.String())

		got, ok := scanPlainChatDelta(data)
		if !ok {
			t.Fatalf("iter %d: scanner rejected plain frame %s", iter, data)
		}
		var chunk leanChatChunk
		if err := jsoncodec.Unmarshal(data, &chunk); err != nil {
			t.Fatalf("iter %d: lean decode: %v", iter, err)
		}
		if got != chunk.Choices[0].Delta.Content || got != content {
			t.Fatalf("iter %d: scanner %q, lean %q, want %q", iter, got, chunk.Choices[0].Delta.Content, content)
		}
		if !utf8.ValidString(content) {
			t.Fatalf("generator produced invalid UTF-8")
		}
	}
}

func drainChatEvents(t *testing.T, body string) ([]aipapi.Event, error) {
	t.Helper()
	es := newChatStream(newLeanSSESource(io.NopCloser(strings.NewReader(body)), nil), 0, nil, false)
	defer func() { _ = es.Close() }()
	var events []aipapi.Event
	for {
		ev, err := es.Recv(context.Background())
		if err != nil {
			return events, err
		}
		events = append(events, ev)
	}
}

func eventKinds(events []aipapi.Event) []aipapi.EventKind {
	kinds := make([]aipapi.EventKind, len(events))
	for i, ev := range events {
		kinds[i] = ev.Kind
	}
	return kinds
}

// TestFlatDeltaChatStreamEquivalence drives full SSE bodies mixing scanned,
// lean-decoded, and adversarial frames and requires the canonical event
// sequence the pre-scanner lean path produces.
func TestFlatDeltaChatStreamEquivalence(t *testing.T) {
	t.Parallel()
	plain := func(text string) string {
		return fmt.Sprintf("data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":0,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"%s\"},\"finish_reason\":null}]}\n\n", text)
	}
	body := plain("one") +
		plain("two") +
		// Escaped content: scanner rejects, lean path decodes.
		"data: {\"choices\":[{\"delta\":{\"content\":\"esc\\nlated\"}}]}\n\n" +
		// Duplicate content keys: scanner rejects, lean decoder last-wins.
		"data: {\"choices\":[{\"delta\":{\"content\":\"first\",\"content\":\"second\"}}]}\n\n" +
		plain("three") +
		// Role+content frame mid-stream (fallback; no extra events: sawMsg set).
		"data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"four\"}}]}\n\n" +
		"data: [DONE]\n\n"
	events, err := drainChatEvents(t, body)
	if err != io.EOF {
		t.Fatalf("drain err = %v, want EOF", err)
	}
	wantKinds := []aipapi.EventKind{
		aipapi.EventResponseStarted, aipapi.EventMessageStarted,
		aipapi.EventTextDelta, aipapi.EventTextDelta, aipapi.EventTextDelta,
		aipapi.EventTextDelta, aipapi.EventTextDelta, aipapi.EventTextDelta,
		aipapi.EventResponseFinished,
	}
	if got := eventKinds(events); fmt.Sprint(got) != fmt.Sprint(wantKinds) {
		t.Fatalf("kinds = %v, want %v", got, wantKinds)
	}
	var text strings.Builder
	for _, ev := range events {
		if ev.Kind == aipapi.EventTextDelta {
			text.WriteString(ev.Delta)
		}
	}
	if want := "onetwoesc\nlatedsecondthreefour"; text.String() != want {
		t.Fatalf("text = %q, want %q", text.String(), want)
	}
}

func TestFlatDeltaChatStreamErrorFrameFallsBack(t *testing.T) {
	t.Parallel()
	body := "data: {\"choices\":[{\"delta\":{\"content\":\"before\"}}]}\n\n" +
		"data: {\"error\":{\"message\":\"boom\"},\"choices\":[{\"delta\":{\"content\":\"never\"}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"after\"}}]}\n\n"
	events, err := drainChatEvents(t, body)
	if err == nil || err == io.EOF {
		t.Fatalf("err = %v, want stream error", err)
	}
	var text strings.Builder
	for _, ev := range events {
		if ev.Kind == aipapi.EventTextDelta {
			text.WriteString(ev.Delta)
		}
	}
	if text.String() != "before" {
		t.Fatalf("text = %q, want only pre-error delta", text.String())
	}
}

// TestFlatDeltaChatStreamToolCallInterleave proves a scanned delta after a
// tool-call frame is emitted after the tool events, in queue order.
func TestFlatDeltaChatStreamToolCallInterleave(t *testing.T) {
	t.Parallel()
	body := "data: {\"choices\":[{\"delta\":{\"content\":\"pre\"}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"function\":{\"name\":\"f\",\"arguments\":\"{}\"}}]}}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"post\"},\"finish_reason\":\"tool_calls\"}]}\n\n" +
		"data: [DONE]\n\n"
	events, err := drainChatEvents(t, body)
	if err != io.EOF {
		t.Fatalf("drain err = %v, want EOF", err)
	}
	want := []aipapi.EventKind{
		aipapi.EventResponseStarted, aipapi.EventMessageStarted, aipapi.EventTextDelta,
		aipapi.EventToolCallStarted, aipapi.EventToolCallArgsDelta,
		aipapi.EventTextDelta, aipapi.EventToolCallFinished, aipapi.EventResponseFinished,
	}
	if got := eventKinds(events); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("kinds = %v, want %v", got, want)
	}
}

func FuzzScanPlainChatDelta(f *testing.F) {
	for _, seed := range []string{
		`{"id":"c","object":"chat.completion.chunk","created":0,"model":"m","choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":null}]}`,
		`{"choices":[{"delta":{"content":"héllo 🚀"}}]}`,
		`{"choices":[{"delta":{"content":"esc\naped"}}]}`,
		`{"choices":[{"delta":{"content":"a","content":"b"}}]}`,
		`{"error":{"message":"boom"},"choices":[{"delta":{"content":"x"}}]}`,
		`{"choices":[{"delta":{"content":"x","tool_calls":[]}}]}`,
		`{"choices":[{"delta":{"content":"x"}}],"usage":{"prompt_tokens":1}}`,
		`{"choices":[{"delta":{"content":"` + "\xff\xfe" + `"}}]}`,
		`{"choices":[{"index":9223372036854775808,"delta":{"content":"x"}}]}`,
		`not json`,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		text, ok := scanPlainChatDelta(data)
		if !ok {
			return
		}
		// Anything the scanner accepts must decode through the lean struct
		// to the identical single content delta with no other effect.
		var chunk leanChatChunk
		if err := jsoncodec.Unmarshal(data, &chunk); err != nil {
			t.Fatalf("scanner accepted frame lean decode rejects: %v\n%q", err, data)
		}
		if len(chunk.Choices) != 1 {
			t.Fatalf("accepted frame decoded to %d choices\n%q", len(chunk.Choices), data)
		}
		ch := chunk.Choices[0]
		if ch.Delta.Content != text || ch.Delta.Role != "" || ch.Delta.Refusal != "" ||
			len(ch.Delta.ToolCalls) != 0 || len(ch.Delta.ReasoningContent) != 0 ||
			len(ch.Delta.Reasoning) != 0 || ch.FinishReason != "" ||
			(len(ch.Logprobs) > 0 && string(ch.Logprobs) != "null") {
			t.Fatalf("lean decode of accepted frame differs from scanner: %+v vs %q\n%q", ch, text, data)
		}
		if (len(chunk.Usage) > 0 && string(chunk.Usage) != "null") ||
			(len(chunk.Error) > 0 && string(chunk.Error) != "null") {
			t.Fatalf("accepted frame carries effective usage/error: %+v\n%q", chunk, data)
		}
	})
}
