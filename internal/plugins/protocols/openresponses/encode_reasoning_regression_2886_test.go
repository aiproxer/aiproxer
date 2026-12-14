package openresponses

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/plugins/openrouterwire"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// Claim (F2): splitting a message whose first content part is reasoning
// must not erase the message item's ID; the following message segment
// retains "msg-1" and the reasoning item carries its own "rs_1".
// Source: encode.go ExpandMessageReasoningParts doc (order-preserving
// split; omitted segments only) and Vision fidelity priority.
// Mutant: mark first=false when emitting the reasoning item -> the
// assistant message loses its ID -> FAIL.
func TestEncodeRequest_LeadingReasoningPartPreservesMessageID2886(t *testing.T) {
	t.Parallel()
	canon := jsoncodec.RawMessage(`{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"plan"}],"encrypted_content":"enc-opaque","status":"completed"}`)
	call := aipapi.Call{
		Items: []aipapi.Item{
			{
				Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
				Content: []aipapi.ContentPart{
					{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
						ID:                      "rs_1",
						Dialect:                 aipapi.ReasoningDialectOpenAIResponsesItemV1,
						Text:                    "plan",
						Summary:                 jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
						SummaryPresent:          true,
						EncryptedContent:        jsoncodec.RawMessage(`"enc-opaque"`),
						EncryptedContentPresent: true,
						Opaque:                  canon,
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
	items := reasoningInputItems2886(t, encoded)
	if len(items) != 2 {
		t.Fatalf("want 2 input items (reasoning, message), got %d: %s", len(items), encoded)
	}
	if items[0]["id"] != "rs_1" || items[0]["type"] != "reasoning" {
		t.Fatalf("first item must be reasoning rs_1, got %v", items[0])
	}
	if items[1]["id"] != "msg-1" || items[1]["type"] != "message" {
		t.Fatalf("assistant message must retain id msg-1 after leading reasoning split, got %v (body %s)", items[1], encoded)
	}
}

// Claim (F1a): a message-embedded reasoning part in a non-Responses
// dialect (anthropic redacted thinking, whose Opaque is
// {"type":"redacted_thinking","data":...}) must not be parsed as an
// OpenAI Responses envelope; it encodes through the canonical opaque
// path without error and preserves its payload.
// Source: anthropic frontend producer (Dialect AnthropicRedactedThinkingV1
// + JSON Opaque) and EncodeItem's opaque handling for standalone parts.
// Mutant: parse every Opaque with ParseIncompleteFields -> unknown
// field "data" -> encode error -> FAIL.
func TestEncodeRequest_NonResponsesDialectOpaqueNotParsedAsEnvelope2886(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		Items: []aipapi.Item{
			{
				Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
				Content: []aipapi.ContentPart{
					{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
						Dialect: aipapi.ReasoningDialectAnthropicRedactedThinkingV1,
						Opaque:  jsoncodec.RawMessage(`{"type":"redacted_thinking","data":"abc123"}`),
					}},
					{Kind: aipapi.ContentPartText, Text: "answer"},
				},
			},
		},
	}
	encoded, err := EncodeRequest(call)
	if err != nil {
		t.Fatalf("EncodeRequest must not parse anthropic opaque as a Responses envelope: %v", err)
	}
	if !strings.Contains(string(encoded), `"redacted_thinking"`) || !strings.Contains(string(encoded), `"abc123"`) {
		t.Fatalf("encoded request must preserve anthropic redacted opaque payload, got %s", encoded)
	}
}

// Claim (F1b): a Responses-dialect part carrying only canonical Text
// and ID (no exact fields) alongside an id-only opaque envelope must
// encode its canonical Text and ID; the codec never parses the envelope.
// Malformed envelopes (numeric id, null status) are rejected at decode
// time by CanonizeReasoningItemOpaque (pinned in openairesponsesitem
// tests), before any canonical part exists.
// Source: ReasoningPart contract (Text is a legacy carrier that must
// survive when no exact Responses fields are present).
// Mutant: read identity/Text from the envelope instead of the canonical
// carriers -> "thought" lost or id-less reasoning item -> FAIL.
func TestEncodeRequest_EnvelopeWithoutExactFieldsPreservesText2886(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		Items: []aipapi.Item{
			{
				Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
				Content: []aipapi.ContentPart{
					{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
						ID:      "rs_1",
						Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, Text: "thought",
						Opaque: jsoncodec.RawMessage(`{"id":"rs_1"}`),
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
	if !strings.Contains(string(encoded), `"thought"`) {
		t.Fatalf("canonical reasoning text must survive an id-only envelope, got %s", encoded)
	}

	bad := call
	bad.Items = []aipapi.Item{
		{
			Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
			Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
					Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, Text: "plan",
					Opaque: jsoncodec.RawMessage(`{"id":123,"summary":[{"type":"summary_text","text":"plan"}]}`),
				}},
				{Kind: aipapi.ContentPartText, Text: "answer"},
			},
		},
	}
	encodedBad, err := EncodeRequest(bad)
	if err != nil {
		t.Fatalf("codec must encode canonical carriers without parsing the envelope: %v", err)
	}
	if !strings.Contains(string(encodedBad), `"plan"`) || strings.Contains(string(encodedBad), `"opaque"`) {
		t.Fatalf("canonical text must survive and the raw envelope must not leak, got %s", encodedBad)
	}
}

// Claim (F4): a reasoning part whose canonical exact fields and ID are
// already populated (SummaryPresent, ID) and whose Responses envelope
// carries only an id must not retain the envelope as an "opaque" wire
// field: its fields have already been extracted at decode, so the
// envelope itself is not carried further.
// Source: reasoningContentPartItem doc ("The envelope itself is not carried
// further once its fields are extracted") and the ReasoningPart contract
// (canonical exact fields populated at decode).
// Mutant: gate opaque retention on a local extracted flag that only tracks
// envelope summary/content/encrypted_content -> pre-populated canonical
// exact fields leave extracted=false and the id-only envelope leaks as
// "opaque" -> FAIL.
func TestEncodeRequest_CanonicalExactFieldsWithIdOnlyEnvelopeDropsOpaque2886(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		Items: []aipapi.Item{
			{
				Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
				Content: []aipapi.ContentPart{
					{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
						ID:             "rs_1",
						Dialect:        aipapi.ReasoningDialectOpenAIResponsesItemV1,
						Summary:        jsoncodec.RawMessage(`[]`),
						SummaryPresent: true,
						Opaque:         jsoncodec.RawMessage(`{"id":"rs_1"}`),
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
	items := reasoningInputItems2886(t, encoded)
	if len(items) == 0 || items[0]["type"] != "reasoning" {
		t.Fatalf("first item must be the reasoning item, got %s", encoded)
	}
	if items[0]["id"] != "rs_1" {
		t.Fatalf("reasoning item must carry envelope id rs_1, got %v", items[0])
	}
	if _, leaked := items[0]["opaque"]; leaked {
		t.Fatalf("id-only envelope must not leak as opaque when canonical exact fields are populated, got %v", items[0])
	}
	if strings.Contains(string(encoded), `"opaque"`) {
		t.Fatalf("encoded request must not carry the extracted envelope as opaque, got %s", encoded)
	}
}

// Claim (F5): the codec never parses the opaque envelope, so a
// null-status envelope riding alongside canonical carriers cannot
// poison the wire item: identity and status come from the canonical
// part (ID carrier, completed status). Malformed envelopes are
// rejected at decode time by CanonizeReasoningItemOpaque (null status
// and numeric id pinned in openairesponsesitem tests), before any
// canonical part exists.
// Source: canonical-carrier producer contract (decode-time canonization).
// Mutant: parse status out of the envelope -> null status leaks onto
// the wire or the encode fails on a valid canonical part -> FAIL.
func TestEncodeRequest_NullEnvelopeStatusIgnoredInFavorOfCanonical2886(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		Items: []aipapi.Item{
			{
				Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
				Content: []aipapi.ContentPart{
					{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
						ID:                      "rs_1",
						Dialect:                 aipapi.ReasoningDialectOpenAIResponsesItemV1,
						Text:                    "plan",
						Summary:                 jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
						SummaryPresent:          true,
						EncryptedContent:        jsoncodec.RawMessage(`"enc-opaque"`),
						EncryptedContentPresent: true,
						Opaque:                  jsoncodec.RawMessage(`{"id":"rs_1","status":null,"summary":[{"type":"summary_text","text":"plan"}]}`),
					}},
					{Kind: aipapi.ContentPartText, Text: "answer"},
				},
			},
		},
	}
	encoded, err := EncodeRequest(call)
	if err != nil {
		t.Fatalf("codec must encode canonical carriers without parsing the envelope: %v", err)
	}
	if !strings.Contains(string(encoded), `"rs_1"`) || strings.Contains(string(encoded), `"status":null`) || strings.Contains(string(encoded), `"opaque"`) {
		t.Fatalf("canonical identity must encode and the raw envelope must not leak, got %s", encoded)
	}
}

// Claim (F6): internal extension carriers from every carrier namespace
// (openrouter.* provider/reasoning/user/upstream flavor, the reserved
// aip. namespace, nvidia.extra_body.*, and frontend wire-metadata keys
// such as the model hints) never leak as literal wire keys through
// EncodeRequest or EncodeOutboundRequest(IncludeExtensions:true), while
// literal passthrough extension keys still merge.
// Source: aipapi.IsInternalExtensionKey — the single internal-key
// classifier owned by pkg/aipapi; carriers are consumed by backend
// adapters, never literal fields of another protocol's wire format
// (same leak class F3 fixed for ExtInclude).
// Mutant: suppress only the openrouter. prefix in the merge loops ->
// aip./extra-body/model-hint carriers leak verbatim -> FAIL.
func TestEncode_InternalOpenrouterCarriersDoNotLeak2886(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		Items: []aipapi.Item{{
			Kind:    aipapi.ItemKindMessage,
			Role:    aipapi.RoleUser,
			Status:  aipapi.ItemStatusCompleted,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}},
		}},
		Extensions: map[string]jsoncodec.RawMessage{
			openrouterwire.ExtProvider:                jsoncodec.RawMessage(`{"order":["x"]}`),
			openrouterwire.ExtReasoning:               jsoncodec.RawMessage(`{"effort":"high"}`),
			openrouterwire.ExtUser:                    jsoncodec.RawMessage(`"u1"`),
			openrouterwire.ExtUpstreamFlavor:          jsoncodec.RawMessage(`"responses"`),
			"aip.openairesponses.store":               jsoncodec.RawMessage(`false`),
			"aip.wire.responses_metadata":             jsoncodec.RawMessage(`{"k":"v"}`),
			openrouterwire.ExtraBodyExtPrefix + "foo": jsoncodec.RawMessage(`{"x":1}`),
			"openairesponses.model":                   jsoncodec.RawMessage(`"muse-ember-1.1"`),
			"openailegacy.stream_options":             jsoncodec.RawMessage(`{}`),
			"valid_ext":                               jsoncodec.RawMessage(`{"a":1}`),
		},
	}
	carriers := []string{
		openrouterwire.ExtProvider,
		openrouterwire.ExtReasoning,
		openrouterwire.ExtUser,
		openrouterwire.ExtUpstreamFlavor,
		"aip.openairesponses.store",
		"aip.wire.responses_metadata",
		openrouterwire.ExtraBodyExtPrefix + "foo",
		"openairesponses.model",
		"openailegacy.stream_options",
	}
	assertNoLeak := func(name string, body []byte) {
		t.Helper()
		var top map[string]jsoncodec.RawMessage
		if err := json.Unmarshal(body, &top); err != nil {
			t.Fatalf("%s: unmarshal body: %v (%s)", name, err, body)
		}
		for _, k := range carriers {
			if _, leaked := top[k]; leaked {
				t.Fatalf("%s: internal carrier %q leaked into wire body: %s", name, k, body)
			}
		}
		if _, ok := top["valid_ext"]; !ok {
			t.Fatalf("%s: literal passthrough extension must still merge, got %s", name, body)
		}
	}

	encoded, err := EncodeRequest(call)
	if err != nil {
		t.Fatalf("EncodeRequest: %v", err)
	}
	assertNoLeak("EncodeRequest", encoded)

	out, err := EncodeOutboundRequest(call, OutboundEncodeOptions{Model: "muse-ember-1.1", IncludeExtensions: true})
	if err != nil {
		t.Fatalf("EncodeOutboundRequest: %v", err)
	}
	assertNoLeak("EncodeOutboundRequest", out)
}

// Claim (F3): the captured client include list is emitted exactly
// once as the wire "include" field (trimmed, deduplicated) and the
// internal "openrouter.include" extension key never leaks into the
// top-level wire body, via EncodeRequest and via
// EncodeOutboundRequest with IncludeExtensions both true and false.
// Source: openrouterwire.ExtInclude is an internal capture carrier
// (CaptureBodyFields), consumed as WireResponseParam.Include.
// Mutant: merge all Extensions verbatim after setting param.Include
// and skip deduplication -> leaked key and duplicate entries -> FAIL.
func TestEncodeInclude_EmittedOnceWithoutExtensionKeyLeak2886(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		Items: []aipapi.Item{
			{
				Kind: aipapi.ItemKindMessage, ID: "msg-0", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
				Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}},
			},
		},
		Extensions: map[string]jsoncodec.RawMessage{
			openrouterwire.ExtInclude: jsoncodec.RawMessage(`["reasoning.encrypted_content"," reasoning.encrypted_content ","file_search_call.results"]`),
		},
	}
	wantInclude := []string{"reasoning.encrypted_content", "file_search_call.results"}

	assertBody := func(name string, body []byte) {
		t.Helper()
		var top map[string]jsoncodec.RawMessage
		if err := json.Unmarshal(body, &top); err != nil {
			t.Fatalf("%s: unmarshal body: %v (%s)", name, err, body)
		}
		if _, leaked := top[openrouterwire.ExtInclude]; leaked {
			t.Fatalf("%s: internal extension key %q leaked into wire body: %s", name, openrouterwire.ExtInclude, body)
		}
		var got []string
		if err := json.Unmarshal(top["include"], &got); err != nil {
			t.Fatalf("%s: include must be a string array: %v (%s)", name, err, body)
		}
		if !reflect.DeepEqual(got, wantInclude) {
			t.Fatalf("%s: include = %v, want trimmed+deduplicated %v (body %s)", name, got, wantInclude, body)
		}
	}

	encoded, err := EncodeRequest(call)
	if err != nil {
		t.Fatalf("EncodeRequest: %v", err)
	}
	assertBody("EncodeRequest", encoded)

	for _, includeExt := range []bool{true, false} {
		body, err := EncodeOutboundRequest(call, OutboundEncodeOptions{Model: "muse-ember-1.1", IncludeExtensions: includeExt})
		if err != nil {
			t.Fatalf("EncodeOutboundRequest(IncludeExtensions=%v): %v", includeExt, err)
		}
		assertBody("EncodeOutboundRequest", body)
	}
}

// Claim: a Responses-dialect part carrying only its opaque envelope (no
// canonical carriers at all) fails closed on the request path instead of
// leaking the raw envelope onto the wire (#2886 ABI canonicalization
// follow-up). Producers guarantee carriers alongside any envelope; a
// leftover envelope-only part is a producer bug and must be explicit
// before upstream I/O, where failover is still possible.
// Source: decision (iii) — request path fails closed, streaming egress
// passes through (next test).
// Mutant: encode the envelope as the wire opaque field -> FAIL.
func TestEncodeRequest_EnvelopeOnlyResponsesReasoningFailsClosed2886(t *testing.T) {
	t.Parallel()
	canon := jsoncodec.RawMessage(`{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"plan"}],"encrypted_content":"enc-opaque","status":"completed"}`)
	envelopeOnly := func() *aipapi.ReasoningPart {
		return &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, Opaque: canon}
	}
	for name, call := range map[string]aipapi.Call{
		"embedded": {Items: []aipapi.Item{{
			Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
			Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartReasoning, Reasoning: envelopeOnly()},
				{Kind: aipapi.ContentPartText, Text: "answer"},
			},
		}}},
		"standalone": {Items: []aipapi.Item{{
			Kind: aipapi.ItemKindReasoning, ID: "rs_1", Status: aipapi.ItemStatusCompleted,
			Reasoning: &aipapi.ReasoningItem{Reasoning: envelopeOnly()},
		}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := EncodeRequest(call)
			if err == nil {
				t.Fatal("envelope-only Responses reasoning must fail closed on the request path")
			}
			if !errors.Is(err, ErrEncodeFailed) {
				t.Fatalf("error must be ErrEncodeFailed, got %v", err)
			}
		})
	}
}

// Claim: the same envelope-only part on the streaming egress path passes
// through without ending the stream: the opaque delta is emitted and the
// payload is retained for the client, never silently dropped mid-stream
// (#2886 decision (iii), streaming side).
// Source: producers guarantee carriers (adapter canonicalization); the
// leftover case must degrade explicitly, not abort a started response.
// Mutant: fail the stream on an envelope-only part -> FAIL.
func TestStateMachine_EnvelopeOnlyResponsesPartPassesThrough2886(t *testing.T) {
	t.Parallel()
	sm := NewStateMachine(EnvelopeMetadata{ResponseID: "resp_envonly", CreatedAt: time.Unix(1715620000, 0), Model: "muse-ember-1.1"}, aipapi.GenerationOptions{})
	part := &aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1,
		Opaque:  jsoncodec.RawMessage(`{"id":"rs_up","type":"reasoning","summary":[{"type":"summary_text","text":"plan"}],"encrypted_content":"enc-opaque","status":"completed"}`),
	}
	var opaqueDelta bool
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
		for _, e := range evs {
			if e.Type == "response.reasoning.opaque.delta" {
				opaqueDelta = true
			}
		}
	}
	if !opaqueDelta {
		t.Fatal("envelope-only part must pass through as an opaque delta on the streaming path")
	}
}

// Claim: expanding an embedded reasoning part produces a standalone item
// whose item ID and part ID agree exactly (both trimmed), so downstream
// bridge replay cannot see a phantom ID conflict (#2886).
// Source: reasoningContentPartItem resolves the wire item ID with
// TrimSpace; the part carrier must resolve identically, as the state
// machine already does (part.ID = resolved item ID).
// Mutant: copy rp.ID verbatim onto the expanded part -> item ID "rs_1"
// vs part ID "  rs_1  " disagree -> FAIL.
func TestExpandMessageReasoningParts_PartIDMatchesItemID2886(t *testing.T) {
	t.Parallel()
	item := aipapi.Item{
		Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
		Content: []aipapi.ContentPart{
			{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
				ID:      "  rs_1  ",
				Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1,
				Text:    "plan",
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
		if exp.ID != "rs_1" {
			t.Fatalf("expanded item ID = %q, want rs_1", exp.ID)
		}
		if exp.Reasoning == nil || exp.Reasoning.Reasoning == nil || exp.Reasoning.Reasoning.ID != exp.ID {
			t.Fatalf("expanded part ID must equal item ID %q, got %+v", exp.ID, exp.Reasoning)
		}
		return
	}
	t.Fatal("expansion must produce a standalone reasoning item")
}

// Claim: encrypted_content bytes encode on the same terms as
// summary/content bytes: carrying the bytes emits the wire field even
// when the presence flag is unset (#2886).
// Source: EncodeItem already treats Summary/Content bytes as present
// when their flags are unset; ReasoningPayloadBytes charges encrypted
// bytes regardless of the flag, so dropping them here loses charged
// payload silently.
// Mutant: gate wire presence on EncryptedContentPresent alone -> the
// encrypted bytes never reach the wire -> FAIL.
func TestEncodeRequest_EncryptedBytesWithoutPresentEmitted2886(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{Items: []aipapi.Item{{
		Kind: aipapi.ItemKindReasoning, ID: "rs_1", Status: aipapi.ItemStatusCompleted,
		Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
			Dialect:          aipapi.ReasoningDialectOpenResponsesItemV1,
			Summary:          jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
			SummaryPresent:   true,
			EncryptedContent: jsoncodec.RawMessage(`"enc-opaque"`),
		}},
	}}}
	encoded, err := EncodeRequest(call)
	if err != nil {
		t.Fatalf("EncodeRequest: %v", err)
	}
	if !strings.Contains(string(encoded), `"encrypted_content":"enc-opaque"`) {
		t.Fatalf("encrypted bytes must reach the wire, got %s", encoded)
	}
}
