package adapter_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/infra/backendplugins/adapter"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
)

func partsItemCall() aipapi.Call {
	return aipapi.Call{
		ID: "req-1", Session: aipapi.SessionRef{ALegID: "aleg-1"},
		Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIResponses},
		Items:      []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "msg-1", Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}},
	}
}

// A canonical json part routed to a connector must reach the plugin
// invocation with its payload intact, never be silently dropped.
func TestInvocationFromCall_JSONPartMapped(t *testing.T) {
	t.Parallel()
	call := partsItemCall()
	call.Items[0].Content = append(call.Items[0].Content, aipapi.ContentPart{
		Kind: aipapi.ContentPartJSON,
		Text: `{"key":"value"}`,
	})
	inv, err := adapter.InvocationFromCall(call, testCand(), orderedNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	parts := inv.Items[0].Content
	if len(parts) != 2 {
		t.Fatalf("json part silently dropped: mapped parts=%d, want 2", len(parts))
	}
	if parts[1].Kind != backendplugin.PartKindJSON {
		t.Fatalf("kind=%q, want %q", parts[1].Kind, backendplugin.PartKindJSON)
	}
	if got := parts[1].Text; got == nil || *got != `{"key":"value"}` {
		t.Fatalf("json payload=%v, want %q", got, `{"key":"value"}`)
	}
}

func TestInvocationFromCall_DecisionRejectedWithoutDroppingSemantics(t *testing.T) {
	t.Parallel()
	call := partsItemCall()
	call.Items = nil
	call.Decision = &aipapi.DecisionRequest{Evidence: json.RawMessage(`"data"`), Questions: []aipapi.DecisionQuestion{{ID: "q", Kind: aipapi.DecisionKindNoul}}}
	_, err := adapter.InvocationFromCall(call, testCand(), orderedNegotiation())
	if !aipapi.IsReject(err) {
		t.Fatalf("decision must fail with capability reject, got %v", err)
	}
	call = partsItemCall()
	inv, err := adapter.InvocationFromCall(call, testCand(), orderedNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	if len(inv.Items) != 1 || len(inv.Items[0].Content) != 1 || inv.Items[0].Content[0].Text == nil || *inv.Items[0].Content[0].Text != "hi" {
		t.Fatal("chat mapping changed")
	}
}

// Golden round trip: canonical -> ABI DTO -> proto wire -> ABI DTO -> canonical
// must preserve the json part and its payload exactly.
func TestInvocationFromCall_JSONPartGoldenRoundTrip(t *testing.T) {
	t.Parallel()
	payload := json.RawMessage(`{"schema":{"type":"object","properties":{"a":{"type":"string"}}},"nested":[1,2,3]}`)
	call := partsItemCall()
	call.Items[0].Content = append(call.Items[0].Content, aipapi.ContentPart{
		Kind: aipapi.ContentPartJSON,
		Text: string(payload),
	})
	inv, err := adapter.InvocationFromCall(call, testCand(), orderedNegotiation())
	if err != nil {
		t.Fatalf("canonical->ABI: %v", err)
	}
	wire, err := backendplugin.InvocationToProto(inv)
	if err != nil {
		t.Fatalf("ABI->proto: %v", err)
	}
	back, err := backendplugin.InvocationFromProto(wire)
	if err != nil {
		t.Fatalf("proto->ABI: %v", err)
	}
	out, err := backendplugin.CallFromInvocation(back)
	if err != nil {
		t.Fatalf("ABI->canonical: %v", err)
	}
	if !out.HasItemAuthority() || len(out.Items) != 1 {
		t.Fatalf("round-trip call=%+v, want item-authority call with no legacy messages", out)
	}
	parts := out.Items[0].Content
	if len(parts) != 2 {
		t.Fatalf("round-trip parts=%d, want 2", len(parts))
	}
	if parts[1].Kind != aipapi.ContentPartJSON {
		t.Fatalf("round-trip kind=%q, want %q", parts[1].Kind, aipapi.ContentPartJSON)
	}
	if parts[1].Text != string(payload) {
		t.Fatalf("round-trip payload=%q, want %q", parts[1].Text, payload)
	}
}

func TestInvocationFromCall_ExactReasoningGoldenRoundTrip(t *testing.T) {
	t.Parallel()

	opaque := json.RawMessage(`{"id":"rs_1","type":"reasoning","summary":[],"encrypted_content":"encrypted-state"}`)
	call := partsItemCall()
	call.Items[0].Role = aipapi.RoleAssistant
	call.Items[0].Content = []aipapi.ContentPart{{
		Kind: aipapi.ContentPartReasoning,
		Reasoning: &aipapi.ReasoningPart{
			Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1,
			Opaque:  opaque,
		},
	}}
	inv, err := adapter.InvocationFromCall(call, testCand(), orderedNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	wire, err := backendplugin.InvocationToProto(inv)
	if err != nil {
		t.Fatal(err)
	}
	back, err := backendplugin.InvocationFromProto(wire)
	if err != nil {
		t.Fatal(err)
	}
	out, err := backendplugin.CallFromInvocation(back)
	if err != nil {
		t.Fatal(err)
	}
	got := out.Items[0].Content[0].Reasoning
	if got == nil || got.Dialect != aipapi.ReasoningDialectOpenAIResponsesItemV1 {
		t.Fatalf("reasoning = %+v", got)
	}
	if string(got.Opaque) != string(opaque) {
		t.Fatalf("opaque = %s, want %s", got.Opaque, opaque)
	}
}

// Empty canonical json parts must fail host-side mapping, matching reverse bridge rules.
func TestInvocationFromCall_JSONPartEmptyContentFails(t *testing.T) {
	t.Parallel()
	call := partsItemCall()
	call.Items[0].Content = append(call.Items[0].Content, aipapi.ContentPart{
		Kind: aipapi.ContentPartJSON,
	})
	_, err := adapter.InvocationFromCall(call, testCand(), orderedNegotiation())
	if err == nil {
		t.Fatal("expected error for empty json part content")
	}
	if !errors.Is(err, backendplugin.ErrInvalidInvocation) {
		t.Fatalf("errors.Is(err, ErrInvalidInvocation)=false: %v", err)
	}
	if !strings.Contains(err.Error(), "requires text payload") {
		t.Fatalf("error=%q", err.Error())
	}
}

// A canonical part kind with no ABI mapping must fail explicitly
// instead of being silently dropped from the plugin invocation.
func TestInvocationFromCall_UnsupportedPartKindFailsClosed(t *testing.T) {
	t.Parallel()
	call := partsItemCall()
	call.Items[0].Content = append(call.Items[0].Content, aipapi.ContentPart{Kind: aipapi.ContentPartKind("bogus")})
	_, err := adapter.InvocationFromCall(call, testCand(), orderedNegotiation())
	if err == nil {
		t.Fatal("expected explicit error for unmappable part kind, got nil (part silently dropped)")
	}
	if !errors.Is(err, backendplugin.ErrUnsupportedPartKind) {
		t.Fatalf("errors.Is(err, ErrUnsupportedPartKind)=false: %v", err)
	}
	if !strings.Contains(err.Error(), "bogus") {
		t.Fatalf("error must name the offending kind, got %q", err.Error())
	}
}

// Claim: OpenResponses-dialect reasoning history delivered to a plugin
// backend is bridged to an exact Responses reasoning part in the invocation
// DTO — envelope identity and encrypted_content preserved — for embedded
// and standalone parts alike, without mutating the caller's call (#2886 plugin
// bridge follow-up). Plugin backends declare Responses replay support;
// without the host bridge the history was degraded at admission.
// Source: shared BridgeOpenResponsesReasoningCall eligibility (openairesponsesitem).
// Mutant: pass the call through unbridged -> DTO carries the openresponses
// dialect verbatim -> FAIL.
func TestInvocationFromCall_OpenResponsesReasoningBridged2886(t *testing.T) {
	t.Parallel()
	t.Run("embedded", func(t *testing.T) {
		t.Parallel()
		call := testCall()
		call.Items = append(call.Items, aipapi.Item{
			Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
			Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
					ID:                      "rs_2",
					Dialect:                 aipapi.ReasoningDialectOpenResponsesItemV1,
					Summary:                 json.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
					SummaryPresent:          true,
					EncryptedContent:        json.RawMessage(`"enc-opaque"`),
					EncryptedContentPresent: true,
				}},
				{Kind: aipapi.ContentPartText, Text: "answer"},
			},
		})
		neg := backendplugin.Negotiation{
			Compatible:      true,
			NegotiatedMajor: backendplugin.ProtocolMajorV2,
			PluginMajor:     backendplugin.ProtocolMajorV2,
			NegotiatedMinor: backendplugin.ProtocolMinorExactOpenResponsesFields,
			EnabledFeatures: []string{backendplugin.FeatureOrderedItems, backendplugin.FeatureExactOpenResponsesFields},
		}
		inv, err := adapter.InvocationFromCall(call, testCand(), neg)
		if err != nil {
			t.Fatal(err)
		}
		out, err := backendplugin.CallFromInvocation(inv)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, item := range out.Items {
			for _, cp := range item.Content {
				if cp.Kind != aipapi.ContentPartReasoning || cp.Reasoning == nil {
					continue
				}
				found = true
				rp := cp.Reasoning
				if rp.Dialect != aipapi.ReasoningDialectOpenAIResponsesItemV1 {
					t.Fatalf("bridged embedded dialect = %q, want responses dialect", rp.Dialect)
				}
				if !strings.Contains(string(rp.Opaque), `"id":"rs_2"`) || !strings.Contains(string(rp.Opaque), `"encrypted_content":"enc-opaque"`) {
					t.Fatalf("bridged embedded envelope must carry rs_2 + encrypted_content, got %s", rp.Opaque)
				}
			}
		}
		if !found {
			t.Fatal("embedded invocation must carry the bridged reasoning part")
		}
		if got := call.Items[1].Content[0].Reasoning.Dialect; got != aipapi.ReasoningDialectOpenResponsesItemV1 {
			t.Fatalf("caller call must not be mutated, dialect = %q", got)
		}
	})
	t.Run("ordered", func(t *testing.T) {
		t.Parallel()
		call := aipapi.Call{
			ID:         "req-1",
			Session:    aipapi.SessionRef{ALegID: "aleg-1"},
			Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIResponses},
			Items: []aipapi.Item{
				{Kind: aipapi.ItemKindMessage, ID: "msg-0", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}},
				{Kind: aipapi.ItemKindReasoning, ID: "rs_1", Status: aipapi.ItemStatusCompleted, Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
					Dialect:                 aipapi.ReasoningDialectOpenResponsesItemV1,
					Summary:                 json.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
					SummaryPresent:          true,
					EncryptedContent:        json.RawMessage(`"enc-opaque"`),
					EncryptedContentPresent: true,
				}}},
				{Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "answer"}}},
			},
		}
		neg := backendplugin.Negotiation{
			Compatible:      true,
			NegotiatedMajor: backendplugin.ProtocolMajorV2,
			PluginMajor:     backendplugin.ProtocolMajorV2,
			NegotiatedMinor: backendplugin.ProtocolMinorExactOpenResponsesFields,
			EnabledFeatures: []string{backendplugin.FeatureOrderedItems, backendplugin.FeatureExactOpenResponsesFields},
		}
		inv, err := adapter.InvocationFromCall(call, testCand(), neg)
		if err != nil {
			t.Fatal(err)
		}
		out, err := backendplugin.CallFromInvocation(inv)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, item := range out.Items {
			if item.Kind == aipapi.ItemKindReasoning && item.Reasoning != nil && item.Reasoning.Reasoning != nil {
				found = true
				rp := item.Reasoning.Reasoning
				if rp.Dialect != aipapi.ReasoningDialectOpenAIResponsesItemV1 {
					t.Fatalf("bridged ordered dialect = %q, want responses dialect", rp.Dialect)
				}
				if !strings.Contains(string(rp.Opaque), `"id":"rs_1"`) || !strings.Contains(string(rp.Opaque), `"encrypted_content":"enc-opaque"`) {
					t.Fatalf("bridged ordered envelope must carry rs_1 + encrypted_content, got %s", rp.Opaque)
				}
			}
		}
		if !found {
			t.Fatal("ordered invocation must carry the bridged reasoning item")
		}
		if got := call.Items[1].Reasoning.Reasoning.Dialect; got != aipapi.ReasoningDialectOpenResponsesItemV1 {
			t.Fatalf("caller call must not be mutated, dialect = %q", got)
		}
	})
}

// Claim: an unbridgeable OpenResponses part (embedded, no identity anywhere)
// fails the plugin invocation explicitly instead of being delivered to the
// plugin in a dialect it does not declare (#2886 plugin bridge follow-up).
// Source: admission claims the openresponses dialect only when the same
// bridge succeeds, so an invocation-time failure here is a caller bug or a
// bypassed admission — either way it must be loud, not a silent foreign part.
// Mutant: pass the foreign part through -> plugin receives a dialect it
// never declared -> FAIL.
func TestInvocationFromCall_UnbridgeableOpenResponsesReasoningFails2886(t *testing.T) {
	t.Parallel()
	call := testCall()
	call.Items = append(call.Items, aipapi.Item{
		Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
		Content: []aipapi.ContentPart{
			{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
				Dialect:        aipapi.ReasoningDialectOpenResponsesItemV1,
				Summary:        json.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
				SummaryPresent: true,
			}},
			{Kind: aipapi.ContentPartText, Text: "answer"},
		},
	})
	neg := backendplugin.Negotiation{
		Compatible:      true,
		NegotiatedMajor: backendplugin.ProtocolMajorV2,
		PluginMajor:     backendplugin.ProtocolMajorV2,
		NegotiatedMinor: backendplugin.ProtocolMinorExactOpenResponsesFields,
		EnabledFeatures: []string{backendplugin.FeatureOrderedItems, backendplugin.FeatureExactOpenResponsesFields},
	}
	if _, err := adapter.InvocationFromCall(call, testCand(), neg); err == nil {
		t.Fatal("unbridgeable openresponses reasoning must fail the plugin invocation explicitly")
	}
}
