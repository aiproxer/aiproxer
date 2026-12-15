package openresponses

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// Claim: a standalone reasoning part carrying only encrypted_content bytes
// (presence flag unset) encodes those bytes to the wire instead of an
// empty reasoning object.
// Source: EncodeItem treats len(EncryptedContent) > 0 as present (#2886);
// ReasoningHasExactResponsesFields is the gate to that branch.
// Mutant: omit encrypted bytes from ReasoningHasExactResponsesFields ->
// wire item is {"reasoning":{}} and the charged payload is dropped -> FAIL.
func TestEncodeRequest_EncryptedOnlyPartWithoutPresentEmitted2886(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{Items: []aipapi.Item{{
		Kind: aipapi.ItemKindReasoning, ID: "rs_1", Status: aipapi.ItemStatusCompleted,
		Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
			Dialect:          aipapi.ReasoningDialectOpenResponsesItemV1,
			EncryptedContent: jsoncodec.RawMessage(`"enc-opaque"`),
		}},
	}}}
	body, err := EncodeRequest(call)
	if err != nil {
		t.Fatalf("EncodeRequest: %v", err)
	}
	if !strings.Contains(string(body), `"encrypted_content":"enc-opaque"`) {
		t.Fatalf("encrypted bytes without the presence flag must reach the wire, got %s", body)
	}
}

// Claim: a standalone ItemKindReasoning part in the Responses dialect
// carrying canonical exact fields alongside the opaque envelope encodes
// only the exact fields; the envelope never leaks as a wire opaque field
// (top-level or nested).
// Source: 	dropsDualCarriedResponsesOpaque is the shared drop rule; the
// embedded split and the state machine enforce it, and EncodeItem must
// enforce it for standalone reasoning items too (#2886).
// Mutant: copy r.Opaque unconditionally in EncodeItem -> wire carries the
// raw Responses envelope under "opaque" (and nested reasoning.opaque),
// breaking turn-2 replay -> FAIL.
func TestEncodeRequest_StandaloneResponsesDialectOpaqueDropped2886(t *testing.T) {
	t.Parallel()
	canon := jsoncodec.RawMessage(`{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"plan"}],"encrypted_content":"enc-opaque","status":"completed"}`)
	call := aipapi.Call{Items: []aipapi.Item{{
		Kind: aipapi.ItemKindReasoning, ID: "rs_1", Status: aipapi.ItemStatusCompleted,
		Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
			ID:                      "rs_1",
			Dialect:                 aipapi.ReasoningDialectOpenAIResponsesItemV1,
			Status:                  aipapi.ItemStatusCompleted,
			Summary:                 jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
			SummaryPresent:          true,
			EncryptedContent:        jsoncodec.RawMessage(`"enc-opaque"`),
			EncryptedContentPresent: true,
			Opaque:                  canon,
		}},
	}}}
	body, err := EncodeRequest(call)
	if err != nil {
		t.Fatalf("EncodeRequest: %v", err)
	}
	if strings.Contains(string(body), `"opaque"`) {
		t.Fatalf("dual-carried envelope must not leak onto the wire, got %s", body)
	}
	if !strings.Contains(string(body), `"encrypted_content":"enc-opaque"`) || !strings.Contains(string(body), `"text":"plan"`) {
		t.Fatalf("exact fields must survive the drop, got %s", body)
	}
}

// Claim: expanding an embedded dual-carried Responses reasoning part
// relabels its dialect to openresponses.reasoning.v1 when the envelope is
// dropped, matching the state machine's trajectory relabel: the expanded
// part carries exact fields without the Responses envelope, and a part
// claiming the Responses dialect without an opaque envelope fails the
// Responses replay path (reasoningPartToInputItem requires Opaque).
// Source: #2886 batch review cross-check; dropsDualCarriedResponsesOpaque
// is the shared drop rule, so both expansion paths must agree on the
// resulting representation.
// Mutant: keep the Responses dialect after dropping the envelope ->
// exported ExpandMessageReasoningParts returns a part that validates but
// cannot replay to a Responses backend -> FAIL.
func TestExpandMessageReasoningParts_DroppedEnvelopeRelabelsDialect2886(t *testing.T) {
	t.Parallel()
	canon := jsoncodec.RawMessage(`{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"plan"}],"encrypted_content":"enc-opaque","status":"completed"}`)
	item := aipapi.Item{
		Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
		Content: []aipapi.ContentPart{
			{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
				ID:                      "rs_1",
				Dialect:                 aipapi.ReasoningDialectOpenAIResponsesItemV1,
				Status:                  aipapi.ItemStatusCompleted,
				Text:                    "plan",
				Summary:                 jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
				SummaryPresent:          true,
				EncryptedContent:        jsoncodec.RawMessage(`"enc-opaque"`),
				EncryptedContentPresent: true,
				Opaque:                  canon,
			}},
			{Kind: aipapi.ContentPartText, Text: "answer"},
		},
	}
	expanded, err := ExpandMessageReasoningParts(item)
	if err != nil {
		t.Fatalf("ExpandMessageReasoningParts: %v", err)
	}
	for _, exp := range expanded {
		if exp.Kind != aipapi.ItemKindReasoning {
			continue
		}
		if exp.ID != "rs_1" || exp.Reasoning == nil || exp.Reasoning.Reasoning == nil {
			t.Fatalf("expanded reasoning item must keep identity, got %+v", exp)
		}
		rp := exp.Reasoning.Reasoning
		if len(rp.Opaque) != 0 {
			t.Fatalf("dual-carried envelope must be dropped from expanded part, got %s", rp.Opaque)
		}
		if rp.Dialect != aipapi.ReasoningDialectOpenResponsesItemV1 {
			t.Fatalf("expanded dialect after envelope drop = %q, want %q", rp.Dialect, aipapi.ReasoningDialectOpenResponsesItemV1)
		}
		if !rp.SummaryPresent || !strings.Contains(string(rp.Summary), "plan") || !strings.Contains(string(rp.EncryptedContent), "enc-opaque") {
			t.Fatalf("exact fields must survive expansion, got %+v", rp)
		}
		return
	}
	t.Fatal("expansion must produce a standalone reasoning item")
}

// Claim: response.output_item.added for a reasoning item always carries
// in_progress status, matching the message and tool-call handlers; a
// terminal upstream status is applied by the payload that follows and
// preserved at close, never announced before the item body streams.
// Source: startMessageItem and tool-call opening hardcode InProgress;
// handleReasoning's later status application already carries the
// EventReasoningPart status (#2886 terminal-status preservation).
// Mutant: open the reasoning item with ev.Reasoning.Status -> added
// carries "completed" for an empty item -> FAIL.
func TestStateMachine_ReasoningAddedStatusInProgress2886(t *testing.T) {
	t.Parallel()
	sm := NewStateMachine(EnvelopeMetadata{ResponseID: "resp_added_2886", CreatedAt: time.Unix(1715620000, 0), Model: "muse-ember-1.1"}, aipapi.GenerationOptions{})
	part := &aipapi.ReasoningPart{
		ID: "rs_9", Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, Status: aipapi.ItemStatusCompleted,
		Summary: jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`), SummaryPresent: true,
		Opaque: jsoncodec.RawMessage(`{"id":"rs_9","type":"reasoning","summary":[{"type":"summary_text","text":"plan"}],"status":"completed"}`),
	}
	var events []StreamEvent
	for _, ev := range []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventReasoningPart, Reasoning: part},
		{Kind: aipapi.EventResponseFinished},
	} {
		got, err := sm.ProcessCanonicalEvent(ev)
		if err != nil {
			t.Fatalf("ProcessCanonicalEvent: %v", err)
		}
		events = append(events, got...)
	}
	sawAdded, sawDoneCompleted := false, false
	for _, e := range events {
		if e.Item == nil || e.Item.Type != "reasoning" {
			continue
		}
		switch e.Type {
		case "response.output_item.added":
			sawAdded = true
			if e.Item.Status != string(aipapi.ItemStatusInProgress) {
				t.Fatalf("reasoning added status = %q, want in_progress", e.Item.Status)
			}
		case "response.output_item.done":
			if e.Item.Status == string(aipapi.ItemStatusCompleted) {
				sawDoneCompleted = true
			}
		}
	}
	if !sawAdded || !sawDoneCompleted {
		t.Fatalf("expected in_progress added and completed done, added=%v doneCompleted=%v", sawAdded, sawDoneCompleted)
	}
}

// Claim: when closeActiveItem completes a reasoning item it opened, the
// ReasoningPart.Status carrier completes with the item status; the
// trajectory never holds Item.Status=completed with
// Part.Status=in_progress, because the part carrier is authoritative for
// downstream bridging/projection (#2886).
// Source: ReasoningPart.Status is populated by every producer and wins
// over the item-status hint in the bridge; delta-origin items open with
// in_progress on both carriers.
// Mutant: complete only Item.Status in closeActiveItem -> trajectory
// part still reports in_progress after ResponseFinished -> FAIL.
func TestStateMachine_ReasoningPartStatusSyncsOnClose2886(t *testing.T) {
	t.Parallel()
	sm := NewStateMachine(EnvelopeMetadata{ResponseID: "resp_close_2886", CreatedAt: time.Unix(1715620000, 0), Model: "muse-ember-1.1"}, aipapi.GenerationOptions{})
	for _, ev := range []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventReasoningDelta, Delta: "plan"},
		{Kind: aipapi.EventResponseFinished},
	} {
		if _, err := sm.ProcessCanonicalEvent(ev); err != nil {
			t.Fatalf("ProcessCanonicalEvent: %v", err)
		}
	}
	found := false
	for _, item := range sm.Trajectory() {
		if item.Kind != aipapi.ItemKindReasoning || item.Reasoning == nil || item.Reasoning.Reasoning == nil {
			continue
		}
		found = true
		if item.Status != aipapi.ItemStatusCompleted {
			t.Fatalf("trajectory item status = %q, want completed", item.Status)
		}
		if item.Reasoning.Reasoning.Status != aipapi.ItemStatusCompleted {
			t.Fatalf("trajectory part status = %q, want completed (must sync with item status on close)", item.Reasoning.Reasoning.Status)
		}
	}
	if !found {
		t.Fatal("trajectory must contain a reasoning item")
	}
}

// Claim: when the state machine drops a dual-carried Responses envelope,
// the trajectory part's dialect becomes openresponses.reasoning.v1 — the
// exact-field representation DecodeItem produces — so trajectory parts
// carry the same dialect the wire fields claim and bridge cleanly on
// replay instead of claiming the Responses dialect without its required
// envelope.
// Source: dropsDualCarriedResponsesOpaque shares the encoder rule; the
// Responses replay path (reasoningPartToInputItem) requires Opaque for
// the Responses dialect (#2886).
// Mutant: keep ev.Reasoning.Dialect while clearing Opaque -> trajectory
// holds openai.responses.reasoning_item.v1 with no envelope -> FAIL.
func TestStateMachine_TrajectoryDialectAfterDualCarriedDrop2886(t *testing.T) {
	t.Parallel()
	sm := NewStateMachine(EnvelopeMetadata{ResponseID: "resp_traj_2886", CreatedAt: time.Unix(1715620000, 0), Model: "muse-ember-1.1"}, aipapi.GenerationOptions{})
	part := &aipapi.ReasoningPart{
		ID: "rs_9", Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, Status: aipapi.ItemStatusCompleted,
		Summary: jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`), SummaryPresent: true,
		EncryptedContent: jsoncodec.RawMessage(`"enc-opaque"`), EncryptedContentPresent: true,
		Opaque: jsoncodec.RawMessage(`{"id":"rs_9","type":"reasoning","summary":[{"type":"summary_text","text":"plan"}],"encrypted_content":"enc-opaque","status":"completed"}`),
	}
	for _, ev := range []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventReasoningPart, Reasoning: part},
		{Kind: aipapi.EventResponseFinished},
	} {
		if _, err := sm.ProcessCanonicalEvent(ev); err != nil {
			t.Fatalf("ProcessCanonicalEvent: %v", err)
		}
	}
	found := false
	for _, item := range sm.Trajectory() {
		if item.Kind != aipapi.ItemKindReasoning || item.Reasoning == nil || item.Reasoning.Reasoning == nil {
			continue
		}
		found = true
		rp := item.Reasoning.Reasoning
		if len(rp.Opaque) != 0 {
			t.Fatalf("dual-carried envelope must be dropped from trajectory, got %s", rp.Opaque)
		}
		if rp.Dialect != aipapi.ReasoningDialectOpenResponsesItemV1 {
			t.Fatalf("trajectory dialect after envelope drop = %q, want %q", rp.Dialect, aipapi.ReasoningDialectOpenResponsesItemV1)
		}
		if !rp.SummaryPresent || !strings.Contains(string(rp.Summary), "plan") {
			t.Fatalf("exact fields must survive in trajectory, got %+v", rp)
		}
	}
	if !found {
		t.Fatal("trajectory must contain a reasoning item")
	}
	// The completed wire item must carry the exact fields top-level.
	res, _, err := sm.AccumulateResource()
	if err != nil {
		t.Fatalf("AccumulateResource: %v", err)
	}
	raw, err := json.Marshal(res.Output)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"opaque"`) {
		t.Fatalf("resource output must not leak the envelope, got %s", raw)
	}
}
