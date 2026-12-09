package metrics

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/usage"
	"github.com/prometheus/client_golang/prometheus"
)

func TestLongContextOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name                string
		boundary            config.LongContextBoundary
		tokens              int
		edit                func(*usage.Event)
		outcome, reason, id string
	}{
		{"strict below", config.LongContextAbove, 99, nil, "near", "", "api-rule"},
		{"strict equal", config.LongContextAbove, 100, nil, "near", "", "api-rule"},
		{"strict above", config.LongContextAbove, 101, nil, "above", "", "api-rule"},
		{"inclusive below", config.LongContextAtOrAbove, 99, nil, "near", "", "api-rule"},
		{"inclusive equal", config.LongContextAtOrAbove, 100, nil, "above", "", "api-rule"},
		{"inclusive above", config.LongContextAtOrAbove, 101, nil, "above", "", "api-rule"},
		{"ambiguous equal", config.LongContextAmbiguous, 100, nil, "skipped", "ambiguous_boundary", "api-rule"},
		{"ambiguous above", config.LongContextAmbiguous, 101, nil, "above", "", "api-rule"},
		{"far below despite output", config.LongContextAbove, 89, nil, "skipped", "below_window", "api-rule"},
		{"subscription", config.LongContextAbove, 101, func(e *usage.Event) { e.BackendID = "subscription" }, "skipped", "no_rule", ""},
		{"compatible", config.LongContextAbove, 101, func(e *usage.Event) { e.BackendID = "compatible" }, "skipped", "no_rule", ""},
		{"different model", config.LongContextAbove, 101, func(e *usage.Event) { e.Model = "private-model-suffix" }, "skipped", "no_rule", ""},
		{"estimated", config.LongContextAbove, 101, func(e *usage.Event) { e.Authority = "" }, "skipped", "incomplete_usage", "api-rule"},
		{"missing exclusive write", config.LongContextAbove, 101, func(e *usage.Event) { e.Presence.CacheWriteTokens = false }, "skipped", "incomplete_usage", "api-rule"},
		{"inclusive cache counted once", config.LongContextAbove, 100, func(e *usage.Event) {
			e.InputTokens = 100
			e.InputTokensExcludeCacheRead = false
			e.InputTokensExcludeCacheWrite = false
		}, "near", "", "api-rule"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := prometheus.NewRegistry()
			obs := NewLongContextObserver(reg, []config.LongContextRule{{ID: "api-rule", Backend: "api", Model: "private-model", Tokens: 100, Boundary: tc.boundary}})
			ev := usage.Event{
				BackendID: "api", Model: "private-model", InputTokens: tc.tokens - 30, CacheReadTokens: 20, CacheWriteTokens: 10, OutputTokens: 1000, TotalTokens: 1000 + tc.tokens,
				InputTokensExcludeCacheRead: true, InputTokensExcludeCacheWrite: true,
				Presence: aipapi.UsagePresence{InputTokens: true, CacheReadTokens: true, CacheWriteTokens: true, OutputTokens: true, TotalTokens: true}, Plane: aipapi.UsagePlaneProviderBillable, Source: aipapi.UsageSourceProviderReported, Authority: aipapi.UsageAuthorityAuthoritative,
			}
			if tc.edit != nil {
				tc.edit(&ev)
			}
			for range 2 {
				if err := obs.OnUsage(t.Context(), ev); err != nil {
					t.Fatal(err)
				}
			}
			families, err := reg.Gather()
			if err != nil {
				t.Fatal(err)
			}
			if len(families) != 1 || len(families[0].Metric) != 1 {
				t.Fatalf("expected one series, got %v", families)
			}
			metric := families[0].Metric[0]
			labels := map[string]string{}
			for _, l := range metric.Label {
				labels[l.GetName()] = l.GetValue()
			}
			if len(labels) != 3 || labels["rule"] != tc.id || labels["outcome"] != tc.outcome || labels["reason"] != tc.reason || metric.Counter.GetValue() != 2 {
				t.Fatalf("unexpected series: %v", metric)
			}
		})
	}
	if obs := NewLongContextObserver(prometheus.NewRegistry(), nil); obs != nil {
		t.Fatal("empty rule set should not attach an observer")
	}
}
