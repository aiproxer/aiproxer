package openailegacy_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openailegacy"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func interleavedAgentEvents() []aipapi.Event {
	return []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventReasoningDelta, Delta: "plan"},
		{Kind: aipapi.EventTextDelta, Delta: "tool ran"},
		{Kind: aipapi.EventReasoningDelta, Delta: "late"},
		{Kind: aipapi.EventReasoningDelta, Delta: "r"},
		{Kind: aipapi.EventTextDelta, Delta: "answer"},
		{Kind: aipapi.EventResponseFinished},
	}
}

// streamChannels returns the reasoning and content deltas in wire order.
func streamChannels(t *testing.T, body string) []string {
	t.Helper()
	var got []string
	for line := range strings.SplitSeq(body, "\n") {
		payload, ok := strings.CutPrefix(line, "data: ")
		if !ok || payload == "[DONE]" {
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			t.Fatal(err)
		}
		for _, c := range chunk.Choices {
			if c.Delta.ReasoningContent != "" {
				got = append(got, "reasoning:"+c.Delta.ReasoningContent)
			}
			if c.Delta.Content != "" {
				got = append(got, "content:"+c.Delta.Content)
			}
		}
	}
	return got
}

func TestChatCompletions_reasoningAfterVisibleOutputIsOmittedAndReported(t *testing.T) {
	t.Parallel()
	call := &aipapi.Call{Extensions: mustModelExt(t, "agent")}
	for _, tc := range []struct {
		name      string
		keep      bool
		stream    []string
		reasoning string
		reported  [2]int
	}{
		{
			name:      "default omits",
			stream:    []string{"reasoning:plan", "content:tool ran", "content:answer"},
			reasoning: "plan",
			reported:  [2]int{2, 5},
		},
		{
			name:      "keep restores grouping",
			keep:      true,
			stream:    []string{"reasoning:plan", "content:tool ran", "reasoning:late", "reasoning:r", "content:answer"},
			reasoning: "planlater",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var reported [2]int
			opts := openailegacy.EncodeOptions{
				CompletionID:      "chatcmpl_late",
				CreatedAt:         1,
				KeepLateReasoning: tc.keep,
				OnLateReasoningOmitted: func(_ context.Context, deltas, bytes int) {
					reported[0] += deltas
					reported[1] += bytes
				},
			}
			rec := httptest.NewRecorder()
			if err := openailegacy.WriteStreamSSE(t.Context(), rec, call, aipapi.NewFixedEventStream(interleavedAgentEvents()), opts); err != nil {
				t.Fatal(err)
			}
			if got := streamChannels(t, rec.Body.String()); strings.Join(got, "|") != strings.Join(tc.stream, "|") {
				t.Fatalf("stream = %q, want %q", got, tc.stream)
			}
			if reported != tc.reported {
				t.Fatalf("streamed omission report = %v, want %v", reported, tc.reported)
			}

			reported = [2]int{}
			rec = httptest.NewRecorder()
			if err := openailegacy.WriteNonStreamJSON(t.Context(), rec, call, aipapi.NewFixedEventStream(interleavedAgentEvents()), opts); err != nil {
				t.Fatal(err)
			}
			var resp struct {
				Choices []struct {
					Message struct {
						Content          string `json:"content"`
						ReasoningContent string `json:"reasoning_content"`
					} `json:"message"`
				} `json:"choices"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			msg := resp.Choices[0].Message
			if msg.ReasoningContent != tc.reasoning || msg.Content != "tool rananswer" {
				t.Fatalf("collected message = %+v", msg)
			}
			if reported != tc.reported {
				t.Fatalf("collected omission report = %v, want %v", reported, tc.reported)
			}
		})
	}
}
