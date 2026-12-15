package aipapi_test

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// Claim: projecting a standalone reasoning item into the legacy view
// preserves its identity on the reasoning part, so embedded reasoning
// can be bridged downstream without fabricating an ID.
// Source: #2886 embedded-parts follow-up; Item.ID is dropped by the
// legacy projection today.
// Mutant: clone the part without copying the item ID -> legacy part
// has no identity -> FAIL.
// Claim: a dual-carried Responses reasoning part (canonical exact
// fields populated alongside the opaque envelope carrying the same
// bytes) is byte-accounted once: the envelope bytes are counted,
// the canonical duplicates they enclose are not counted again.
// Source: #2886 canonical-at-producers bridge; producers populate
// Summary/Content/EncryptedContent next to Opaque.
// Mutant: sum Opaque plus canonical fields -> ~2x payload bytes
// against per-call and per-turn reasoning budgets -> FAIL.
func TestReasoningPayloadBytes_DualCarriedEnvelopeCountedOnce2886(t *testing.T) {
	t.Parallel()
	opaque := json.RawMessage(`{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"plan"}],"encrypted_content":"enc-opaque","status":"completed"}`)
	part := &aipapi.ReasoningPart{
		ID:                      "rs_1",
		Dialect:                 aipapi.ReasoningDialectOpenAIResponsesItemV1,
		Text:                    "plan",
		Summary:                 json.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
		SummaryPresent:          true,
		EncryptedContent:        json.RawMessage(`"enc-opaque"`),
		EncryptedContentPresent: true,
		Opaque:                  opaque,
	}
	want := len(part.ID) + len(part.Text) + len(part.Signature) + len(opaque)
	if got := aipapi.ReasoningPayloadBytes(part); got != want {
		t.Fatalf("dual-carried part payload bytes = %d, want envelope counted once = %d", got, want)
	}
}

func TestAdaptCallForCandidate_ReasoningItemIDSurvivesLegacyProjection(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		Items: []aipapi.Item{
			{
				Kind: aipapi.ItemKindReasoning, ID: "rs_1", Status: aipapi.ItemStatusCompleted,
				Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
					Dialect:                 aipapi.ReasoningDialectOpenResponsesItemV1,
					Summary:                 json.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
					SummaryPresent:          true,
					EncryptedContent:        json.RawMessage(`"enc-opaque"`),
					EncryptedContentPresent: true,
				}},
			},
		},
	}
	caps := aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityTools, aipapi.CapabilityReasoningReplay)
	replay := aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{
		aipapi.ReasoningDialectOpenAIResponsesItemV1,
		aipapi.ReasoningDialectOpenResponsesItemV1,
	}}
	adapted, err := aipapi.ProjectItemsToLegacyView(call, aipapi.LegacyProjectionTargetFromCaps(caps, replay))
	if err != nil {
		t.Fatalf("ProjectItemsToLegacyView: %v", err)
	}
	found := false
	for _, m := range adapted.Messages {
		for _, p := range m.Parts {
			if p.Kind == aipapi.PartReasoning && p.Reasoning != nil {
				found = true
				if p.Reasoning.ID != "rs_1" {
					t.Fatalf("projected reasoning part must carry item ID rs_1, got %q", p.Reasoning.ID)
				}
			}
		}
	}
	if !found {
		t.Fatalf("adapted call must contain a reasoning part: %+v", adapted.Messages)
	}
}

// Claim: candidate admission admits openresponses-dialect reasoning
// history losslessly to a Responses candidate that declares both
// exact-field dialects, instead of downgrading/stripping it as
// unrepresentable client reasoning.
// Source: #2886 cross-dialect follow-up (openresponses frontend ->
// Responses backend); the resolver widening is pinned in openaicaps.
// Mutant: replay support with only the responses dialect -> admission
// rejects or downgrades reasoning_replay -> FAIL.
func TestAdmitCandidate_OpenResponsesDialectReasoningLosslessForBridgingCandidate(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		Items: []aipapi.Item{
			{
				Kind: aipapi.ItemKindMessage, ID: "msg-0", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
				Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}},
			},
			{
				Kind: aipapi.ItemKindReasoning, ID: "rs_1", Status: aipapi.ItemStatusCompleted,
				Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
					Dialect:                 aipapi.ReasoningDialectOpenResponsesItemV1,
					Summary:                 json.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
					SummaryPresent:          true,
					EncryptedContent:        json.RawMessage(`"enc-opaque"`),
					EncryptedContentPresent: true,
				}},
			},
			{
				Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
				Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "answer"}},
			},
		},
	}
	caps := aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityTools, aipapi.CapabilityReasoningReplay)
	replay := aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{
		aipapi.ReasoningDialectOpenAIResponsesItemV1,
		aipapi.ReasoningDialectOpenResponsesItemV1,
	}}
	frozen := aipapi.DeriveProtocolRequirements(call)
	got := aipapi.AdmitCandidate(aipapi.CandidateAdmissionInput{
		Call:               call,
		BackendCaps:        caps,
		ReplaySupport:      replay,
		ProjectionTarget:   aipapi.LegacyProjectionTargetFromCaps(caps, replay),
		FrozenRequirements: &frozen,
		AttemptPolicy:      aipapi.AttemptLogSkip,
	})
	if got.Kind != aipapi.NegotiationLossless {
		t.Fatalf("bridging candidate must admit openresponses-dialect reasoning losslessly, got kind=%s err=%v", got.Kind, got.Err())
	}
}
