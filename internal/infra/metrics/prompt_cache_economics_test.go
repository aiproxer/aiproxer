package metrics

import (
	"fmt"
	"log/slog"
	"strconv"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/usage"
	"github.com/prometheus/client_golang/prometheus"
)

func cacheEconomicsSample(seq uint64, prompt, read, write int) usage.Event {
	return reportedCacheUsage(usage.Event{
		SessionID: "session", BackendID: "backend", Model: "model", PrincipalID: "principal",
		BLegID: strconv.FormatUint(seq, 10), PromptCacheLaunchSeq: seq, PromptCacheFirstSequentialAttempt: true,
		InputTokens: prompt, CacheReadTokens: read, CacheWriteTokens: write,
		CacheIdentityDigest: [32]byte{1}, ProviderAccountDigest: [32]byte{2}, SystemPromptDigest: [32]byte{3},
	})
}

func TestPromptCacheEconomics_RequiresComparableAuthoritativeEvidence(t *testing.T) {
	warm := cacheEconomicsSample(1, 100000, 99000, 0)
	loss := cacheEconomicsSample(2, 100000, 94000, 0)
	lossAgain := cacheEconomicsSample(3, 100000, 94000, 0)
	lossAfterRecovery := cacheEconomicsSample(5, 100000, 94000, 0)
	recovery := cacheEconomicsSample(4, 100000, 99000, 0)
	write := cacheEconomicsSample(2, 100000, 2000, 97000)
	noWriteEvidence := loss
	noWriteEvidence.Presence.CacheWriteTokens = false
	turned := loss
	turned.ProviderAccountDigest = [32]byte{9}
	compacted := loss
	compacted.StructuralCause = string(CollapseCauseCompaction)
	other := loss
	other.SessionID = "other"
	otherPrincipal := loss
	otherPrincipal.PrincipalID = "other-principal"
	unknown := loss
	unknown.ProviderAccountDigest = [32]byte{}
	alternate := loss
	alternate.PromptCacheFirstSequentialAttempt = false
	stale := loss
	stale.RecordedAt = time.Unix(500, 0)
	for _, tc := range []struct {
		name           string
		samples        []usage.Event
		partial, large float64
	}{
		{"absolute loss", []usage.Event{warm, loss, loss, lossAgain}, 1, 0},
		{"ordinary growth", []usage.Event{warm, cacheEconomicsSample(2, 105000, 99000, 0)}, 0, 0},
		{"read growth", []usage.Event{warm, cacheEconomicsSample(2, 105000, 100000, 0)}, 0, 0},
		{"out of order", []usage.Event{recovery, loss}, 0, 0},
		{"recovery rearms", []usage.Event{warm, loss, lossAgain, recovery, lossAfterRecovery}, 2, 0},
		{"new session write", []usage.Event{write}, 0, 0},
		{"single large write", []usage.Event{warm, write, write}, 0, 1},
		{"missing write", []usage.Event{warm, noWriteEvidence}, 1, 0},
		{"account change", []usage.Event{warm, turned}, 0, 0},
		{"unknown account", []usage.Event{warm, unknown}, 0, 0},
		{"compaction", []usage.Event{warm, compacted}, 0, 0},
		{"alternate attempt", []usage.Event{warm, alternate}, 0, 0},
		{"input shrinks", []usage.Event{warm, cacheEconomicsSample(2, 98000, 94000, 0)}, 0, 0},
		{"different session", []usage.Event{warm, other}, 0, 0},
		{"different principal", []usage.Event{warm, otherPrincipal}, 0, 0},
		{"expired reference", []usage.Event{warm, stale}, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := prometheus.NewRegistry()
			now := time.Unix(1, 0)
			d := NewPromptCacheCollapseWithSettings(RegisterPromptCacheCollapseProm(reg), nil, func() time.Time { return now }, PromptCacheCollapseSettings{ColdRatio: 0.1, EconomicsEnabled: true})
			for _, ev := range tc.samples {
				if !ev.RecordedAt.IsZero() {
					now = ev.RecordedAt
				}
				if err := d.OnUsage(t.Context(), ev); err != nil {
					t.Fatal(err)
				}
			}
			if got := cacheEconomicsCount(t, reg, "suspected_partial_cache_regression"); got != tc.partial {
				t.Errorf("partial events = %v, want %v", got, tc.partial)
			}
			if got := cacheEconomicsCount(t, reg, "large_cache_write_event"); got != tc.large {
				t.Errorf("large write events = %v, want %v", got, tc.large)
			}
		})
	}
}

func TestPromptCacheEconomics_GenerationsCannotCrossCompare(t *testing.T) {
	reg := prometheus.NewRegistry()
	d := NewPromptCacheCollapseWithSettings(RegisterPromptCacheCollapseProm(reg), nil, nil, PromptCacheCollapseSettings{EconomicsEnabled: true})
	old, active := d.GenerationObserver(), d.GenerationObserver()
	for _, sample := range []struct {
		from usage.Observer
		ev   usage.Event
	}{
		{old, cacheEconomicsSample(1, 100000, 99000, 0)},
		{active, cacheEconomicsSample(3, 100000, 94000, 0)},
		{old, cacheEconomicsSample(2, 100000, 99000, 0)},
		{active, cacheEconomicsSample(4, 100000, 94000, 0)},
	} {
		if err := sample.from.OnUsage(t.Context(), sample.ev); err != nil {
			t.Fatal(err)
		}
	}
	if got := cacheEconomicsCount(t, reg, "suspected_partial_cache_regression"); got != 0 {
		t.Fatalf("trips=%v across overlapping generations", got)
	}
}

func TestPromptCacheEconomics_OptInAndEvidenceCounter(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			reg := prometheus.NewRegistry()
			d := NewPromptCacheCollapseWithSettings(RegisterPromptCacheCollapseProm(reg), nil, nil, PromptCacheCollapseSettings{EconomicsEnabled: enabled})
			warm := cacheEconomicsSample(1, 100000, 99000, 0)
			unknown := cacheEconomicsSample(2, 100000, 0, 0)
			unknown.Presence.CacheReadTokens = false
			for _, ev := range []usage.Event{warm, warm, unknown} {
				if err := d.OnUsage(t.Context(), ev); err != nil {
					t.Fatal(err)
				}
			}
			var want float64
			if enabled {
				want = 1
			}
			for _, outcome := range []string{"eligible_sample", "incomplete_or_invalid_usage"} {
				if got := cacheEconomicsCount(t, reg, outcome); got != want {
					t.Errorf("%s=%v, want %v", outcome, got, want)
				}
			}
		})
	}
}

func cacheEconomicsCount(t *testing.T, reg *prometheus.Registry, outcome string) float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() == "aip_prompt_cache_economics_total" {
			for _, m := range f.GetMetric() {
				if labels := m.GetLabel(); len(labels) == 1 && labels[0].GetValue() == outcome {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

func BenchmarkPromptCacheEconomics_UsageChain(b *testing.B) {
	for _, enabled := range []bool{false, true} {
		b.Run(fmt.Sprint(enabled), func(b *testing.B) {
			reg := prometheus.NewRegistry()
			d := NewPromptCacheCollapseWithSettings(RegisterPromptCacheCollapseProm(reg), slog.New(slog.DiscardHandler), nil, PromptCacheCollapseSettings{EconomicsEnabled: enabled})
			churn := NewPromptCacheWriteChurn(RegisterPromptCacheWriteChurnProm(reg), nil, nil)
			obs := usage.ChainObservers(d.GenerationObserver(), churn)
			var legs [128]string
			for i := range legs {
				legs[i] = strconv.Itoa(i)
			}
			ev := cacheEconomicsSample(1, 100000, 99000, 0)
			b.ReportAllocs()
			for b.Loop() {
				ev.PromptCacheLaunchSeq++
				ev.BLegID = legs[ev.PromptCacheLaunchSeq%uint64(len(legs))]
				if err := obs.OnUsage(b.Context(), ev); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
