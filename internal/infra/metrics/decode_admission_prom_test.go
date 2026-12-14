package metrics

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

func TestDecodeAdmissionProm_pullsStatsSource(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	m := RegisterDecodeAdmissionProm(reg)
	if m == nil {
		t.Fatal("expected DecodeAdmissionProm")
	}
	m.SetStatsSource(func() DecodeAdmissionStats {
		return DecodeAdmissionStats{
			Inflight:           3,
			Waiters:            7,
			QueuedAcquires:     11,
			QueueFullRejects:   2,
			WaitTimeoutRejects: 5,
			SaturatedRejects:   1,
			CanceledWaits:      4,
			TotalWaitNanos:     2_000_000_000,
		}
	})

	want := map[string]float64{
		"aip_decode_admission_waiters":                    7,
		"aip_decode_admission_inflight":                   3,
		"aip_decode_admission_queued_acquires_total":      11,
		"aip_decode_admission_queue_full_rejects_total":   2,
		"aip_decode_admission_wait_timeout_rejects_total": 5,
		"aip_decode_admission_saturated_rejects_total":    1,
		"aip_decode_admission_canceled_waits_total":       4,
		"aip_decode_admission_wait_seconds_total":         2,
	}
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, f := range families {
		w, ok := want[f.GetName()]
		if !ok {
			continue
		}
		seen[f.GetName()] = true
		if len(f.GetMetric()) != 1 {
			t.Fatalf("%s series=%d, want exactly 1 unlabeled series", f.GetName(), len(f.GetMetric()))
		}
		metric := f.GetMetric()[0]
		var got float64
		switch {
		case metric.GetGauge() != nil:
			got = metric.GetGauge().GetValue()
		case metric.GetCounter() != nil:
			got = metric.GetCounter().GetValue()
		default:
			t.Fatalf("%s has neither gauge nor counter value", f.GetName())
		}
		if got != w {
			t.Fatalf("%s = %v, want %v", f.GetName(), got, w)
		}
	}
	for name := range want {
		if !seen[name] {
			t.Fatalf("missing series %s", name)
		}
	}
}

func TestDecodeAdmissionProm_noSourceReportsZeros(t *testing.T) {
	t.Parallel()

	b := NewBundle(nil, nil, nil)
	if b == nil || b.DecodeAdmission == nil {
		t.Fatal("metrics.Bundle must own DecodeAdmissionProm")
	}
	b.DecodeAdmission.SetStatsSource(nil)
	if got := b.DecodeAdmission.stats(); got != (DecodeAdmissionStats{}) {
		t.Fatalf("stats without source = %+v, want zeros", got)
	}
	var nilProm *DecodeAdmissionProm
	nilProm.SetStatsSource(func() DecodeAdmissionStats { return DecodeAdmissionStats{Waiters: 1} })
	if got := nilProm.stats(); got != (DecodeAdmissionStats{}) {
		t.Fatalf("nil prom stats = %+v, want zeros", got)
	}
}
