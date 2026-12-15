package aipapi_test

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestAdmitCandidate_unionsFrozenBaselineWithCurrentCall_NoNetwork(t *testing.T) {
	t.Parallel()

	frozen := aipapi.ProtocolRequirements{
		Capabilities: []aipapi.Capability{aipapi.CapabilityStreaming},
	}
	call := aipapi.Call{
		Tools: []aipapi.ToolDef{{Name: "added-by-hook"}},
		Items: []aipapi.Item{{
			Kind:    aipapi.ItemKindMessage,
			Role:    aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}},
		}},
		Invocation: aipapi.Invocation{
			Operation:    aipapi.OperationOpenAIChatCompletions,
			DeliveryMode: aipapi.DeliveryModeNonStreaming,
		},
	}
	res := aipapi.AdmitCandidate(aipapi.CandidateAdmissionInput{
		Call:        call,
		Invocation:  call.Invocation,
		BackendCaps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityOrderedItems),
		TransportCaps: aipapi.NewBackendTransportCaps(aipapi.OperationTransportSupport{
			Operation: aipapi.OperationOpenAIChatCompletions,
			Modes:     []aipapi.TransportMode{aipapi.TransportModeNonStreaming},
		}),
		FrozenRequirements: &frozen,
	})
	if res.Kind != aipapi.NegotiationReject {
		t.Fatalf("expected tools reject without backend capability, got %+v", res)
	}
}

func TestAdmitCandidate_acceptsPortableItemAuthorityLegacyProjection(t *testing.T) {
	t.Parallel()

	call := aipapi.Call{
		Items: []aipapi.Item{
			{
				Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
				Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}},
			},
			{
				Kind: aipapi.ItemKindToolCall, ID: "tc1", Status: aipapi.ItemStatusCompleted,
				ToolCall: toolCallWithArguments("c1", "weather", []byte(`{}`)),
			},
		},
	}
	res := aipapi.AdmitCandidate(aipapi.CandidateAdmissionInput{
		Call: call,
		BackendCaps: aipapi.NewBackendCaps(
			aipapi.CapabilityStreaming,
			aipapi.CapabilityTools,
		),
		ProjectionTarget: aipapi.LegacyProjectionTargetFromCaps(
			aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityTools),
			aipapi.ReasoningReplaySupport{},
		),
	})
	if res.Kind != aipapi.NegotiationLossless {
		t.Fatalf("got kind=%s err=%v cap=%+v", res.Kind, res.Err(), res.Capability)
	}
}

func TestAdmitCandidate_legacyProjectionReexpressesFrozenItemDialectsAsReasoning(t *testing.T) {
	t.Parallel()

	call := aipapi.Call{Items: []aipapi.Item{
		{
			Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}},
		},
		{
			Kind: aipapi.ItemKindReasoning, ID: "r1", Status: aipapi.ItemStatusCompleted,
			Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
				Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1,
				Opaque:  json.RawMessage(`{"id":"rs_1","type":"reasoning","summary":[]}`),
			}},
		},
		{
			Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "done"}},
		},
	}}
	frozen := aipapi.DeriveProtocolRequirements(call)
	caps := aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityReasoningReplay)
	replay := aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenAIResponsesItemV1}}
	res := aipapi.AdmitCandidate(aipapi.CandidateAdmissionInput{
		Call:               call,
		BackendCaps:        caps,
		ReplaySupport:      replay,
		DialectSupport:     aipapi.DialectSupport{ReasoningDialects: []aipapi.DialectRequirement{{Kind: "reasoning", Dialect: string(aipapi.ReasoningDialectOpenAIResponsesItemV1)}}},
		ProjectionTarget:   aipapi.LegacyProjectionTargetFromCaps(caps, replay),
		FrozenRequirements: &frozen,
	})
	if res.Kind != aipapi.NegotiationLossless {
		t.Fatalf("legacy projection must re-express item dialect obligations, got kind=%s err=%v requirements=%+v", res.Kind, res.Err(), res.Requirements)
	}
	baseline := aipapi.DeriveProtocolRequirements(call)
	if !slices.Equal(frozen.ItemDialects, baseline.ItemDialects) || !slices.Equal(frozen.ReasoningDialects, baseline.ReasoningDialects) {
		t.Fatalf("the frozen baseline is immutable input, got item=%+v reasoning=%+v", frozen.ItemDialects, frozen.ReasoningDialects)
	}
}

func TestAdmitCandidate_legacyProjectionKeepsFrozenItemDialectsItCannotReexpress(t *testing.T) {
	t.Parallel()

	call := aipapi.Call{Items: []aipapi.Item{
		{
			Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}},
		},
	}}
	caps := aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityReasoningReplay)
	replay := aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenAIResponsesItemV1}}
	tests := []struct {
		name        string
		itemDialect aipapi.DialectRequirement
	}{
		{
			name:        "superset obligation absent from the current suffix",
			itemDialect: aipapi.DialectRequirement{Kind: "item", Dialect: "resume.compaction.v1"},
		},
		{
			name:        "item dialect no frozen reasoning obligation states",
			itemDialect: aipapi.DialectRequirement{Kind: "item", Dialect: string(aipapi.ReasoningDialectAnthropicThinkingV1)},
		},
		{
			name:        "alias with a different implementor is not the same obligation",
			itemDialect: aipapi.DialectRequirement{Kind: "item", Dialect: string(aipapi.ReasoningDialectOpenAIResponsesItemV1), Implementor: "acme"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			frozen := aipapi.NormalizeProtocolRequirements(aipapi.ProtocolRequirements{
				ItemDialects:      []aipapi.DialectRequirement{tc.itemDialect},
				ReasoningDialects: []aipapi.DialectRequirement{{Kind: "reasoning", Dialect: string(aipapi.ReasoningDialectOpenAIResponsesItemV1)}},
			})
			res := aipapi.AdmitCandidate(aipapi.CandidateAdmissionInput{
				Call:          call,
				BackendCaps:   caps,
				ReplaySupport: replay,
				DialectSupport: aipapi.DialectSupport{
					ReasoningDialects: []aipapi.DialectRequirement{{Kind: "reasoning", Dialect: string(aipapi.ReasoningDialectOpenAIResponsesItemV1)}},
				},
				ProjectionTarget:   aipapi.LegacyProjectionTargetFromCaps(caps, replay),
				FrozenRequirements: &frozen,
			})
			if res.Kind != aipapi.NegotiationReject {
				t.Fatalf("an item obligation no projection re-expresses must stay exact, got kind=%s requirements=%+v", res.Kind, res.Requirements)
			}
			if len(res.Requirements.MissingDialects) != 1 || res.Requirements.MissingDialects[0] != tc.itemDialect {
				t.Fatalf("missing dialects = %+v, want exactly %+v", res.Requirements.MissingDialects, tc.itemDialect)
			}
			if !slices.Equal(frozen.ItemDialects, []aipapi.DialectRequirement{tc.itemDialect}) || len(frozen.ReasoningDialects) != 1 {
				t.Fatalf("admission must not rewrite the frozen baseline, got item=%+v reasoning=%+v", frozen.ItemDialects, frozen.ReasoningDialects)
			}
		})
	}
}
