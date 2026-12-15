package openailegacy

import (
	"context"
	"io"
	"strings"
	"testing"

	coremetering "github.com/aiproxer/aiproxer/internal/core/metering"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// TestOpenAILegacySSELegUsageGolden pins the OpenAI streaming (SSE) surface
// end to end: the final chunk's usage object flows through ChatUsageEvent
// and the provider evidence buffer into DeriveLegUsage. This fixture has
// no reasoning counter (the common non-reasoning shape): the whole output
// stays visible and billable, reasoning stays unavailable, and the known
// prompt+output total is carried with the unknown-split marker because
// the wire reports no cache-write counter.
func TestOpenAILegacySSELegUsageGolden(t *testing.T) {
	t.Parallel()
	body := "data: {\"id\":\"chatcmpl-golden\",\"object\":\"chat.completion.chunk\",\"created\":0,\"model\":\"gpt-golden\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"id\":\"chatcmpl-golden\",\"object\":\"chat.completion.chunk\",\"created\":0,\"model\":\"gpt-golden\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1000,\"completion_tokens\":500,\"total_tokens\":1500,\"prompt_tokens_details\":{\"cached_tokens\":200}}}\n\n" +
		"data: [DONE]\n\n"
	es := newChatStream(newLeanSSESource(io.NopCloser(strings.NewReader(body)), nil), 16, nil, false)
	stream, ok := es.(*chatStream)
	if !ok {
		t.Fatalf("stream type = %T, want *chatStream", es)
	}
	defer func() { _ = es.Close() }()
	var usageEvent *aipapi.Event
	for {
		ev, err := es.Recv(context.Background())
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("recv: %v", err)
		}
		if ev.Kind == aipapi.EventUsageDelta {
			captured := ev
			usageEvent = &captured
		}
	}
	if usageEvent == nil {
		t.Fatal("SSE stream emitted no usage event")
	}
	if usageEvent.UsagePresence.ReasoningTokens {
		t.Fatalf("fixture unexpectedly carries reasoning: %+v", usageEvent.UsagePresence)
	}
	stream.BindEconomicEvidence(coremetering.ObservationIdentity{StoreID: "store", BLegID: "b-leg"})
	observations := stream.DrainEconomicObservations()
	if len(observations) != 1 {
		t.Fatalf("observations = %d, want 1", len(observations))
	}
	ev := *usageEvent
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
		MappingRef:        "openai.chat.v2",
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
		{"CacheRead", lu.CacheRead, 200, true},
		// Absent reasoning: all 500 output tokens stay visible.
		{"OutputVisible", lu.OutputVisible, 500, true},
		{"Reasoning", lu.Reasoning, 0, false},
		{"TotalTokens", lu.TotalTokens, 1500, true},
		{"InputUncached", lu.InputUncached, 0, false},
		{"CacheWrite", lu.CacheWrite, 0, false},
	}
	for _, check := range checks {
		if check.got.Present != check.present || check.got.Value != check.want {
			t.Fatalf("%s = %+v, want value=%d present=%v", check.name, check.got, check.want, check.present)
		}
	}
	if !lu.InputSplitUnknown {
		t.Fatalf("InputSplitUnknown = false, want true (%+v)", lu)
	}
}
