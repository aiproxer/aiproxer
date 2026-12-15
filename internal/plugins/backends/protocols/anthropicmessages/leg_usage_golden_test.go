package anthropicmessages

import (
	"encoding/json"
	"testing"

	coremetering "github.com/aiproxer/aiproxer/internal/core/metering"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/anthropics/anthropic-sdk-go"
)

// TestAnthropicLegUsageGolden pins the Anthropic total decision: the
// canonical event total is a synthesized input+output convenience counter,
// while the disjoint total (input + cache_read + cache_write + output) is
// the one promptcache_controller's totalAnthropic computes. LegUsage follows
// the disjoint sum and never validates against the synthesized counter.
// The provider reports a full TTL split, so the generic cache_write
// quantity is absent and the TTL sum (60+40) stands in for it.
func TestAnthropicLegUsageGolden(t *testing.T) {
	t.Parallel()
	raw := `{"type":"message_start","message":{"id":"msg-golden","type":"message","role":"assistant","content":[],"model":"claude","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":800,"output_tokens":500,"cache_read_input_tokens":200,"cache_creation_input_tokens":100,"cache_creation":{"ephemeral_5m_input_tokens":60,"ephemeral_1h_input_tokens":40},"output_tokens_details":{"thinking_tokens":150},"server_tool_use":{"web_search_requests":3,"web_fetch_requests":1}}}}`
	var union anthropic.MessageStreamEventUnion
	if err := json.Unmarshal([]byte(raw), &union); err != nil {
		t.Fatal(err)
	}
	start, ok := union.AsAny().(anthropic.MessageStartEvent)
	if !ok {
		t.Fatalf("event type: %T", union.AsAny())
	}
	ev := usageFromMessageStart(start)
	if ev == nil {
		t.Fatal("usage event is nil")
	}
	if ev.TotalTokens != 1300 {
		t.Fatalf("canonical synthesized total = %d, want input+output 1300", ev.TotalTokens)
	}
	b := coremetering.NewProviderEvidenceBuffer()
	b.Add(anthropicEvidenceDraft(*ev, start.Message.Usage, "anthropic.messages.v2"))
	b.BindEconomicEvidence(coremetering.ObservationIdentity{StoreID: "store", BLegID: "b-leg"})
	observations := b.DrainEconomicObservations()
	if len(observations) != 1 {
		t.Fatalf("observations = %d, want 1", len(observations))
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
		ExcludeCacheRead:  ev.Accounting.InputTokensExcludeCacheRead,
		ExcludeCacheWrite: ev.Accounting.InputTokensExcludeCacheWrite,
		MappingRef:        "anthropic.messages.v2",
		Observations:      observations,
	})
	if lu.Source != usageevidence.LegUsageSourceProvider {
		t.Fatalf("source = %q (%+v), want provider", lu.Source, lu)
	}
	checks := []struct {
		name string
		got  usageevidence.Quantity
		want int64
	}{
		{"InputUncached", lu.InputUncached, 800},
		{"CacheRead", lu.CacheRead, 200},
		{"CacheWrite5m", lu.CacheWrite5m, 60},
		{"CacheWrite1h", lu.CacheWrite1h, 40},
		{"OutputVisible", lu.OutputVisible, 350},
		{"Reasoning", lu.Reasoning, 150},
		{"TotalTokens", lu.TotalTokens, 1600},
	}
	for _, check := range checks {
		if !check.got.Present || check.got.Value != check.want {
			t.Fatalf("%s = %+v, want %d present", check.name, check.got, check.want)
		}
	}
	if lu.CacheWrite.Present {
		t.Fatalf("CacheWrite = %+v, want absent beside the TTL split (TTL ownership)", lu.CacheWrite)
	}
	if lu.ToolCalls["web_search"] != 3 || lu.ToolCalls["web_fetch"] != 1 {
		t.Fatalf("ToolCalls = %v, want web_search=3 web_fetch=1", lu.ToolCalls)
	}
	// 800+200+(60+40 TTL sum)+350+150 = 1600: the disjoint total
	// promptcache_controller computes as
	// input+output+cache_read+cache_write.
	if sum := lu.InputUncached.Value + lu.CacheRead.Value + lu.CacheWrite5m.Value + lu.CacheWrite1h.Value + lu.OutputVisible.Value + lu.Reasoning.Value; sum != 1600 {
		t.Fatalf("disjoint sum = %d, want 1600", sum)
	}
}
