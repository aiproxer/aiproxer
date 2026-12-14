package openailegacy

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/stream"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func decodeLeanChunk(t *testing.T, raw string) leanChatChunk {
	t.Helper()
	var ch leanChatChunk
	if err := jsoncodec.Unmarshal([]byte(raw), &ch); err != nil {
		t.Fatal(err)
	}
	return ch
}

//nolint:paralleltest // chunks share chatStream; inner t.Run is for failure attribution only
func TestHandleChunk_toolCallsStreamingFromJSON(t *testing.T) {
	t.Parallel()
	chunks := []string{
		`{"id":"cc_tool","object":"chat.completion.chunk","created":1715620000,"model":"gpt-4o-mini","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_ab","type":"function","function":{"name":"get_weather"}}]},"finish_reason":null}]}`,
		`{"id":"cc_tool","object":"chat.completion.chunk","created":1715620000,"model":"gpt-4o-mini","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"city\""}}]},"finish_reason":null}]}`,
		`{"id":"cc_tool","object":"chat.completion.chunk","created":1715620000,"model":"gpt-4o-mini","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":":\"NYC\"}"}}]},"finish_reason":null}]}`,
		`{"id":"cc_tool","object":"chat.completion.chunk","created":1715620000,"model":"gpt-4o-mini","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	}
	s := &chatStream{}
	for i, raw := range chunks {
		t.Run(fmt.Sprintf("chunk_%d", i), func(t *testing.T) {
			ch := decodeLeanChunk(t, raw)
			_ = s.handleChunk(ch)
		})
	}
	var args strings.Builder
	var sawFinish bool
	for _, ev := range stream.DrainPending(&s.pending) {
		switch ev.Kind {
		case aipapi.EventToolCallArgsDelta:
			args.WriteString(ev.Delta)
		case aipapi.EventToolCallFinished:
			if ev.ToolCallID == "call_ab" {
				sawFinish = true
			}
		}
	}
	if got := args.String(); got != `{"city":"NYC"}` {
		t.Fatalf("concat args: %q", got)
	}
	if !sawFinish {
		t.Fatal("expected ToolCallFinished for call_ab")
	}
}

func TestHandleChunk_multipleToolCallsFinishInStartOrder(t *testing.T) {
	t.Parallel()
	raw := `{"id":"cc_tool","object":"chat.completion.chunk","created":1715620000,"model":"gpt-4o-mini","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_ab","type":"function","function":{"name":"get_weather"}},{"index":1,"id":"call_cd","type":"function","function":{"name":"lookup_stock"}}]},"finish_reason":"tool_calls"}]}`
	ch := decodeLeanChunk(t, raw)

	s := &chatStream{}
	_ = s.handleChunk(ch)

	var startIDs []string
	var finishIDs []string
	for _, ev := range stream.DrainPending(&s.pending) {
		switch ev.Kind {
		case aipapi.EventToolCallStarted:
			startIDs = append(startIDs, ev.ToolCallID)
		case aipapi.EventToolCallFinished:
			finishIDs = append(finishIDs, ev.ToolCallID)
		}
	}

	if len(startIDs) != 2 || startIDs[0] != "call_ab" || startIDs[1] != "call_cd" {
		t.Fatalf("start order: %v", startIDs)
	}
	if len(finishIDs) != 2 || finishIDs[0] != "call_ab" || finishIDs[1] != "call_cd" {
		t.Fatalf("finish order: %v", finishIDs)
	}
}

// When tool index 1 appears before index 0 in the stream, finish events must follow that
// first-seen order (not numeric index sort). This also avoids non-determinism from ranging a map.
func TestHandleChunk_multipleToolCallsFinishFollowsWireOrderWhenIndicesOutOfNumericOrder(t *testing.T) {
	t.Parallel()
	raw := `{"id":"cc_tool","object":"chat.completion.chunk","created":1715620000,"model":"gpt-4o-mini","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":1,"id":"call_second","type":"function","function":{"name":"b"}},{"index":0,"id":"call_first","type":"function","function":{"name":"a"}}]},"finish_reason":"tool_calls"}]}`
	ch := decodeLeanChunk(t, raw)

	s := &chatStream{}
	_ = s.handleChunk(ch)

	var startIDs []string
	var finishIDs []string
	for _, ev := range stream.DrainPending(&s.pending) {
		switch ev.Kind {
		case aipapi.EventToolCallStarted:
			startIDs = append(startIDs, ev.ToolCallID)
		case aipapi.EventToolCallFinished:
			finishIDs = append(finishIDs, ev.ToolCallID)
		}
	}

	if len(startIDs) != 2 || startIDs[0] != "call_second" || startIDs[1] != "call_first" {
		t.Fatalf("start order: %v", startIDs)
	}
	if len(finishIDs) != 2 || finishIDs[0] != "call_second" || finishIDs[1] != "call_first" {
		t.Fatalf("finish order: %v", finishIDs)
	}
}

func chatToolLifecycle(t *testing.T, chunks []string) []aipapi.Event {
	t.Helper()
	s := &chatStream{}
	for _, raw := range chunks {
		if err := s.handleChunk(decodeLeanChunk(t, raw)); err != nil {
			t.Fatal(err)
		}
	}
	var out []aipapi.Event
	for _, ev := range stream.DrainPending(&s.pending) {
		switch ev.Kind {
		case aipapi.EventToolCallStarted, aipapi.EventToolCallArgsDelta, aipapi.EventToolCallFinished:
			out = append(out, ev)
		}
	}
	return out
}

func requireChatToolLifecycle(t *testing.T, got, want []aipapi.Event) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("tool lifecycle len=%d want %d\ngot=%+v", len(got), len(want), got)
	}
	for i := range want {
		g, w := got[i], want[i]
		if g.Kind != w.Kind || g.ToolCallID != w.ToolCallID || g.ToolName != w.ToolName || g.Delta != w.Delta {
			t.Fatalf("lifecycle[%d]=%+v want %+v", i, g, w)
		}
	}
}

// The SSE shapes below mirror connector-support/openaicompat's
// stream_tool_finish_test.go goldens: the dual-mapper finish contract
// (conformance TestParity_OpenAICompat_toolCallStreamFinishContract)
// requires the essential lean decoder to pin the same lifecycles.
func TestHandleChunk_multiToolCallFinishByIndex(t *testing.T) {
	t.Parallel()
	got := chatToolLifecycle(t, []string{
		`{"id":"cc_multi","choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_ma","type":"function","function":{"name":"alpha"}}]},"finish_reason":null}]}`,
		`{"id":"cc_multi","choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_mb","type":"function","function":{"name":"beta"}}]},"finish_reason":null}]}`,
		`{"id":"cc_multi","choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"a\":1}"}}]},"finish_reason":null}]}`,
		`{"id":"cc_multi","choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"{\"b\":2}"}}]},"finish_reason":null}]}`,
		`{"id":"cc_multi","choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
	})
	requireChatToolLifecycle(t, got, []aipapi.Event{
		{Kind: aipapi.EventToolCallStarted, ToolCallID: "call_ma", ToolName: "alpha"},
		{Kind: aipapi.EventToolCallStarted, ToolCallID: "call_mb", ToolName: "beta"},
		{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "call_ma", Delta: `{"a":1}`},
		{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "call_mb", Delta: `{"b":2}`},
		{Kind: aipapi.EventToolCallFinished, ToolCallID: "call_ma"},
		{Kind: aipapi.EventToolCallFinished, ToolCallID: "call_mb"},
	})
}

func TestHandleChunk_toolCallStartedOnIDOnlyChunk(t *testing.T) {
	t.Parallel()
	got := chatToolLifecycle(t, []string{
		`{"id":"cc_idonly","choices":[{"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_idonly","type":"function","function":{}}]},"finish_reason":null}]}`,
		`{"id":"cc_idonly","choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"q\":1}"}}]},"finish_reason":null}]}`,
		`{"id":"cc_idonly","choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
	})
	requireChatToolLifecycle(t, got, []aipapi.Event{
		{Kind: aipapi.EventToolCallStarted, ToolCallID: "call_idonly", ToolName: ""},
		{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "call_idonly", Delta: `{"q":1}`},
		{Kind: aipapi.EventToolCallFinished, ToolCallID: "call_idonly"},
	})
}

func TestHandleChunk_toolCallStartedOnceOnIDThenNameSplit(t *testing.T) {
	t.Parallel()
	got := chatToolLifecycle(t, []string{
		`{"id":"cc_split","choices":[{"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_split","type":"function","function":{}}]},"finish_reason":null}]}`,
		`{"id":"cc_split","choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"get_weather","arguments":"{\"city\""}}]},"finish_reason":null}]}`,
		`{"id":"cc_split","choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":":\"NYC\"}"}}]},"finish_reason":null}]}`,
		`{"id":"cc_split","choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
	})
	requireChatToolLifecycle(t, got, []aipapi.Event{
		{Kind: aipapi.EventToolCallStarted, ToolCallID: "call_split", ToolName: ""},
		{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "call_split", Delta: `{"city"`},
		{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "call_split", Delta: `:"NYC"}`},
		{Kind: aipapi.EventToolCallFinished, ToolCallID: "call_split"},
	})
}

func TestHandleChunk_usageDetails(t *testing.T) {
	t.Parallel()
	raw := `{"id":"cc_usage","object":"chat.completion.chunk","created":1715620000,"model":"gpt-4o-mini","choices":[],"usage":{"prompt_tokens":11,"completion_tokens":8,"total_tokens":19,"prompt_tokens_details":{"cached_tokens":3,"x_aip_cache_write_tokens":2},"completion_tokens_details":{"reasoning_tokens":5}}}`
	ch := decodeLeanChunk(t, raw)

	s := &chatStream{}
	if err := s.handleChunk(ch); err != nil {
		t.Fatal(err)
	}

	ev := findUsageEvent(t, stream.DrainPending(&s.pending))
	if ev.InputTokens != 11 || ev.OutputTokens != 8 {
		t.Fatalf("usage tokens: in=%d out=%d", ev.InputTokens, ev.OutputTokens)
	}
	assertUsageIntField(t, ev, "CacheReadTokens", 3)
	assertUsageIntField(t, ev, "CacheWriteTokens", 2)
	assertUsageIntField(t, ev, "ReasoningTokens", 5)
	assertUsageIntField(t, ev, "TotalTokens", 19)
	assertUsageRawJSONContains(t, ev, "total_tokens")
}

func TestChatStream_Recv_wrapsSDKErr(t *testing.T) {
	t.Parallel()
	root := errors.New("root")
	es := newChatStream(newLeanSSESource(nil, root), 0, nil, false)
	s, ok := es.(*chatStream)
	if !ok {
		t.Fatalf("newChatStream returned %T", es)
	}
	_, err := s.Recv(context.Background())
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "openai-legacy: recv stream") {
		t.Fatalf("got %q", err.Error())
	}
	if !errors.Is(err, root) {
		t.Fatalf("underlying: %v", err)
	}
}

func findUsageEvent(t *testing.T, events []aipapi.Event) aipapi.Event {
	t.Helper()
	for _, ev := range events {
		if ev.Kind == aipapi.EventUsageDelta {
			return ev
		}
	}
	t.Fatalf("usage event not found in %+v", events)
	return aipapi.Event{}
}

func assertUsageIntField(t *testing.T, ev aipapi.Event, name string, want int64) {
	t.Helper()
	field := reflect.ValueOf(ev).FieldByName(name)
	if !field.IsValid() {
		return
	}
	if got := field.Int(); got != want {
		t.Fatalf("%s: got %d, want %d", name, got, want)
	}
}

func assertUsageRawJSONContains(t *testing.T, ev aipapi.Event, needle string) {
	t.Helper()
	field := reflect.ValueOf(ev).FieldByName("RawUsageJSON")
	if !field.IsValid() {
		return
	}
	switch field.Kind() {
	case reflect.String:
		if !strings.Contains(field.String(), needle) {
			t.Fatalf("RawUsageJSON: %q does not contain %q", field.String(), needle)
		}
	case reflect.Slice:
		if !strings.Contains(string(field.Bytes()), needle) {
			t.Fatalf("RawUsageJSON: %q does not contain %q", string(field.Bytes()), needle)
		}
	}
}
