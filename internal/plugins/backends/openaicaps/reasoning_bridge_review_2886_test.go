package openaicaps_test

import (
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/backends/openaicaps"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// Claim: admission withholds the openresponses dialect when bridging a
// valid call pushes the total reasoning payload over
// MaxReasoningBytesPerCall (envelope framing plus the status carrier),
// so admission never claims lossless replay that bridged Validate would
// reject at execution.
// Source: ResponsesReplaySupportForCall runs the shared bridge as the
// eligibility definition; bridged byte limits are part of eligibility.
// The fixture carries four text-only items, each Text =
// MaxReasoningTextBytes-4096: the input total is 4x that
// (32MiB-16KiB < MaxReasoningBytesPerCall) and validates, and each
// synthesized summary envelope is Text+framing, within the 4096
// margin under MaxReasoningOpaqueBytes. The bridged payload per
// item is Text plus that opaque envelope plus ID/status carriers
// (~16MiB), so envelope framing alone pushes the bridged payload
// over the per-call total; no per-part cap fires first (#2886).
// Mutant: bridge without a bridged-total check -> dialect claimed,
// execution fails mid-attempt on the per-call total -> FAIL.
func TestResponsesReplaySupportForCall_OversizeBridgedWithholdsDialect2886(t *testing.T) {
	t.Parallel()
	text := strings.Repeat("t", aipapi.MaxReasoningTextBytes-4096)
	var items []aipapi.Item
	for i := range 4 {
		items = append(items, aipapi.Item{
			Kind: aipapi.ItemKindReasoning, ID: "rs_" + string(rune('1'+i)), Status: aipapi.ItemStatusCompleted,
			Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
				Dialect: aipapi.ReasoningDialectOpenResponsesItemV1,
				Text:    text,
			}},
		})
	}
	call := aipapi.Call{Items: items}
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
