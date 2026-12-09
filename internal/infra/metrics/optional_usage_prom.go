package metrics

import "github.com/prometheus/client_golang/prometheus"

// RegisterOptionalUsageLossProm registers the process counter for fixed
// unattempted-loss reasons from the optional usage reporter.
func RegisterOptionalUsageLossProm(reg prometheus.Registerer) (func(string, uint64), error) {
	loss := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "aip_optional_usage_unattempted_loss_total",
		Help: "Optional observed-usage events dropped without an append attempt.",
	}, []string{"reason"})
	if err := reg.Register(loss); err != nil {
		return nil, err
	}
	return func(reason string, n uint64) {
		loss.WithLabelValues(reason).Add(float64(n))
	}, nil
}
