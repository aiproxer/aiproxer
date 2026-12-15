package bedrock

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"

	coremetering "github.com/aiproxer/aiproxer/internal/core/metering"
	"github.com/aiproxer/aiproxer/internal/core/stream"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// TestBedrockLegUsageGolden pins the Bedrock Converse placement on the real
// streaming adapter path: input tokens are exclusive uncached, cache read
// and write are separate counters, Converse exposes no reasoning counter,
// and the CacheDetails TTL split replaces the generic cache-write quantity
// (TTL ownership) while the disjoint total ignores the legacy
// input+output total counter.
func TestBedrockLegUsageGolden(t *testing.T) {
	t.Parallel()
	s := &converseStream{
		pending:                stream.NewPendingEventQueue(0),
		ProviderEvidenceBuffer: coremetering.NewProviderEvidenceBuffer(),
	}
	usage := &types.TokenUsage{
		InputTokens:           aws.Int32(800),
		OutputTokens:          aws.Int32(500),
		TotalTokens:           aws.Int32(1300),
		CacheReadInputTokens:  aws.Int32(200),
		CacheWriteInputTokens: aws.Int32(100),
		CacheDetails: []types.CacheDetail{
			{InputTokens: aws.Int32(60), Ttl: types.CacheTTLFiveMinutes},
			{InputTokens: aws.Int32(40), Ttl: types.CacheTTLOneHour},
		},
	}
	if err := s.handleOutput(&types.ConverseStreamOutputMemberMetadata{
		Value: types.ConverseStreamMetadataEvent{Usage: usage},
	}); err != nil {
		t.Fatal(err)
	}
	ev := findUsageEvent(t, stream.DrainPending(&s.pending))
	s.BindEconomicEvidence(coremetering.ObservationIdentity{StoreID: "store", BLegID: "b-leg"})
	observations := s.DrainEconomicObservations()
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
		MappingRef:        "bedrock.converse.v2",
		Observations:      observations,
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
		{"InputUncached", lu.InputUncached, 800, true},
		{"CacheRead", lu.CacheRead, 200, true},
		{"CacheWrite5m", lu.CacheWrite5m, 60, true},
		{"CacheWrite1h", lu.CacheWrite1h, 40, true},
		{"OutputVisible", lu.OutputVisible, 500, true},
		{"Reasoning", lu.Reasoning, 0, false},
		// Disjoint sum 800+200+(60+40)+500, not the legacy 1300 counter.
		{"TotalTokens", lu.TotalTokens, 1600, true},
		// TTL ownership: generic cache_write absent beside the split.
		{"CacheWrite", lu.CacheWrite, 0, false},
	}
	for _, check := range checks {
		if check.got.Present != check.present || check.got.Value != check.want {
			t.Fatalf("%s = %+v, want value=%d present=%v", check.name, check.got, check.want, check.present)
		}
	}
	if ev.Kind != aipapi.EventUsageDelta {
		t.Fatalf("usage event kind = %v, want usage delta", ev.Kind)
	}
}
