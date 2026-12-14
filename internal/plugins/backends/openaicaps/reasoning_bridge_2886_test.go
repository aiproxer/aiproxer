package openaicaps_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/backends/openaicaps"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// Claim: the Responses flavor declares replay for both exact-field
// reasoning dialects, so history decoded by the OpenResponses frontend
// (openresponses.reasoning.v1) is admitted to a Responses backend
// instead of being stripped as unrepresentable.
// Source: #2886 cross-dialect follow-up — openresponses frontend ->
// custom-openai-responses-compatible backend pair.
// Mutant: declare only the responses dialect -> openresponses-dialect
// history fails admission -> FAIL.
func TestResolveCompatibleReplaySupport_ResponsesDeclaresOpenResponsesDialect(t *testing.T) {
	t.Parallel()
	got := openaicaps.ResolveCompatibleReplaySupport(openaicaps.FlavorResponses, "muse-ember-1.1", []string{"meta"})
	want := map[aipapi.ReasoningDialect]bool{
		aipapi.ReasoningDialectOpenAIResponsesItemV1: true,
		aipapi.ReasoningDialectOpenResponsesItemV1:   true,
	}
	for d := range want {
		found := false
		for _, g := range got.Dialects {
			if g == d {
				found = true
			}
		}
		if !found {
			t.Fatalf("responses replay support must declare %q, got %v", d, got.Dialects)
		}
	}
}

// Claim: the call-aware dialect filter recognises the openresponses
// dialect under any spelling that admission matching would normalise to
// it (case/whitespace variants), not only the exact canonical string
// (#2886).
// Source: admission dialect matching normalises via
// NormalizeReasoningDialects (projection checkReasoningReplay), so a
// non-canonical spelling still claims the dialect downstream; the
// filter's removal side already compares normalised forms.
// Mutant: exact-string Contains for the early return -> a " OpenResponses… "
// spelling bypasses filtering and an ID-less part is claimed losslessly
// -> FAIL.
func TestResponsesReplaySupportForCall_NonNormalizedDialectFiltered2886(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{Items: []aipapi.Item{{
		Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
		Content: []aipapi.ContentPart{
			{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
				Dialect:        aipapi.ReasoningDialectOpenResponsesItemV1,
				Summary:        []byte(`[{"type":"summary_text","text":"plan"}]`),
				SummaryPresent: true,
			}},
			{Kind: aipapi.ContentPartText, Text: "answer"},
		},
	}}}
	support := aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{
		aipapi.ReasoningDialectOpenAIResponsesItemV1,
		aipapi.ReasoningDialect(" OpenResponses.Reasoning.V1 "),
	}}
	got := openaicaps.ResponsesReplaySupportForCall(call, support)
	for _, d := range got.Dialects {
		if aipapi.NormalizeReasoningDialect(d) == aipapi.ReasoningDialectOpenResponsesItemV1 {
			t.Fatalf("ID-less embedded part must withhold the openresponses dialect under any spelling, got %v", got.Dialects)
		}
	}
	found := false
	for _, d := range got.Dialects {
		if aipapi.NormalizeReasoningDialect(d) == aipapi.ReasoningDialectOpenAIResponsesItemV1 {
			found = true
		}
	}
	if !found {
		t.Fatalf("responses dialect claim must remain, got %v", got.Dialects)
	}
}
