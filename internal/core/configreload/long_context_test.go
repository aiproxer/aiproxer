package configreload_test

import (
	"errors"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/configreload"
)

func TestLongContextRulesRequireRestart(t *testing.T) {
	active, candidate := collapseBase(), collapseBase()
	rules := []config.LongContextRule{{
		ID: "api-rule", Backend: "api", Model: "mock-model", Tokens: 100, Boundary: config.LongContextAbove,
		Source: config.LongContextSource{URL: "https://example.com/pricing", RetrievedOn: "2026-11-20", EffectiveModel: "mock-model"},
	}}
	active.Observability.Metrics.LongContext.Rules = rules
	candidate.Observability.Metrics.LongContext.Rules = append([]config.LongContextRule(nil), rules...)
	if _, err := configreload.Classify(active, candidate); err != nil {
		t.Fatalf("unchanged rules: %v", err)
	}
	candidate.Observability.Metrics.LongContext.Rules[0].Tokens++
	_, err := configreload.Classify(active, candidate)
	var restart *configreload.RestartRequiredError
	if !errors.As(err, &restart) || !containsPath(restart.RestartRequiredFields, "observability.metrics.long_context") {
		t.Fatalf("changed rule should require restart, got %v", err)
	}
}
