package openaicaps_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/backends/openaicaps"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func bigSummaryForCaps2886(targetLen int) []byte {
	wrapper := len(`[{"type":"summary_text","text":""}]`)
	raw, _ := json.Marshal([]struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}{{Type: "summary_text", Text: strings.Repeat("s", targetLen-wrapper)}})
	return raw
}

// Claim: admission withholds the openresponses dialect when bridging a
// valid call pushes the total reasoning payload over
// MaxReasoningBytesPerCall (envelope framing plus the status carrier),
// so admission never claims lossless replay that bridged Validate would
// reject at execution.
// Source: ResponsesReplaySupportForCall runs the shared bridge as the
// eligibility definition; bridged byte limits are part of eligibility.
// The fixture summary is MaxPartJSONBytes-65 bytes: the input call
// validates, the bridged envelope fits the opaque limit, but the bridged
// payload (envelope plus ID/status bytes) exceeds the per-call total
// (#2886).
// Mutant: bridge without a bridged-total check -> dialect claimed,
// execution fails mid-attempt on the per-call total -> FAIL.
func TestResponsesReplaySupportForCall_OversizeBridgedWithholdsDialect2886(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{Items: []aipapi.Item{{
		Kind: aipapi.ItemKindReasoning, ID: "rs_1", Status: aipapi.ItemStatusCompleted,
		Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
			Dialect:        aipapi.ReasoningDialectOpenResponsesItemV1,
			Summary:        bigSummaryForCaps2886(aipapi.MaxPartJSONBytes - 65),
			SummaryPresent: true,
		}},
	}}}
	if err := call.Validate(); err != nil {
		t.Fatalf("fixture input call must itself validate: %v", err)
	}
	support := openaicaps.ResolveCompatibleReplaySupport(openaicaps.FlavorResponses, "muse-ember-1.1", []string{"meta"})
	got := openaicaps.ResponsesReplaySupportForCall(call, support)
	for _, d := range got.Dialects {
		if aipapi.NormalizeReasoningDialect(d) == aipapi.ReasoningDialectOpenResponsesItemV1 {
			t.Fatalf("bridged total over the per-call reasoning limit must withhold the openresponses dialect, got %v", got.Dialects)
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
