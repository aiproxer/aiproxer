package openresponses

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// Claim: an embedded reasoning part carrying its identity encodes
// to the OpenResponses wire as a standalone reasoning item under
// that identity, preserving summary and encrypted_content.
// Source: #2886 embedded-parts follow-up.
// Mutant: split embedded parts without the part ID -> reasoning item
// loses its ID -> FAIL.
func TestEncodeRequest_EmbeddedReasoningPartIDPreserved(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		Items: []aipapi.Item{
			{
				Kind: aipapi.ItemKindMessage, ID: "msg-0", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
				Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}},
			},
			{
				Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
				Content: []aipapi.ContentPart{
					{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
						ID:                      "rs_3",
						Dialect:                 aipapi.ReasoningDialectOpenResponsesItemV1,
						Summary:                 jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
						SummaryPresent:          true,
						EncryptedContent:        jsoncodec.RawMessage(`"enc-opaque"`),
						EncryptedContentPresent: true,
					}},
					{Kind: aipapi.ContentPartText, Text: "answer"},
				},
			},
		},
	}
	encoded, err := EncodeRequest(call)
	if err != nil {
		t.Fatalf("EncodeRequest: %v", err)
	}
	var body struct {
		Input []map[string]any `json:"input"`
	}
	if err := json.Unmarshal(encoded, &body); err != nil {
		t.Fatalf("unmarshal encoded: %v (%s)", err, encoded)
	}
	for _, item := range body.Input {
		if item["type"] != "reasoning" {
			continue
		}
		if item["id"] != "rs_3" || item["encrypted_content"] != "enc-opaque" {
			t.Fatalf("embedded reasoning must encode under part ID rs_3 with encrypted_content, got %v", item)
		}
		return
	}
	t.Fatalf("encoded request must carry a standalone reasoning item, got %s", encoded)
}

func assertTopLevelExact2886(t *testing.T, raw []byte) {
	t.Helper()
	var items []map[string]any
	if bytes.HasPrefix(raw, []byte("[")) {
		if err := json.Unmarshal(raw, &items); err != nil {
			t.Fatalf("unmarshal output: %v", err)
		}
	} else {
		var single map[string]any
		if err := json.Unmarshal(raw, &single); err != nil {
			t.Fatalf("unmarshal item: %v", err)
		}
		items = []map[string]any{single}
	}
	for _, item := range items {
		if item["type"] != "reasoning" {
			continue
		}
		if item["encrypted_content"] != "enc-opaque" {
			t.Fatalf("reasoning item must carry top-level encrypted_content, got %s", raw)
		}
		summary, _ := item["summary"].([]any)
		if len(summary) != 1 {
			t.Fatalf("reasoning item must carry top-level summary, got %s", raw)
		}
		first, _ := summary[0].(map[string]any)
		if first["text"] != "plan" {
			t.Fatalf("reasoning summary must carry text, got %s", raw)
		}
		return
	}
	t.Fatalf("no reasoning item in %s", raw)
}

// Claim: an exact Responses reasoning part (canonical ID, summary,
// and encrypted_content carriers populated at decode/stream assembly,
// opaque envelope riding along) emitted by a Responses backend
// surfaces on the OpenResponses wire as a reasoning item with
// top-level summary and encrypted_content.
// Source: #2886 cross-dialect follow-up (Responses backend ->
// openresponses frontend).
// Mutant: ignore the canonical carriers and copy the opaque envelope
// verbatim -> done item lacks top-level encrypted_content -> FAIL.
func TestStateMachine_ResponsesDialectReasoningPartEmitsExactFields(t *testing.T) {
	t.Parallel()
	sm := NewStateMachine(EnvelopeMetadata{ResponseID: "resp_bridge_2886", CreatedAt: time.Unix(1715620000, 0), Model: "muse-ember-1.1"}, aipapi.GenerationOptions{})
	part := &aipapi.ReasoningPart{
		ID:                      "rs_9",
		Dialect:                 aipapi.ReasoningDialectOpenAIResponsesItemV1,
		Summary:                 jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
		SummaryPresent:          true,
		EncryptedContent:        jsoncodec.RawMessage(`"enc-opaque"`),
		EncryptedContentPresent: true,
		Opaque:                  jsoncodec.RawMessage(`{"id":"rs_9","type":"reasoning","summary":[{"type":"summary_text","text":"plan"}],"encrypted_content":"enc-opaque","status":"completed"}`),
	}
	var events []StreamEvent
	for _, ev := range []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventReasoningPart, Reasoning: part},
		{Kind: aipapi.EventTextDelta, Delta: "answer"},
		{Kind: aipapi.EventResponseFinished},
	} {
		evs, err := sm.ProcessCanonicalEvent(ev)
		if err != nil {
			t.Fatalf("%s: %v", ev.Kind, err)
		}
		events = append(events, evs...)
	}
	res, _, err := sm.AccumulateResource()
	if err != nil {
		t.Fatalf("AccumulateResource: %v", err)
	}
	raw, err := json.Marshal(res.Output)
	if err != nil {
		t.Fatal(err)
	}
	assertTopLevelExact2886(t, raw)
	foundDone := false
	for _, e := range events {
		if e.Type == "response.output_item.done" && e.Item != nil && e.Item.Type == "reasoning" {
			doneRaw, err := json.Marshal(e.Item)
			if err != nil {
				t.Fatal(err)
			}
			assertTopLevelExact2886(t, doneRaw)
			foundDone = true
		}
	}
	if !foundDone {
		t.Fatalf("expected a streamed reasoning output_item.done event, got %v", events)
	}
}
