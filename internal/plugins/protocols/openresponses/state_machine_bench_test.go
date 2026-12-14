package openresponses

import (
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// benchmarkStateMachine returns a state machine already moved past
// response.created/message start so a text delta measures the steady-state
// per-event cost an OpenResponses stream pays for every chunk.
func benchmarkStateMachine(b *testing.B) *StateMachine {
	b.Helper()
	sm := NewStateMachine(EnvelopeMetadata{
		ResponseID: "resp_bench",
		CreatedAt:  time.Unix(0, 0),
		Model:      "model-x",
	}, aipapi.GenerationOptions{})
	if _, err := sm.ProcessCanonicalEvent(aipapi.Event{Kind: aipapi.EventResponseStarted}); err != nil {
		b.Fatal(err)
	}
	if _, err := sm.ProcessCanonicalEvent(aipapi.Event{Kind: aipapi.EventMessageStarted}); err != nil {
		b.Fatal(err)
	}
	return sm
}

// BenchmarkProcessTextDeltaStream reports the amortized cost of one canonical
// text delta in a streaming response. It uses the append variant with a
// reused scratch slice, mirroring driveStateMachine's synchronous
// consumption in the frontend.
func BenchmarkProcessTextDeltaStream(b *testing.B) {
	const deltasPerStream = 256
	ev := aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "hello world delta chunk"}
	b.ReportAllocs()
	for b.Loop() {
		sm := benchmarkStateMachine(b)
		var scratch []StreamEvent
		for range deltasPerStream {
			var err error
			scratch, err = sm.ProcessCanonicalEventAppend(scratch, ev)
			if err != nil {
				b.Fatal(err)
			}
		}
	}
}

// BenchmarkProcessTextDeltaEscapedStream covers deltas that need JSON escaping,
// which take the accounting slow path instead of the plain-ASCII fast path.
func BenchmarkProcessTextDeltaEscapedStream(b *testing.B) {
	const deltasPerStream = 256
	ev := aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "quote:\" and \\ slash and <tag> & ünïcode"}
	b.ReportAllocs()
	for b.Loop() {
		sm := benchmarkStateMachine(b)
		var scratch []StreamEvent
		for range deltasPerStream {
			var err error
			scratch, err = sm.ProcessCanonicalEventAppend(scratch, ev)
			if err != nil {
				b.Fatal(err)
			}
		}
	}
}
