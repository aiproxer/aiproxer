package anthropicmessages

import (
	"encoding/json"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
)

// A message_delta carrying only cumulative output counters must not leave a
// non-zero TotalTokens value with absent presence: downstream evidence
// validation rejects that shape.
func TestUsageFromMessageDelta_OutputOnlyLeavesAbsentTotalZero(t *testing.T) {
	t.Parallel()
	raw := `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7}}`
	var union anthropic.MessageStreamEventUnion
	if err := json.Unmarshal([]byte(raw), &union); err != nil {
		t.Fatal(err)
	}
	delta, ok := union.AsAny().(anthropic.MessageDeltaEvent)
	if !ok {
		t.Fatalf("decoded event type = %T, want MessageDeltaEvent", union.AsAny())
	}
	ev := usageFromMessageDelta(delta)
	if ev == nil {
		t.Fatal("usage event is nil")
	}
	if !ev.UsagePresence.OutputTokens || ev.OutputTokens != 7 {
		t.Fatalf("output = %+v value=%d, want present 7", ev.UsagePresence, ev.OutputTokens)
	}
	if ev.UsagePresence.TotalTokens || ev.TotalTokens != 0 {
		t.Fatalf("total = present:%v value:%d, want absent zero", ev.UsagePresence.TotalTokens, ev.TotalTokens)
	}
}

// A message_start carrying only one side of input/output must not leave a
// synthesized non-zero TotalTokens value with absent presence either.
func TestUsageFromMessageStart_PartialPresenceLeavesAbsentTotalZero(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name          string
		raw           string
		input         int
		inputPresent  bool
		output        int
		outputPresent bool
	}{
		{
			name:         "input only",
			raw:          `{"type":"message_start","message":{"id":"msg_partial_in","type":"message","role":"assistant","content":[],"model":"claude","usage":{"input_tokens":9}}}`,
			input:        9,
			inputPresent: true,
		},
		{
			name:          "output only",
			raw:           `{"type":"message_start","message":{"id":"msg_partial_out","type":"message","role":"assistant","content":[],"model":"claude","usage":{"output_tokens":4}}}`,
			output:        4,
			outputPresent: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var union anthropic.MessageStreamEventUnion
			if err := json.Unmarshal([]byte(tc.raw), &union); err != nil {
				t.Fatal(err)
			}
			start, ok := union.AsAny().(anthropic.MessageStartEvent)
			if !ok {
				t.Fatalf("decoded event type = %T, want MessageStartEvent", union.AsAny())
			}
			ev := usageFromMessageStart(start)
			if ev == nil {
				t.Fatal("usage event is nil")
			}
			if ev.InputTokens != tc.input || ev.UsagePresence.InputTokens != tc.inputPresent {
				t.Fatalf("input = present:%v value:%d, want present:%v value:%d", ev.UsagePresence.InputTokens, ev.InputTokens, tc.inputPresent, tc.input)
			}
			if ev.OutputTokens != tc.output || ev.UsagePresence.OutputTokens != tc.outputPresent {
				t.Fatalf("output = present:%v value:%d, want present:%v value:%d", ev.UsagePresence.OutputTokens, ev.OutputTokens, tc.outputPresent, tc.output)
			}
			if ev.UsagePresence.TotalTokens || ev.TotalTokens != 0 {
				t.Fatalf("total = present:%v value:%d, want absent zero", ev.UsagePresence.TotalTokens, ev.TotalTokens)
			}
		})
	}
}
