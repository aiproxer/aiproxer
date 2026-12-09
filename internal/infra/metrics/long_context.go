package metrics

import (
	"context"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/usage"
	"github.com/prometheus/client_golang/prometheus"
)

type longContextObserver struct {
	rules   map[[2]string]config.LongContextRule
	samples *prometheus.CounterVec
}

// NewLongContextObserver snapshots validated operator rules into a process-owned observer.
func NewLongContextObserver(reg prometheus.Registerer, rules []config.LongContextRule) usage.Observer {
	if len(rules) == 0 {
		return nil
	}
	o := &longContextObserver{
		rules: make(map[[2]string]config.LongContextRule, len(rules)),
		samples: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "aip_long_context_samples_total",
			Help: "Provider usage sample outcomes against operator-declared long-context rules.",
		}, []string{"rule", "outcome", "reason"}),
	}
	for _, rule := range rules {
		o.rules[[2]string{rule.Backend, rule.Model}] = rule
	}
	reg.MustRegister(o.samples)
	return o
}

func (o *longContextObserver) OnUsage(_ context.Context, ev usage.Event) error {
	rule, found := o.rules[[2]string{ev.BackendID, ev.Model}]
	outcome, reason := "skipped", "no_rule"
	if found {
		tokens, valid := normalizedPromptTokens(ev)
		switch {
		case !valid:
			reason = "incomplete_usage"
		case tokens == rule.Tokens && rule.Boundary == config.LongContextAmbiguous:
			reason = "ambiguous_boundary"
		case tokens > rule.Tokens || (tokens == rule.Tokens && rule.Boundary == config.LongContextAtOrAbove):
			outcome, reason = "above", ""
		case tokens >= rule.Tokens-rule.Tokens/10:
			outcome, reason = "near", ""
		default:
			reason = "below_window"
		}
	}
	o.samples.WithLabelValues(rule.ID, outcome, reason).Inc()
	return nil
}
