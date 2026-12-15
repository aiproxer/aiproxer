package openaiusage

import (
	"testing"

	coremetering "github.com/aiproxer/aiproxer/internal/core/metering"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	sdkmetering "github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
	"github.com/openai/openai-go/v3"
)

// TestOpenAILegUsageGolden pins the OpenAI inclusive placement on the real
// adapter path (SDK usage type -> canonical event -> V2 evidence draft):
// prompt_tokens includes cached and cache-write subsets, completion_tokens
// includes reasoning_tokens, and total_tokens is prompt+completion. The
// canonical event intentionally does not lift the standard
// cache_write_tokens member (the native V2 measure owns it), so the
// derivation reads the evidence counters and marks the input split
// unknown while still carrying the validated prompt+output total.
func TestOpenAILegUsageGolden(t *testing.T) {
	t.Parallel()
	raw := `{"prompt_tokens":1000,"completion_tokens":500,"total_tokens":1500,` +
		`"prompt_tokens_details":{"cached_tokens":200,"cache_write_tokens":100},` +
		`"completion_tokens_details":{"reasoning_tokens":150}}`
	var usage openai.CompletionUsage
	if err := jsoncodec.Unmarshal([]byte(raw), &usage); err != nil {
		t.Fatal(err)
	}
	ev := ChatUsageEvent(usage)
	b := coremetering.NewProviderEvidenceBuffer()
	b.BindEconomicEvidence(coremetering.ObservationIdentity{StoreID: "store", BLegID: "b-leg"})
	b.Add(ProviderEvidenceDraft(ev, "openai.chat.v2", "openai.chat.usage:stream"))
	observations := b.DrainEconomicObservations()
	if len(observations) != 1 {
		t.Fatalf("observations = %d, want 1", len(observations))
	}
	// The adapter carries cache_write_tokens as a native measure even
	// though the canonical event does not lift it.
	foundCacheWrite := false
	for _, measure := range observations[0].Measures {
		if measure.Key.Component == sdkmetering.ComponentCacheWriteInputToken && measure.Value != nil && measure.Value.Coefficient == "100" {
			foundCacheWrite = true
		}
	}
	if !foundCacheWrite {
		t.Fatalf("native cache_write measure missing: %+v", observations[0].Measures)
	}
	lu := usageevidence.DeriveLegUsage(usageevidence.LegUsageInput{
		Evidence: usageevidence.FinalBillingEvidence{
			InputTokens:      usageevidence.Quantity{Value: int64(ev.InputTokens), Present: ev.UsagePresence.InputTokens},
			OutputTokens:     usageevidence.Quantity{Value: int64(ev.OutputTokens), Present: ev.UsagePresence.OutputTokens},
			CacheReadTokens:  usageevidence.Quantity{Value: int64(ev.CacheReadTokens), Present: ev.UsagePresence.CacheReadTokens},
			CacheWriteTokens: usageevidence.Quantity{Value: int64(ev.CacheWriteTokens), Present: ev.UsagePresence.CacheWriteTokens},
			ReasoningTokens:  usageevidence.Quantity{Value: int64(ev.ReasoningTokens), Present: ev.UsagePresence.ReasoningTokens},
			TotalTokens:      usageevidence.Quantity{Value: int64(ev.TotalTokens), Present: ev.UsagePresence.TotalTokens},
			Source:           usageevidence.EvidenceSource(ev.Accounting.Source),
			Authority:        usageevidence.EvidenceAuthority(ev.Accounting.Authority),
		},
		MappingRef:   "openai.chat.v2",
		Observations: observations,
	})
	if lu.Source != usageevidence.LegUsageSourceProvider {
		t.Fatalf("source = %q, want provider (%+v)", lu.Source, lu)
	}
	checks := []struct {
		name    string
		got     usageevidence.Quantity
		want    int64
		present bool
	}{
		{"CacheRead", lu.CacheRead, 200, true},
		{"OutputVisible", lu.OutputVisible, 350, true},
		{"Reasoning", lu.Reasoning, 150, true},
		{"TotalTokens", lu.TotalTokens, 1500, true},
		// The canonical event carries no cache-write counter, so the
		// uncached remainder is honestly unavailable.
		{"InputUncached", lu.InputUncached, 0, false},
		{"CacheWrite", lu.CacheWrite, 0, false},
	}
	for _, check := range checks {
		if check.got.Present != check.present || check.got.Value != check.want {
			t.Fatalf("%s = %+v, want value=%d present=%v", check.name, check.got, check.want, check.present)
		}
	}
	if !lu.InputSplitUnknown {
		t.Fatalf("InputSplitUnknown = false, want true for the evidence-counter derivation (%+v)", lu)
	}
	if lu.ConflictReason != "" {
		t.Fatalf("ConflictReason = %q, want empty (%+v)", lu.ConflictReason, lu)
	}
}
