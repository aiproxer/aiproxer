package runtimebundle_test

import (
	"os/user"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/aiproxer/aiproxer/internal/infra/osidentity"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func prefixDecisions(t *testing.T, reg *prometheus.Registry) map[string]float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[string]float64)
	for _, family := range families {
		if !strings.HasPrefix(family.GetName(), "aip_prefix_reuse_") {
			continue
		}
		for _, metric := range family.Metric {
			if family.GetName() == "aip_prefix_reuse_decisions_total" {
				if len(metric.Label) != 1 || metric.Label[0].GetName() != "reason" {
					t.Fatalf("content-bearing diagnostic labels: %v", metric.Label)
				}
				reason := metric.Label[0].GetValue()
				if !slices.Contains(strings.Fields("lookup_hit lookup_miss budget evicted expired retired stale verified_resume decode_cold_start decode_resumed decode_mismatch decode_unsupported decode_error decode_lookup_miss decode_unverifiable decode_authority decode_unavailable decode_budget candidate_discarded published store_unsupported store_start_refused"), reason) {
					t.Fatalf("unbounded diagnostic classification: %q", reason)
				}
				out[reason] = metric.GetCounter().GetValue()
			} else {
				if len(metric.Label) != 0 {
					t.Fatalf("unexpected diagnostic labels: %v", metric.Label)
				}
				if h := metric.GetHistogram(); h != nil {
					out["probe_count"] = float64(h.GetSampleCount())
					out["probe_sum"] = h.GetSampleSum()
				} else {
					out[family.GetName()] = metric.GetGauge().GetValue()
				}
			}
		}
	}
	return out
}

func TestPrefixReuseHTTP_DiagnosticsReflectRealDecodeDecisions(t *testing.T) {
	var clockTicks atomic.Int64
	f := newPrefixHTTPFixture(t, prefixHTTPPolicy, func(f *prefixHTTPFixture) {
		f.cfg.Server.PrefixReuse.MaxEntries = 1
		f.cfg.Server.PrefixReuse.MemoryBudgetBytes = 4096
		// This test pins heap-retention refusal diagnostics; keep the fixture
		// on the heap path instead of the slab-backed default.
		f.cfg.Server.PrefixReuse.RetainedBudgetBytes = 0
		// The local-noop principal id is the OS username by default, and its
		// length is charged into every retained scope key. Pin it so the
		// tight byte budget above has the same margin on every platform.
		f.opts.Auth.OSIdentity = &osidentity.Provider{LookupCurrentUser: func() (*user.User, error) {
			return &user.User{Username: "fixture"}, nil
		}}
		f.cfg.Observability.Metrics.Enabled = true
		f.cfg.Observability.Metrics.Path = "/metrics"
		f.opts.Testing.Clock = func() time.Time {
			return time.Now().Add(time.Duration(clockTicks.Add(1)) * time.Microsecond)
		}
	})
	one := f.post(t, prefixHTTPSeed, nil)
	if one.Code != 200 {
		t.Fatalf("seed: %d", one.Code)
	}
	if got := prefixDecisions(t, f.ps.Metrics.Registry); got["decode_cold_start"] != 1 || got["decode_resumed"] != 0 || got["probe_count"] != 0 {
		t.Fatalf("cold start invented probe/resume or was not counted: %v", got)
	}
	for _, body := range []string{
		prefixHTTPResume,
		strings.Replace(prefixHTTPResume, "original", "private changed history", 1),
		strings.Replace(prefixHTTPResume, `"stream":true`, `"stream":true,"unknown_private_field":"private value"`, 1),
	} {
		if rec := f.post(t, body, one.Header()); rec.Code != 200 {
			t.Fatalf("ordinary fallback failed: %d %s", rec.Code, rec.Body.String())
		}
	}
	if rec := f.post(t, strings.Replace(prefixHTTPResume, `"role":"user"`, `"role":123`, 1), one.Header()); rec.Code != 400 {
		t.Fatalf("original codec failure lost: %d", rec.Code)
	}
	got := prefixDecisions(t, f.ps.Metrics.Registry)
	for reason, want := range map[string]float64{"decode_cold_start": 1, "decode_resumed": 1, "decode_mismatch": 1, "decode_unsupported": 1, "decode_error": 1, "lookup_hit": 3, "verified_resume": 1, "evicted": 2} {
		if got[reason] != want {
			t.Errorf("%s=%g want %g (all=%v)", reason, got[reason], want, got)
		}
	}
	if got["probe_count"] == 0 || got["probe_sum"] <= 0 {
		t.Fatalf("real probes require nonempty positive-duration samples: %v", got)
	}
	if len(f.calls) != 4 || aipapi.NormalizedItems(f.calls[1])[0].Content[0].Text != "original" || aipapi.NormalizedItems(f.calls[2])[0].Content[0].Text != "private changed history" {
		t.Fatal("diagnostics changed execution/fallback history")
	}
	if rec := f.post(t, strings.Replace(prefixHTTPSeed, "original", strings.Repeat("x", 8192), 1), one.Header()); rec.Code != 200 {
		t.Fatalf("heap refusal changed ordinary admission: %d", rec.Code)
	}
	got = prefixDecisions(t, f.ps.Metrics.Registry)
	if got["budget"] == 0 || got["aip_prefix_reuse_charged_entries"] != 1 || got["evicted"] != 2 || got["aip_prefix_reuse_charged_bytes"] <= 0 || len(f.calls) != 5 || len(aipapi.NormalizedItems(f.calls[4])[0].Content[0].Text) != 8192 {
		t.Fatalf("heap refusal was hidden, leaked or changed current content: %v", got)
	}
}
