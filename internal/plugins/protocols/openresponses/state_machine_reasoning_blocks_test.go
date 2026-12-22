package openresponses

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func allTrajectoryReasoning(t *testing.T, sm *StateMachine) []*aipapi.ReasoningPart {
	t.Helper()
	var parts []*aipapi.ReasoningPart
	for _, item := range sm.Trajectory() {
		if item.Kind == aipapi.ItemKindReasoning && item.Reasoning != nil && item.Reasoning.Reasoning != nil {
			parts = append(parts, item.Reasoning.Reasoning)
		}
	}
	return parts
}

func redactedEnvelope(t *testing.T, data string) []byte {
	t.Helper()
	opaque, err := json.Marshal(map[string]string{"type": "redacted_thinking", "data": data})
	if err != nil {
		t.Fatal(err)
	}
	return opaque
}

// Claim: a second signed thinking block in one turn materializes as its
// own reasoning item; the first block's signature never absorbs the
// second block's text.
// Source: Anthropic/Bedrock backends emit signature_delta as the terminal
// delta of a thinking block; a following reasoning text delta belongs to
// the next block. pkg/aipsdk/continuation stream_recorder already splits
// on reasoning-after-signature.
// Mutant: remove the reasoning-after-signature split ->
// one merged item with concatenated text+signature -> FAIL.
func TestStateMachine_ConsecutiveThinkingBlocksSplit(t *testing.T) {
	t.Parallel()
	sm := newSignatureStateMachine()
	feedEvents(t, sm, []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventReasoningDelta, Delta: "plan-a"},
		{Kind: aipapi.EventReasoningSignatureDelta, Signature: "sig-a"},
		{Kind: aipapi.EventReasoningDelta, Delta: "plan-b"},
		{Kind: aipapi.EventReasoningSignatureDelta, Signature: "sig-b"},
		{Kind: aipapi.EventTextDelta, Delta: "ans"},
		{Kind: aipapi.EventResponseFinished},
	})
	parts := allTrajectoryReasoning(t, sm)
	if len(parts) != 2 {
		t.Fatalf("reasoning items = %d, want 2 (%+v)", len(parts), parts)
	}
	if parts[0].Text != "plan-a" || parts[0].Signature != "sig-a" {
		t.Fatalf("first block text/signature = %q/%q, want plan-a/sig-a", parts[0].Text, parts[0].Signature)
	}
	if parts[1].Text != "plan-b" || parts[1].Signature != "sig-b" {
		t.Fatalf("second block text/signature = %q/%q, want plan-b/sig-b", parts[1].Text, parts[1].Signature)
	}
}

// Claim: each complete redacted_thinking envelope is its own reasoning
// item; consecutive envelopes never concatenate into invalid JSON.
// Source: Anthropic/Bedrock backends emit one EventReasoningOpaqueDelta
// per complete redacted_thinking block (envelope bytes), and the
// preservation observer, continuation recorder, and Anthropic frontend
// all treat each event as a standalone block.
// Mutant: append the second envelope to the first item's Opaque ->
// Opaque holds two concatenated JSON objects -> FAIL.
func TestStateMachine_ConsecutiveRedactedBlocksSplit(t *testing.T) {
	t.Parallel()
	sm := newSignatureStateMachine()
	envA := redactedEnvelope(t, "blob-a")
	envB := redactedEnvelope(t, "blob-b")
	feedEvents(t, sm, []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventReasoningOpaqueDelta, Opaque: envA},
		{Kind: aipapi.EventReasoningOpaqueDelta, Opaque: envB},
		{Kind: aipapi.EventTextDelta, Delta: "ans"},
		{Kind: aipapi.EventResponseFinished},
	})
	parts := allTrajectoryReasoning(t, sm)
	if len(parts) != 2 {
		t.Fatalf("reasoning items = %d, want 2", len(parts))
	}
	if string(parts[0].Opaque) != string(envA) {
		t.Fatalf("first opaque = %s, want %s", parts[0].Opaque, envA)
	}
	if string(parts[1].Opaque) != string(envB) {
		t.Fatalf("second opaque = %s, want %s", parts[1].Opaque, envB)
	}
}

// Claim: a redacted_thinking envelope following a signed thinking block
// is a separate reasoning item; the thinking item keeps no opaque bytes.
// Source: same standalone-block contract as above — Anthropic emits
// thinking and redacted_thinking as distinct content blocks.
// Mutant: append the envelope onto the active thinking item ->
// one item carrying text+signature+redacted opaque -> FAIL.
func TestStateMachine_RedactedAfterThinkingSplits(t *testing.T) {
	t.Parallel()
	sm := newSignatureStateMachine()
	env := redactedEnvelope(t, "blob-r")
	feedEvents(t, sm, []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventReasoningDelta, Delta: "plan"},
		{Kind: aipapi.EventReasoningSignatureDelta, Signature: "sig-a"},
		{Kind: aipapi.EventReasoningOpaqueDelta, Opaque: env},
		{Kind: aipapi.EventTextDelta, Delta: "ans"},
		{Kind: aipapi.EventResponseFinished},
	})
	parts := allTrajectoryReasoning(t, sm)
	if len(parts) != 2 {
		t.Fatalf("reasoning items = %d, want 2", len(parts))
	}
	if len(parts[0].Opaque) != 0 {
		t.Fatalf("thinking item opaque = %s, want empty", parts[0].Opaque)
	}
	if string(parts[1].Opaque) != string(env) {
		t.Fatalf("redacted item opaque = %s, want %s", parts[1].Opaque, env)
	}
}

// Claim: non-envelope opaque deltas still accumulate onto the active
// reasoning item (the openresponsescompat completed-part translation
// emits text+signature+opaque deltas for ONE part, and fragmented
// opaque byte streams append).
// Source: internal/plugins/backends/openresponsescompat reasoningOutputEvents
// converts one completed part into sequential delta events.
// Mutant: split on every opaque delta ->
// the completed part's opaque lands on a second item -> FAIL.
func TestStateMachine_NonEnvelopeOpaqueAccumulatesOntoThinking(t *testing.T) {
	t.Parallel()
	sm := newSignatureStateMachine()
	feedEvents(t, sm, []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventReasoningDelta, Delta: "plan"},
		{Kind: aipapi.EventReasoningSignatureDelta, Signature: "sig-a"},
		{Kind: aipapi.EventReasoningOpaqueDelta, Opaque: []byte(`{"type":"other_opaque","data":"blob"}`)},
		{Kind: aipapi.EventTextDelta, Delta: "ans"},
		{Kind: aipapi.EventResponseFinished},
	})
	parts := allTrajectoryReasoning(t, sm)
	if len(parts) != 1 {
		t.Fatalf("reasoning items = %d, want 1 accumulated completed part", len(parts))
	}
	if string(parts[0].Opaque) != `{"type":"other_opaque","data":"blob"}` {
		t.Fatalf("opaque = %s, want non-envelope JSON on the thinking item", parts[0].Opaque)
	}
}

// Claim: thinking text+signature following a complete redacted_thinking
// envelope opens a new reasoning item; the redacted item stays
// opaque-only (the envelope terminates its item).
// Source: Anthropic emits redacted_thinking and thinking as distinct
// content blocks in either order.
// Mutant: drop the activeReasoningPartComplete marking after an envelope
// -> text+signature append onto the redacted item -> one merged item -> FAIL.
func TestStateMachine_ThinkingAfterRedactedSplits(t *testing.T) {
	t.Parallel()
	sm := newSignatureStateMachine()
	env := redactedEnvelope(t, "blob-t")
	feedEvents(t, sm, []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventReasoningOpaqueDelta, Opaque: env},
		{Kind: aipapi.EventReasoningDelta, Delta: "plan"},
		{Kind: aipapi.EventReasoningSignatureDelta, Signature: "sig-a"},
		{Kind: aipapi.EventTextDelta, Delta: "ans"},
		{Kind: aipapi.EventResponseFinished},
	})
	parts := allTrajectoryReasoning(t, sm)
	if len(parts) != 2 {
		t.Fatalf("reasoning items = %d, want 2 (redacted, then thinking)", len(parts))
	}
	if string(parts[0].Opaque) != string(env) || parts[0].Text != "" || parts[0].Signature != "" {
		t.Fatalf("redacted item = text %q signature %q opaque %s, want opaque-only", parts[0].Text, parts[0].Signature, parts[0].Opaque)
	}
	if parts[1].Text != "plan" || parts[1].Signature != "sig-a" || len(parts[1].Opaque) != 0 {
		t.Fatalf("thinking item text/signature = %q/%q opaque %s, want plan/sig-a without opaque", parts[1].Text, parts[1].Signature, parts[1].Opaque)
	}
}

// Claim: a complete redacted_thinking envelope following accumulated
// non-envelope opaque bytes opens a new item instead of concatenating
// onto them.
// Source: accumulated opaque bytes mean the active item already carries
// a payload the envelope must not extend into invalid JSON.
// Mutant: drop the accumulated-opaque term from the envelope split ->
// the envelope appends to the accumulated bytes -> one item holding
// two concatenated JSON values -> FAIL.
func TestStateMachine_RedactedAfterNonEnvelopeOpaqueSplits(t *testing.T) {
	t.Parallel()
	sm := newSignatureStateMachine()
	other := []byte(`{"type":"other_opaque","data":"blob"}`)
	env := redactedEnvelope(t, "blob-e")
	feedEvents(t, sm, []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventReasoningOpaqueDelta, Opaque: other},
		{Kind: aipapi.EventReasoningOpaqueDelta, Opaque: env},
		{Kind: aipapi.EventTextDelta, Delta: "ans"},
		{Kind: aipapi.EventResponseFinished},
	})
	parts := allTrajectoryReasoning(t, sm)
	if len(parts) != 2 {
		t.Fatalf("reasoning items = %d, want 2 (non-envelope opaque, then redacted)", len(parts))
	}
	if string(parts[0].Opaque) != string(other) {
		t.Fatalf("first opaque = %s, want %s", parts[0].Opaque, other)
	}
	if string(parts[1].Opaque) != string(env) {
		t.Fatalf("second opaque = %s, want %s", parts[1].Opaque, env)
	}
}
