package runtimebundle_test

import (
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
)

// allocBudgetBytesPerRequestByte is the steady-state marginal allocation
// budget from #2554 slice 1: at most 1.5 allocated bytes per request byte
// through the standard host. Measured steady state on the development host
// (BenchmarkMatchedCanonicalHost, 100 iterations, warmup excluded by the
// benchmark's own loop): ~0.84 B/B at 1 MiB before the retainedBody staging
// fix (#2554 slice 1: 876,371 B/op; ~0.78 B/B after) and ~0.31 B/B at 5 MiB
// (~0.29 B/B after). The 1.5 budget therefore carries generous
// headroom over measured steady state, so shared-host noise cannot flake it,
// while still forcing a failure if a future change grows marginal
// allocation back toward startup-dominated levels.
//
//nolint:paralleltest // runtime.MemStats TotalAlloc is process-wide; parallel tests would pollute the measurement
func TestMatchedCanonicalHostAllocBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("skipped in short mode (slow); run without -short for full coverage")
	}
	const budget = 1.5
	for _, tc := range []struct {
		name     string
		kib      int
		warmup   int
		measured int
	}{
		{name: "1MiB", kib: 1024, warmup: 3, measured: 20},
		{name: "5MiB", kib: 5120, warmup: 2, measured: 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host, upstreamCalls := matchedCanonicalHost(t, tc.kib)
			payload := matchedHostPayload(t, tc.kib<<10)
			serve := func() {
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/openresponses/v1/responses", strings.NewReader(payload))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				host.HTTPHandler().ServeHTTP(rec, req)
				if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "bench-ok") {
					t.Fatalf("unexpected result %d %s", rec.Code, rec.Body.String())
				}
			}
			// Warmup absorbs one-time slab/host allocations; the delta below
			// is marginal steady-state allocation on this one host instance.
			for range tc.warmup {
				serve()
			}
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			for range tc.measured {
				serve()
			}
			runtime.ReadMemStats(&after)
			if got, want := upstreamCalls.Load(), int64(tc.warmup+tc.measured); got != want {
				t.Fatalf("upstream calls=%d want %d", got, want)
			}
			allocated := after.TotalAlloc - before.TotalAlloc
			perByte := float64(allocated) / float64(tc.measured*len(payload))
			t.Logf("marginal alloc %.3f B/B (%d allocated over %d requests of %d bytes)", perByte, allocated, tc.measured, len(payload))
			if perByte > budget {
				t.Fatalf("marginal allocation %.3f B/B exceeds #2554 budget %.1f B/B", perByte, budget)
			}
		})
	}
}
