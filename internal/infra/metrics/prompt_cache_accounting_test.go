package metrics

import (
	"math"
	"strconv"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/usage"
	"github.com/prometheus/client_golang/prometheus"
)

func reportedCacheUsage(ev usage.Event) usage.Event {
	ev.Plane, ev.Source, ev.Authority = aipapi.UsagePlaneProviderBillable, aipapi.UsageSourceProviderReported, aipapi.UsageAuthorityAuthoritative
	ev.Presence = aipapi.UsagePresence{InputTokens: true, CacheReadTokens: true, CacheWriteTokens: true}
	return ev
}

func TestNormalizedPromptTokens(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		input, read, write          int
		excludesRead, excludesWrite bool
		want                        int
	}{
		{"OpenAI inclusive", 100000, 99000, 0, false, false, 100000},
		{"Gemini inclusive", 100000, 99000, 0, false, false, 100000},
		{"Anthropic exclusive", 1000, 99000, 0, true, true, 100000},
		{"Bedrock exclusive", 1000, 99000, 0, true, true, 100000},
		{"initial exclusive write", 1000, 0, 99000, true, true, 100000},
		{"inclusive write", 100000, 0, 99000, false, false, 100000},
		{"mixed", 94000, 94000, 6000, false, true, 100000},
		{"impossible inclusive subsets", 100, 90, 20, false, false, 0},
		{"overflow", math.MaxInt, 1, 0, true, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ev := reportedCacheUsage(usage.Event{
				InputTokens: tc.input, CacheReadTokens: tc.read, CacheWriteTokens: tc.write,
				InputTokensExcludeCacheRead: tc.excludesRead, InputTokensExcludeCacheWrite: tc.excludesWrite,
				OutputTokens: 3000, ReasoningTokens: 200, TotalTokens: 104000,
			})
			got, ok := normalizedPromptTokens(ev)
			if got != tc.want || ok != (tc.want != 0) {
				t.Fatalf("prompt=(%d,%v), want %d", got, ok, tc.want)
			}
		})
	}
}

func TestPromptCacheCollapse_UnknownEvidenceDoesNotConsumeLeg(t *testing.T) {
	reg := prometheus.NewRegistry()
	d := NewPromptCacheCollapse(RegisterPromptCacheCollapseProm(reg), nil, nil)
	warm := reportedCacheUsage(usage.Event{SessionID: "session", BackendID: "backend", Model: "model", ALegID: "warm", BLegID: "warm", AttemptSeq: 1, InputTokens: 1000, CacheReadTokens: 99000, InputTokensExcludeCacheRead: true, InputTokensExcludeCacheWrite: true})
	incomplete := warm
	incomplete.Presence.CacheWriteTokens = false
	if err := d.OnUsage(t.Context(), incomplete); err != nil {
		t.Fatal(err)
	}
	if err := d.OnUsage(t.Context(), warm); err != nil {
		t.Fatal(err)
	}
	cold := warm
	cold.InputTokens, cold.CacheReadTokens = 100000, 0
	for i := range 5 {
		cold.ALegID, cold.BLegID = strconv.Itoa(i), strconv.Itoa(i)
		missing := cold
		missing.Presence.CacheReadTokens = false
		estimated := cold
		estimated.Authority = aipapi.UsageAuthorityEstimated
		for _, invalid := range []usage.Event{missing, estimated} {
			if err := d.OnUsage(t.Context(), invalid); err != nil {
				t.Fatal(err)
			}
		}
	}
	if got := collapseCount(t, reg); got != 0 {
		t.Fatalf("trips=%v without confirmed cache misses", got)
	}
	for i := range 5 {
		cold.ALegID, cold.BLegID = strconv.Itoa(i), strconv.Itoa(i)
		if err := d.OnUsage(t.Context(), cold); err != nil {
			t.Fatal(err)
		}
	}
	if got := collapseCount(t, reg); got != 1 {
		t.Fatalf("trips=%v, want 1 after valid samples on those same legs", got)
	}
}

func TestPromptCacheCollapse_InclusiveProviderEstablishesHealthyBaseline(t *testing.T) {
	reg := prometheus.NewRegistry()
	d := NewPromptCacheCollapse(RegisterPromptCacheCollapseProm(reg), nil, nil)
	sample := usage.Event{SessionID: "session", BackendID: "backend", Model: "model", ALegID: "warm", BLegID: "warm", AttemptSeq: 1, InputTokens: 100000, CacheReadTokens: 99000}
	observeCache(t, d, sample)
	sample.CacheReadTokens = 0
	for i := range 5 {
		sample.ALegID, sample.BLegID = strconv.Itoa(i), strconv.Itoa(i)
		observeCache(t, d, sample)
	}
	if got := collapseCount(t, reg); got != 1 {
		t.Fatalf("trips=%v, want 1 after five cold legs following a 99%% read", got)
	}
}

func TestPromptCacheWriteChurn_WriteShareUsesWholePrompt(t *testing.T) {
	reg := prometheus.NewRegistry()
	d := NewPromptCacheWriteChurn(RegisterPromptCacheWriteChurnProm(reg), nil, nil)
	sample := usage.Event{SessionID: "session", BackendID: "backend", Model: "model", InputTokens: 100000, CacheReadTokens: 5000, CacheWriteTokens: 51000}
	for i := range 3 {
		sample.BLegID = strconv.Itoa(i)
		observeChurn(t, d, sample)
	}
	if got := churnCount(t, reg); got != 1 {
		t.Fatalf("trips=%v, want 1 after three 51%% writes with low reads", got)
	}
}
