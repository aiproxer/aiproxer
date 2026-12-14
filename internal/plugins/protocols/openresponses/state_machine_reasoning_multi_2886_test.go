package openresponses

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func newReasoningPart2886(id, text string) *aipapi.ReasoningPart {
	return &aipapi.ReasoningPart{
		ID:             id,
		Dialect:        aipapi.ReasoningDialectOpenAIResponsesItemV1,
		Text:           text,
		Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"` + text + `"}]`),
		SummaryPresent: true,
	}
}

// Claim: each EventReasoningPart carries one complete reasoning part
// (pkg/aipapi/events.go), so two consecutive reasoning parts from the
// Responses stream mapper must produce two distinct reasoning output items
// with their own ids and payloads.
// Source: #2886 cross-dialect follow-up; Responses turns can contain several
// reasoning items (reasoningByIndex in openairesponsestream).
// Mutant: reuse the active reasoning item for a second EventReasoningPart ->
// the first part is overwritten and attributed to the wrong id -> FAIL.
func TestStateMachine_ConsecutiveReasoningPartsPreserved2886(t *testing.T) {
	t.Parallel()
	sm := NewStateMachine(EnvelopeMetadata{ResponseID: "resp_multi_2886", CreatedAt: time.Unix(1715620000, 0), Model: "muse-ember-1.1"}, aipapi.GenerationOptions{})
	for _, ev := range []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventReasoningPart, Reasoning: newReasoningPart2886("rs_1", "plan-1")},
		{Kind: aipapi.EventReasoningPart, Reasoning: newReasoningPart2886("rs_2", "plan-2")},
		{Kind: aipapi.EventResponseFinished},
	} {
		if _, err := sm.ProcessCanonicalEvent(ev); err != nil {
			t.Fatalf("%s: %v", ev.Kind, err)
		}
	}
	res, _, err := sm.AccumulateResource()
	if err != nil {
		t.Fatalf("AccumulateResource: %v", err)
	}
	raw, err := json.Marshal(res.Output)
	if err != nil {
		t.Fatal(err)
	}
	got := string(raw)
	for _, want := range []string{`"id":"rs_1"`, `"plan-1"`, `"id":"rs_2"`, `"plan-2"`} {
		if !strings.Contains(got, want) {
			t.Fatalf("output must preserve both reasoning items, missing %s: %s", want, got)
		}
	}
	var reasoningItems int
	for _, item := range sm.Trajectory() {
		if item.Kind == aipapi.ItemKindReasoning {
			reasoningItems++
		}
	}
	if reasoningItems != 2 {
		t.Fatalf("trajectory reasoning items = %d, want 2: %s", reasoningItems, got)
	}
}

// Claim: a progressive EventReasoningDelta after a complete
// EventReasoningPart opens its own reasoning item instead of appending to
// the completed part's item. EventReasoningPart carries one complete
// historical part (pkg/aipapi/events.go); the delta is a distinct
// progressive segment, exactly as Collect keeps Delta text separate from
// ReasoningParts and as the openai-responses frontend closes the exact
// part before a delta opens a minted item (encode_stream.go).
// Source: #2886 batch review cross-check; commit 8 split Part->Part but
// left Part->Delta merging into the completed item.
// Mutant: reuse the active reasoning item for a delta after a part ->
// delta text is concatenated onto the completed part (builder seeded from
// part.Text) under the part's upstream id, producing a chimera item whose
// Text no longer matches its Summary -> FAIL.
func TestStateMachine_ReasoningDeltaAfterPartOpensNewItem2886(t *testing.T) {
	t.Parallel()
	sm := NewStateMachine(EnvelopeMetadata{ResponseID: "resp_part_delta_2886", CreatedAt: time.Unix(1715620000, 0), Model: "muse-ember-1.1"}, aipapi.GenerationOptions{})
	part := newReasoningPart2886("rs_1", "plan-1")
	part.Status = aipapi.ItemStatusCompleted
	for _, ev := range []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventReasoningPart, Reasoning: part},
		{Kind: aipapi.EventReasoningDelta, Delta: "plan-2"},
		{Kind: aipapi.EventResponseFinished},
	} {
		if _, err := sm.ProcessCanonicalEvent(ev); err != nil {
			t.Fatalf("%s: %v", ev.Kind, err)
		}
	}
	var reasoning []aipapi.Item
	for _, item := range sm.Trajectory() {
		if item.Kind == aipapi.ItemKindReasoning {
			reasoning = append(reasoning, item)
		}
	}
	if len(reasoning) != 2 {
		t.Fatalf("trajectory reasoning items = %d, want 2 (part item + delta item): %+v", len(reasoning), sm.Trajectory())
	}
	first := reasoning[0].Reasoning.Reasoning
	if reasoning[0].ID != "rs_1" || first == nil || first.Text != "plan-1" || !strings.Contains(string(first.Summary), "plan-1") {
		t.Fatalf("first reasoning item must be the untouched completed part, got id=%q part=%+v", reasoning[0].ID, first)
	}
	second := reasoning[1].Reasoning.Reasoning
	if second == nil || second.Text != "plan-2" || len(second.Summary) != 0 {
		t.Fatalf("second reasoning item must carry only the delta text, got %+v", second)
	}
	if reasoning[1].ID == "rs_1" || second.ID != reasoning[1].ID {
		t.Fatalf("delta item must carry its own minted id on item and part, got item=%q part=%q", reasoning[1].ID, second.ID)
	}
}

// Claim: an EventReasoningPart after progressive EventReasoningDelta text
// opens its own reasoning item; the delta segment and the complete exact
// part are uncorrelated segments that must both survive (mirroring
// reasoningpreservation's prior-chat-delta flush and the openai-responses
// frontend's closeReasoningItem before emitExactReasoningPart).
// Source: #2886 batch review cross-check refuted the Delta->Part duplication
// candidate: no in-repo producer emits deltas and then a finalizing part
// for the same block (openairesponsestream buffers deltas internally and
// emits only the part; codex drops deltas), and the canonical contract
// treats Delta text and complete parts as distinct segments.
// Mutant: merge the part into the active delta item -> the exact part
// overwrites the delta segment (or vice versa) -> FAIL.
func TestStateMachine_ReasoningPartAfterDeltaOpensNewItem2886(t *testing.T) {
	t.Parallel()
	sm := NewStateMachine(EnvelopeMetadata{ResponseID: "resp_delta_part_2886", CreatedAt: time.Unix(1715620000, 0), Model: "muse-ember-1.1"}, aipapi.GenerationOptions{})
	for _, ev := range []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventReasoningDelta, Delta: "chat-plan"},
		{Kind: aipapi.EventReasoningPart, Reasoning: newReasoningPart2886("rs_9", "exact-plan")},
		{Kind: aipapi.EventResponseFinished},
	} {
		if _, err := sm.ProcessCanonicalEvent(ev); err != nil {
			t.Fatalf("%s: %v", ev.Kind, err)
		}
	}
	var reasoning []aipapi.Item
	for _, item := range sm.Trajectory() {
		if item.Kind == aipapi.ItemKindReasoning {
			reasoning = append(reasoning, item)
		}
	}
	if len(reasoning) != 2 {
		t.Fatalf("trajectory reasoning items = %d, want 2 (delta item + exact part item): %+v", len(reasoning), sm.Trajectory())
	}
	if got := reasoning[0].Reasoning.Reasoning; got == nil || got.Text != "chat-plan" {
		t.Fatalf("first reasoning item must be the delta segment, got %+v", got)
	}
	if reasoning[1].ID != "rs_9" {
		t.Fatalf("second reasoning item must carry the upstream part id, got %q", reasoning[1].ID)
	}
	if got := reasoning[1].Reasoning.Reasoning; got == nil || !strings.Contains(string(got.Summary), "exact-plan") {
		t.Fatalf("second reasoning item must carry the exact part summary, got %+v", got)
	}
}

// Claim: the wire item id and its reasoning part id always agree, so turn-2
// replay through DecodeRequest -> BridgeOpenResponsesReasoningPart cannot hit
// an id mismatch. Upstream ids are trimmed and collision-resolved exactly once.
// Source: StateMachine.handleReasoning contract comment ("Wire item ID and
// part ID must agree or replay bridging fails on ID mismatch").
// Mutant: assign the raw event part id onto the part after resolving the item
// id -> whitespace/suffixed ids desynchronize -> FAIL.
func TestStateMachine_ReasoningPartIDMatchesItemID2886(t *testing.T) {
	t.Parallel()
	sm := NewStateMachine(EnvelopeMetadata{ResponseID: "resp_id_2886", CreatedAt: time.Unix(1715620000, 0), Model: "muse-ember-1.1"}, aipapi.GenerationOptions{})
	part := newReasoningPart2886("  rs_trim  ", "plan")
	for _, ev := range []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventReasoningPart, Reasoning: part},
		{Kind: aipapi.EventResponseFinished},
	} {
		if _, err := sm.ProcessCanonicalEvent(ev); err != nil {
			t.Fatalf("%s: %v", ev.Kind, err)
		}
	}
	var found bool
	for _, item := range sm.Trajectory() {
		if item.Kind != aipapi.ItemKindReasoning || item.Reasoning == nil || item.Reasoning.Reasoning == nil {
			continue
		}
		found = true
		if item.ID != "rs_trim" {
			t.Fatalf("item id = %q, want trimmed rs_trim", item.ID)
		}
		if item.Reasoning.Reasoning.ID != item.ID {
			t.Fatalf("reasoning part id = %q must equal item id %q", item.Reasoning.Reasoning.ID, item.ID)
		}
	}
	if !found {
		t.Fatal("trajectory must contain a reasoning item")
	}
}

// Claim: the OpenResponses egress and the request encoder agree on when a
// dual-carried Responses envelope is dropped. The request encoder drops the
// envelope whenever the canonical carriers hold the payload (exact fields,
// id, text, or signature); the state machine must not leak it as an opaque
// delta in the same shape.
// Source: protocols/openresponses/encode.go reasoningContentPartItem.
// Mutant: gate only on exact fields -> an id+text part leaks the internal
// envelope as an opaque delta while the request encoder drops it -> FAIL.
func TestStateMachine_ResponsesPartWithIDAndTextDropsOpaque2886(t *testing.T) {
	t.Parallel()
	sm := NewStateMachine(EnvelopeMetadata{ResponseID: "resp_opaque_2886", CreatedAt: time.Unix(1715620000, 0), Model: "muse-ember-1.1"}, aipapi.GenerationOptions{})
	part := &aipapi.ReasoningPart{
		ID:      "rs_1",
		Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1,
		Text:    "plan",
		Opaque:  jsoncodec.RawMessage(`{"id":"rs_1"}`),
	}
	var events []StreamEvent
	for _, ev := range []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventReasoningPart, Reasoning: part},
		{Kind: aipapi.EventResponseFinished},
	} {
		evs, err := sm.ProcessCanonicalEvent(ev)
		if err != nil {
			t.Fatalf("%s: %v", ev.Kind, err)
		}
		events = append(events, evs...)
	}
	for _, e := range events {
		if e.Type == "response.reasoning.opaque.delta" {
			t.Fatalf("canonical id+text carriers must suppress the opaque delta, got %s", e.Type)
		}
	}
	res, _, err := sm.AccumulateResource()
	if err != nil {
		t.Fatalf("AccumulateResource: %v", err)
	}
	raw, err := json.Marshal(res.Output)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"opaque"`) {
		t.Fatalf("wire output must not leak the internal envelope as opaque: %s", raw)
	}
}
