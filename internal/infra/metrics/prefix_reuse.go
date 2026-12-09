package metrics

import (
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	"github.com/prometheus/client_golang/prometheus"
)

// RegisterPrefixReuse borrows only the process budget, never a generation store.
// Called once during unpublished process construction, not candidate compilation.
func (b *Bundle) RegisterPrefixReuse(budget *prefixreuse.Budget) {
	for d := prefixreuse.Decision(0); d < prefixreuse.DecisionLimit; d++ {
		b.Registry.MustRegister(prometheus.NewCounterFunc(prometheus.CounterOpts{
			Namespace: namespace, Name: "prefix_reuse_decisions_total",
			Help:        "Content-free prefix decisions. Decode reasons partition enabled HTTP decode opportunities; lookup hits are not codec resumes.",
			ConstLabels: prometheus.Labels{"reason": d.String()},
		}, func() float64 { return float64(budget.DecisionCount(d)) }))
	}
	b.Registry.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Namespace: namespace, Name: "prefix_reuse_charged_bytes",
		Help: "Process prefix heap charges, including staged and retired-but-pinned generations.",
	}, func() float64 { return float64(budget.Stats().Bytes) }))
	b.Registry.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Namespace: namespace, Name: "prefix_reuse_charged_entries",
		Help: "Process prefix entry charges, including staging and pins.",
	}, func() float64 { return float64(budget.Stats().Entries) }))
	b.PrefixReuseProbe = prometheus.NewHistogram(prometheus.HistogramOpts{
		Namespace: namespace, Name: "prefix_reuse_probe_seconds",
		Help:    "Wall seconds per bound no-touch ScopeProbe callback, including current generation/request checks, authority reads and scope serialization; excludes store locking, equality and decode. Require nonzero count for latency claims.",
		Buckets: []float64{0.00001, 0.000025, 0.00005, 0.0001, 0.0002, 0.0003, 0.0004, 0.0005, 0.00075, 0.001, 0.0025, 0.005, 0.01},
	})
	b.Registry.MustRegister(b.PrefixReuseProbe)
}
