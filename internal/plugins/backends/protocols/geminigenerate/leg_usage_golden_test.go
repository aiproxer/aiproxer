package geminigenerate

import (
	"encoding/json"
	"testing"

	coremetering "github.com/aiproxer/aiproxer/internal/core/metering"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"google.golang.org/genai"
)

// TestGeminiLegUsageGolden pins the documented Gemini placement against a
// recorded-shape usage chunk: promptTokenCount includes
// cachedContentTokenCount, and totalTokenCount is the sum of
// promptTokenCount, candidatesTokenCount, thoughtsTokenCount, and
// toolUsePromptTokenCount. The disjoint quantities must reconstruct the
// provider total exactly: 90 uncached + 30 cache-read + 7 grounded-tool +
// 45 visible + 10 reasoning = 182.
const geminiGoldenChunk = `{"candidates":[{"content":{"parts":[{"text":"hi"}]},"finishReason":"STOP"}],` +
	`"usageMetadata":{"promptTokenCount":120,"cachedContentTokenCount":30,"candidatesTokenCount":45,` +
	`"thoughtsTokenCount":10,"toolUsePromptTokenCount":7,"totalTokenCount":182},"modelVersion":"gemini-golden"}`

func TestGeminiLegUsageGolden(t *testing.T) {
	t.Parallel()
	var resp genai.GenerateContentResponse
	if err := json.Unmarshal([]byte(geminiGoldenChunk), &resp); err != nil {
		t.Fatalf("golden chunk unmarshal: %v", err)
	}
	if resp.UsageMetadata == nil {
		t.Fatal("golden chunk lost usageMetadata")
	}
	ev := usageEvent(&resp)
	if ev == nil {
		t.Fatal("usageEvent returned nil for golden chunk")
	}
	b := coremetering.NewProviderEvidenceBuffer()
	b.Add(geminiEvidenceDraft(*ev, resp.UsageMetadata))
	b.BindEconomicEvidence(coremetering.ObservationIdentity{StoreID: "store", BLegID: "b-leg"})
	observations := b.DrainEconomicObservations()
	if len(observations) != 1 {
		t.Fatalf("observations = %d, want 1", len(observations))
	}
	lu := usageevidence.DeriveLegUsage(usageevidence.LegUsageInput{
		Evidence: usageevidence.FinalBillingEvidence{
			InputTokens:     usageevidence.Quantity{Value: int64(ev.InputTokens), Present: ev.UsagePresence.InputTokens},
			OutputTokens:    usageevidence.Quantity{Value: int64(ev.OutputTokens), Present: ev.UsagePresence.OutputTokens},
			CacheReadTokens: usageevidence.Quantity{Value: int64(ev.CacheReadTokens), Present: ev.UsagePresence.CacheReadTokens},
			ReasoningTokens: usageevidence.Quantity{Value: int64(ev.ReasoningTokens), Present: ev.UsagePresence.ReasoningTokens},
			TotalTokens:     usageevidence.Quantity{Value: int64(ev.TotalTokens), Present: ev.UsagePresence.TotalTokens},
			Source:          usageevidence.EvidenceSource(ev.Accounting.Source),
			Authority:       usageevidence.EvidenceAuthority(ev.Accounting.Authority),
		},
		MappingRef:   "gemini.generate.v2",
		Observations: observations,
	})
	if lu.Source != usageevidence.LegUsageSourceProvider {
		t.Fatalf("source = %q (%+v), want provider", lu.Source, lu)
	}
	checks := []struct {
		name string
		got  usageevidence.Quantity
		want int64
	}{
		{"InputUncached", lu.InputUncached, 90},
		{"CacheRead", lu.CacheRead, 30},
		{"OutputVisible", lu.OutputVisible, 45},
		{"Reasoning", lu.Reasoning, 10},
		{"ToolTokens", lu.ToolTokens, 7},
		{"TotalTokens", lu.TotalTokens, 182},
	}
	for _, check := range checks {
		if !check.got.Present || check.got.Value != check.want {
			t.Fatalf("%s = %+v, want %d present", check.name, check.got, check.want)
		}
	}
	if lu.CacheWrite.Present {
		t.Fatalf("CacheWrite = %+v, want unavailable (Gemini reports no cache-write counter)", lu.CacheWrite)
	}
	sum := lu.InputUncached.Value + lu.CacheRead.Value + lu.ToolTokens.Value + lu.OutputVisible.Value + lu.Reasoning.Value
	if sum != lu.TotalTokens.Value {
		t.Fatalf("disjoint sum %d != provider total %d", sum, lu.TotalTokens.Value)
	}
}
