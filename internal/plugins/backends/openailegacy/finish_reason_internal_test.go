package openailegacy

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func drainLegacyTerminal(t *testing.T, payloads []string) aipapi.Event {
	t.Helper()
	var body strings.Builder
	for _, payload := range payloads {
		body.WriteString("data: " + payload + "\n\n")
	}
	es := newChatStream(newLeanSSESource(io.NopCloser(bytes.NewReader([]byte(body.String()))), nil), 0, nil, false)
	defer func() { _ = es.Close() }()

	var terminal aipapi.Event
	sawTerminal := false
	for {
		ev, err := es.Recv(context.Background())
		if err != nil {
			if err == io.EOF {
				break
			}
			t.Fatalf("recv: %v", err)
		}
		if ev.Kind == aipapi.EventResponseFinished {
			terminal = ev
			sawTerminal = true
		}
	}
	if !sawTerminal {
		t.Fatal("no EventResponseFinished emitted")
	}
	return terminal
}

// TestChatStream_terminalFinishReason pins the canonical terminal mapping for an
// OpenAI legacy chat stream: output-token-limit carries
// ResponseStatus/FinishReason, content-filter refusal is carried verbatim
// with no incomplete classification. Clean and tool stops stay empty so the
// continuation recorder never mislabels them incomplete.
func TestChatStream_terminalFinishReason(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		payloads   []string
		wantStatus string
		wantFinish string
	}{
		{
			name:       "length_truncation",
			wantStatus: "incomplete",
			wantFinish: "length",
			payloads: []string{
				`{"id":"c","object":"chat.completion.chunk","created":0,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"cut off he"},"finish_reason":null}]}`,
				`{"id":"c","object":"chat.completion.chunk","created":0,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"length"}]}`,
			},
		},
		{
			name: "clean_stop",
			payloads: []string{
				`{"id":"c","object":"chat.completion.chunk","created":0,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"hello"},"finish_reason":null}]}`,
				`{"id":"c","object":"chat.completion.chunk","created":0,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
			},
		},
		{
			name: "tool_calls_stop",
			payloads: []string{
				`{"id":"c","object":"chat.completion.chunk","created":0,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_ab","type":"function","function":{"name":"get_weather","arguments":"{}"}}]},"finish_reason":null}]}`,
				`{"id":"c","object":"chat.completion.chunk","created":0,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
			},
		},
		{
			name:       "length_inside_tool_call",
			wantStatus: "incomplete",
			wantFinish: "length",
			payloads: []string{
				`{"id":"c","object":"chat.completion.chunk","created":0,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_ab","type":"function","function":{"name":"get_weather","arguments":"{\"city\":"}}]},"finish_reason":null}]}`,
				`{"id":"c","object":"chat.completion.chunk","created":0,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"length"}]}`,
			},
		},
		{
			name:       "content_filter_refusal",
			wantFinish: "content_filter",
			payloads: []string{
				`{"id":"c","object":"chat.completion.chunk","created":0,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"I cannot help with that"},"finish_reason":null}]}`,
				`{"id":"c","object":"chat.completion.chunk","created":0,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"content_filter"}]}`,
			},
		},
		{
			// Some relays stamp an empty finish_reason on every chunk. Empty
			// means absent, never a terminal classification.
			name: "empty_finish_reason",
			payloads: []string{
				`{"id":"c","object":"chat.completion.chunk","created":0,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"hello"},"finish_reason":null}]}`,
				`{"id":"c","object":"chat.completion.chunk","created":0,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":""}]}`,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			terminal := drainLegacyTerminal(t, tc.payloads)
			if terminal.ResponseStatus != tc.wantStatus {
				t.Fatalf("ResponseStatus = %q, want %q", terminal.ResponseStatus, tc.wantStatus)
			}
			if terminal.FinishReason != tc.wantFinish {
				t.Fatalf("FinishReason = %q, want %q", terminal.FinishReason, tc.wantFinish)
			}
		})
	}
}
