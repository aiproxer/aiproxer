package metrics

import (
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
)

// DecodeAdmissionStats is the pull snapshot behind the decode-admission
// series. The composition root adapts the process limiter's counters into
// this shape; the metrics package never imports the limiter itself.
type DecodeAdmissionStats struct {
	Inflight           int64
	Waiters            int64
	QueuedAcquires     int64
	QueueFullRejects   int64
	WaitTimeoutRejects int64
	SaturatedRejects   int64
	CanceledWaits      int64
	TotalWaitNanos     int64
}

// DecodeAdmissionProm exposes the process decode limiter's bounded queue
// counters (issue #3126). All series are pull-based GaugeFunc/CounterFunc
// over the installed stats source, so cardinality is fixed: no labels.
type DecodeAdmissionProm struct {
	source atomic.Value // func() DecodeAdmissionStats

	waiters            prometheus.GaugeFunc
	inflight           prometheus.GaugeFunc
	queuedAcquires     prometheus.CounterFunc
	queueFullRejects   prometheus.CounterFunc
	waitTimeoutRejects prometheus.CounterFunc
	saturatedRejects   prometheus.CounterFunc
	canceledWaits      prometheus.CounterFunc
	waitSecondsTotal   prometheus.CounterFunc
}

// RegisterDecodeAdmissionProm registers the fixed decode-admission series on reg.
func RegisterDecodeAdmissionProm(reg prometheus.Registerer) *DecodeAdmissionProm {
	m := &DecodeAdmissionProm{}
	m.waiters = prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "decode_admission_waiters",
		Help:      "Requests currently waiting for an active decode slot.",
	}, func() float64 { return float64(m.stats().Waiters) })
	m.inflight = prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "decode_admission_inflight",
		Help:      "Requests currently holding an active decode slot.",
	}, func() float64 { return float64(m.stats().Inflight) })
	m.queuedAcquires = prometheus.NewCounterFunc(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "decode_admission_queued_acquires_total",
		Help:      "Decode admissions that had to wait for an active slot.",
	}, func() float64 { return float64(m.stats().QueuedAcquires) })
	m.queueFullRejects = prometheus.NewCounterFunc(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "decode_admission_queue_full_rejects_total",
		Help:      "Decode admissions rejected because the bounded queue was full (429).",
	}, func() float64 { return float64(m.stats().QueueFullRejects) })
	m.waitTimeoutRejects = prometheus.NewCounterFunc(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "decode_admission_wait_timeout_rejects_total",
		Help:      "Decode admissions rejected after waiting past the queue deadline (429).",
	}, func() float64 { return float64(m.stats().WaitTimeoutRejects) })
	m.saturatedRejects = prometheus.NewCounterFunc(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "decode_admission_saturated_rejects_total",
		Help:      "Decode admissions granted a slot but rejected by the byte budget (429).",
	}, func() float64 { return float64(m.stats().SaturatedRejects) })
	m.canceledWaits = prometheus.NewCounterFunc(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "decode_admission_canceled_waits_total",
		Help:      "Queued decode admissions abandoned by request cancellation (503).",
	}, func() float64 { return float64(m.stats().CanceledWaits) })
	m.waitSecondsTotal = prometheus.NewCounterFunc(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "decode_admission_wait_seconds_total",
		Help:      "Cumulative seconds requests spent waiting for an active decode slot.",
	}, func() float64 { return float64(m.stats().TotalWaitNanos) / 1e9 })
	reg.MustRegister(m.waiters, m.inflight, m.queuedAcquires, m.queueFullRejects,
		m.waitTimeoutRejects, m.saturatedRejects, m.canceledWaits, m.waitSecondsTotal)
	return m
}

// SetStatsSource installs the limiter stats pull function. Nil-safe; a nil
// source reports zeros.
func (m *DecodeAdmissionProm) SetStatsSource(fn func() DecodeAdmissionStats) {
	if m == nil || fn == nil {
		return
	}
	m.source.Store(fn)
}

func (m *DecodeAdmissionProm) stats() DecodeAdmissionStats {
	if m == nil {
		return DecodeAdmissionStats{}
	}
	fn, _ := m.source.Load().(func() DecodeAdmissionStats)
	if fn == nil {
		return DecodeAdmissionStats{}
	}
	return fn()
}
