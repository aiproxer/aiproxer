package openresponses

import (
	"reflect"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// TestProcessCanonicalEventAppend_ClearsReusedScratchTail pins that reusing
// a scratch slice does not retain pointers from a previous burst in the
// backing array beyond the returned length.
// TestProcessCanonicalEventAppend_ErrorClearsFailedBurstBacking pins the
// error-path half of the scratch-reuse contract: when a handler appends
// events and a later step in the same call fails (here ValidateItemCount
// after the close events were appended), the returned length-zero slice's
// backing array must retain none of the failed transaction's events.
func TestProcessCanonicalEventAppend_ErrorClearsFailedBurstBacking(t *testing.T) {
	t.Parallel()
	limits := DefaultLimits()
	limits.MaxItemCount = 1
	sm := NewStateMachine(EnvelopeMetadata{
		ResponseID: "resp_append_err",
		CreatedAt:  time.Unix(0, 0),
		Model:      "model-x",
	}, aipapi.GenerationOptions{}, limits)
	if _, err := sm.ProcessCanonicalEvent(aipapi.Event{Kind: aipapi.EventResponseStarted}); err != nil {
		t.Fatal(err)
	}
	burst, err := sm.ProcessCanonicalEventAppend(nil, aipapi.Event{Kind: aipapi.EventMessageStarted})
	if err != nil {
		t.Fatal(err)
	}
	if len(burst) == 0 {
		t.Fatal("message-started burst emitted no events")
	}

	// Reusing burst: handleMessageStarted appends the close events for the
	// active item, then startMessageItem fails ValidateItemCount (a second
	// item exceeds the limit of 1) and the transaction rolls back.
	events, err := sm.ProcessCanonicalEventAppend(burst, aipapi.Event{Kind: aipapi.EventMessageStarted})
	if err == nil {
		t.Fatal("second message-started must exceed MaxItemCount=1")
	}
	if len(events) != 0 {
		t.Fatalf("error return length = %d, want 0", len(events))
	}
	backing := events[:cap(events)]
	for i := range backing {
		if !reflect.DeepEqual(backing[i], StreamEvent{}) {
			t.Fatalf("failed-burst backing[%d] retains %+v, want zero StreamEvent", i, backing[i])
		}
	}
}

func TestProcessCanonicalEventAppend_ClearsReusedScratchTail(t *testing.T) {
	t.Parallel()
	sm := NewStateMachine(EnvelopeMetadata{
		ResponseID: "resp_append",
		CreatedAt:  time.Unix(0, 0),
		Model:      "model-x",
	}, aipapi.GenerationOptions{})
	if _, err := sm.ProcessCanonicalEvent(aipapi.Event{Kind: aipapi.EventResponseStarted}); err != nil {
		t.Fatal(err)
	}

	// One reasoning part carrying text, signature, and opaque bursts into
	// several wire events (item added, created, and up to three deltas).
	burst, err := sm.ProcessCanonicalEventAppend(nil, aipapi.Event{
		Kind: aipapi.EventReasoningPart,
		Reasoning: &aipapi.ReasoningPart{
			Text:      "thinking",
			Signature: "sig",
			Opaque:    []byte("opaque"),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(burst) < 2 {
		t.Fatalf("reasoning part burst = %d events, want at least 2", len(burst))
	}

	events, err := sm.ProcessCanonicalEventAppend(burst, aipapi.Event{
		Kind:  aipapi.EventReasoningDelta,
		Delta: "x",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) == 0 {
		t.Fatal("reasoning delta emitted no events")
	}
	backing := events[:cap(events)]
	for i := len(events); i < len(backing); i++ {
		if !reflect.DeepEqual(backing[i], StreamEvent{}) {
			t.Fatalf("reused scratch tail[%d] retains previous burst event %+v, want zero", i, backing[i])
		}
	}
}
