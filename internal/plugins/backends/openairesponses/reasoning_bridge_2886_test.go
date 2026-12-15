package openairesponses_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/openairesponses"
	proto "github.com/aiproxer/aiproxer/internal/plugins/protocols/openresponses"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// Claim: history decoded by the OpenResponses frontend — a standalone
// reasoning item carrying summary/encrypted_content as exact fields
// under the openresponses dialect — reaches a Responses backend as an
// exact reasoning input item preserving id, summary, and
// encrypted_content.
// Source: #2886 cross-dialect follow-up (openresponses frontend ->
// custom-openai-responses-compatible backend).
// Mutant: project without bridging the dialect -> projection rejects
// the unknown dialect or the item is dropped -> FAIL.
// Claim: an openresponses-dialect reasoning part embedded in an
// assistant message, carrying its item identity on the part, bridges
// to a Responses reasoning input item under that same identity.
// (The pre-wire-clean-break legacy-authority variant of this case was
// retired when the public Call.Messages authority was deleted; embedded
// parts now only arrive in item-authority calls.)
// Source: #2886 embedded-parts follow-up. Embedded parts have no
// surrounding item ID; the part ID is the identity. No ID is
// fabricated: parts without one keep failing closed (existing
// fail-closed test).
// Mutant: bridge only standalone items -> embedded parts reject with
// unsupported dialect -> FAIL.
func TestParamsForCall_EmbeddedOpenResponsesReasoningBridges(t *testing.T) {
	t.Parallel()
	newPart := func() *aipapi.ReasoningPart {
		return &aipapi.ReasoningPart{
			ID:                      "rs_2",
			Dialect:                 aipapi.ReasoningDialectOpenResponsesItemV1,
			Summary:                 jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
			SummaryPresent:          true,
			EncryptedContent:        jsoncodec.RawMessage(`"enc-opaque"`),
			EncryptedContentPresent: true,
		}
	}
	cases := map[string]aipapi.Call{
		"item authority": {
			ID: "bridge-embedded-item",
			Items: []aipapi.Item{
				{
					Kind: aipapi.ItemKindMessage, ID: "msg-0", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
					Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}},
				},
				{
					Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
					Content: []aipapi.ContentPart{
						{Kind: aipapi.ContentPartReasoning, Reasoning: newPart()},
						{Kind: aipapi.ContentPartText, Text: "answer"},
					},
				},
			},
		},
	}
	for name, call := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "muse-ember-1.1"}}
			p, err := backend.ParamsForCall(&call, cand)
			if err != nil {
				t.Fatalf("ParamsForCall must bridge embedded reasoning: %v", err)
			}
			raw, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			s := string(raw)
			if !strings.Contains(s, `"type":"reasoning"`) || !strings.Contains(s, `"id":"rs_2"`) || !strings.Contains(s, `"encrypted_content":"enc-opaque"`) {
				t.Fatalf("params must carry embedded reasoning under rs_2, got %s", s)
			}
		})
	}
}

// Claim: an openresponses-dialect reasoning item carrying only Text
// (no Summary) bridges to a Responses reasoning input item with the
// text surfaced as a summary_text entry.
// Source: #2886 cross-dialect bridge; text-only reasoning is the shape
// streamed reasoning deltas accumulate into.
// Mutant: malformed summary JSON assembly in the text branch ->
// ParamsForCall fails "invalid reasoning item" -> FAIL.
func TestParamsForCall_OpenResponsesTextOnlyReasoningBridges2886(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		ID: "bridge-text-only-2886",
		Items: []aipapi.Item{
			{
				Kind: aipapi.ItemKindReasoning, ID: "rs_text", Status: aipapi.ItemStatusCompleted,
				Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
					Dialect: aipapi.ReasoningDialectOpenResponsesItemV1,
					Text:    "plan",
				}},
			},
			{
				Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
				Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "answer"}},
			},
		},
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "muse-ember-1.1"}}
	p, err := backend.ParamsForCall(&call, cand)
	if err != nil {
		t.Fatalf("text-only openresponses reasoning must bridge: %v", err)
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if !strings.Contains(s, `"id":"rs_text"`) || !strings.Contains(s, `"text":"plan"`) {
		t.Fatalf("bridged reasoning must carry id and summary text, got %s", s)
	}
}

// Claim: Responses reasoning streamed through the OpenResponses
// state machine (dual-carried canonical fields + opaque envelope)
// emits no opaque delta and no nested opaque payload on the wire,
// keeps the upstream item identity, and the emitted output replays
// through DecodeRequest into ParamsForCall on the next turn.
// Source: #2886 cross-dialect bridge round-trip (Responses backend ->
// openresponses frontend -> Responses backend).
// Mutant: copy the envelope into egress parts -> wire carries
// "opaque" under a minted rs_0 id -> replay fails id mismatch -> FAIL.
func TestStateMachineResponsesReasoningRoundTrips2886(t *testing.T) {
	t.Parallel()
	sm := proto.NewStateMachine(proto.EnvelopeMetadata{ResponseID: "resp_roundtrip_2886", CreatedAt: time.Unix(1715620000, 0), Model: "muse-ember-1.1"}, aipapi.GenerationOptions{})
	part := &aipapi.ReasoningPart{
		ID:                      "rs_68a1b2c3",
		Dialect:                 aipapi.ReasoningDialectOpenAIResponsesItemV1,
		Summary:                 jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
		SummaryPresent:          true,
		EncryptedContent:        jsoncodec.RawMessage(`"enc-opaque"`),
		EncryptedContentPresent: true,
		Opaque:                  jsoncodec.RawMessage(`{"id":"rs_68a1b2c3","type":"reasoning","summary":[{"type":"summary_text","text":"plan"}],"encrypted_content":"enc-opaque","status":"completed"}`),
	}
	var events []proto.StreamEvent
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
	for _, e := range events {
		if e.Type == "response.reasoning.opaque.delta" {
			t.Fatalf("dual-carried envelope must not emit opaque delta")
		}
	}
	res, _, err := sm.AccumulateResource()
	if err != nil {
		t.Fatalf("AccumulateResource: %v", err)
	}
	output, err := json.Marshal(res.Output)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(output), `"opaque"`) {
		t.Fatalf("wire output must not leak the raw envelope as opaque, got %s", output)
	}
	if !strings.Contains(string(output), `"id":"rs_68a1b2c3"`) {
		t.Fatalf("wire output must keep upstream reasoning identity, got %s", output)
	}
	body := []byte(`{"model":"muse-ember-1.1","input":` + string(output) + `}`)
	_, call, err := proto.DecodeRequest(body)
	if err != nil {
		t.Fatalf("DecodeRequest replay: %v", err)
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "muse-ember-1.1"}}
	p, err := backend.ParamsForCall(&call, cand)
	if err != nil {
		t.Fatalf("turn-2 replay must bridge: %v", err)
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"id":"rs_68a1b2c3"`) || !strings.Contains(string(raw), `"encrypted_content":"enc-opaque"`) {
		t.Fatalf("turn-2 params must carry reasoning identity and encrypted_content, got %s", raw)
	}
}

func TestParamsForCall_OpenResponsesDialectReasoningBridges(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		ID: "bridge-2886",
		Items: []aipapi.Item{
			{
				Kind: aipapi.ItemKindMessage, ID: "msg-0", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
				Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}},
			},
			{
				Kind: aipapi.ItemKindReasoning, ID: "rs_1", Status: aipapi.ItemStatusCompleted,
				Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
					Dialect:                 aipapi.ReasoningDialectOpenResponsesItemV1,
					Summary:                 jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
					SummaryPresent:          true,
					EncryptedContent:        jsoncodec.RawMessage(`"enc-opaque"`),
					EncryptedContentPresent: true,
				}},
			},
			{
				Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
				Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "answer"}},
			},
		},
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "muse-ember-1.1"}}
	p, err := backend.ParamsForCall(&call, cand)
	if err != nil {
		t.Fatalf("ParamsForCall must bridge openresponses-dialect reasoning: %v", err)
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if !strings.Contains(s, `"type":"reasoning"`) || !strings.Contains(s, `"id":"rs_1"`) ||
		!strings.Contains(s, `"encrypted_content":"enc-opaque"`) || !strings.Contains(s, `"text":"plan"`) {
		t.Fatalf("params must carry bridged reasoning item with id/summary/encrypted_content, got %s", s)
	}
}
