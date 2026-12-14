//go:build productsmoke

package productsmoke

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/testkit/capacity"
)

func TestParseCapacityPprof(t *testing.T) {
	t.Parallel()
	body := strings.Join([]string{
		"heap profile: 1: 2 [3: 4] @ heap/1048576",
		"",
		"# runtime.MemStats",
		"# Alloc = 12",
		"# TotalAlloc = 4096",
		"# Sys = 8192",
		"# NumGC = 7",
		"# GCCPUFraction = 0.125",
		"",
	}, "\n")
	snapshot, err := parseCapacityPprof(strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if !snapshot.OK || snapshot.TotalAllocBytes != 4096 || snapshot.GCs != 7 {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	if _, err := parseCapacityPprof(strings.NewReader("no memstats")); err == nil {
		t.Fatal("missing runtime.MemStats block was accepted")
	}
}

func TestComputeCapacityKPICold(t *testing.T) {
	t.Parallel()
	plan := capacity.MinimalCapacityPlan()
	plan.Workload = capacity.CapacityWorkloadCold
	plan.Normalize()
	result := capacity.CapacityTierResult{
		Concurrency:           8,
		Requests:              11,
		Completed:             10,
		CompletedRequestBytes: 10 << 20,
		AchievedConcurrency:   8,
	}
	proxy := map[capacitySampleKey]capacityControlSample{
		{Worker: 0, Seq: 0}: {TTFT: int64(200 * time.Millisecond), RequestSize: 100, Shape: "typical", Turn: 0},
		{Worker: 1, Seq: 0}: {TTFT: int64(300 * time.Millisecond), RequestSize: 100, Shape: "typical", Turn: 0},
		{Worker: 2, Seq: 0}: {TTFT: int64(400 * time.Millisecond), RequestSize: 100, Shape: "typical", Turn: 0},
	}
	control := map[capacitySampleKey]capacityControlSample{
		{Worker: 0, Seq: 0}: {TTFT: int64(100 * time.Millisecond), RequestSize: 100, Shape: "typical", Turn: 0},
		{Worker: 1, Seq: 0}: {TTFT: int64(150 * time.Millisecond), RequestSize: 100, Shape: "typical", Turn: 0},
		{Worker: 2, Seq: 0}: {TTFT: int64(250 * time.Millisecond), RequestSize: 100, Shape: "typical", Turn: 0},
	}
	kpi := computeCapacityKPI(&plan, result, capacityKPIInputs{
		CPUStart:   1,
		CPUEnd:     2,
		CPUOK:      true,
		PprofStart: capacityPprofSnapshot{TotalAllocBytes: 1000, GCs: 1, OK: true},
		PprofEnd:   capacityPprofSnapshot{TotalAllocBytes: 11000, GCs: 3, OK: true},
		ProxyTTFT:  proxy, ControlTTFT: control,
	})
	if kpi.CPUmsPerRequest == nil || *kpi.CPUmsPerRequest != 100 {
		t.Fatalf("cpu_ms_per_request = %v, want 100", kpi.CPUmsPerRequest)
	}
	if kpi.CPUmsPerTurn != nil {
		t.Fatalf("cold cpu_ms_per_turn = %v, want missing", *kpi.CPUmsPerTurn)
	}
	if kpi.RequestMiBPerCPUSecond == nil || *kpi.RequestMiBPerCPUSecond != 10 {
		t.Fatalf("request_mib_per_cpu_second = %v, want 10", kpi.RequestMiBPerCPUSecond)
	}
	if kpi.AllocBytesDelta == nil || *kpi.AllocBytesDelta != 10000 {
		t.Fatalf("alloc delta = %v", kpi.AllocBytesDelta)
	}
	if kpi.AllocBytesPerRequestByte == nil || *kpi.AllocBytesPerRequestByte <= 0 {
		t.Fatalf("alloc per request byte = %v", kpi.AllocBytesPerRequestByte)
	}
	if kpi.GCCPUSecondsDelta != nil || kpi.GCCPUFraction != nil {
		t.Fatalf("GC CPU unavailable, got %+v", kpi)
	}
	if kpi.ProxyAddedTTFTPairs != 3 || kpi.ProxyAddedTTFTP50 == nil || kpi.ProxyAddedTTFTP99 == nil {
		t.Fatalf("paired TTFT KPI = %+v", kpi)
	}
	if *kpi.ProxyAddedTTFTP50 != 150 {
		t.Fatalf("proxy-added TTFT p50 = %v, want 150", *kpi.ProxyAddedTTFTP50)
	}
}

func TestCapacityGCCPUUsesBusyRuntimeClasses(t *testing.T) {
	t.Parallel()
	startGC, endGC := 10.0, 12.0
	startTotal, endTotal := 100.0, 140.0
	startIdle, endIdle := 40.0, 70.0
	start := &capacityRuntimeCPU{GC: &startGC, Total: &startTotal, Idle: &startIdle}
	end := &capacityRuntimeCPU{GC: &endGC, Total: &endTotal, Idle: &endIdle}
	gc, fraction, ok := capacityGCCPU(start, end)
	if !ok || gc != 2 || fraction != 0.2 {
		t.Fatalf("GC seconds=%v fraction=%v valid=%v", gc, fraction, ok)
	}
	if _, _, ok := capacityGCCPU(end, start); ok {
		t.Fatal("regressing counters accepted")
	}
	if _, _, ok := capacityGCCPU(start, &capacityRuntimeCPU{}); ok {
		t.Fatal("missing counters accepted")
	}
}

func TestComputeCapacityKPIMissingIsNotZero(t *testing.T) {
	t.Parallel()
	plan := capacity.MinimalCapacityPlan()
	plan.Normalize()
	kpi := computeCapacityKPI(&plan, capacity.CapacityTierResult{Concurrency: 1}, capacityKPIInputs{})
	if kpi.CPUmsPerRequest != nil || kpi.RequestMiBPerCPUSecond != nil || kpi.AllocBytesPerRequestByte != nil ||
		kpi.GCCPUFraction != nil || kpi.ProxyAddedTTFTP50 != nil || kpi.ProxyAddedTTFTP99 != nil {
		t.Fatalf("missing metrics were reported as values: %+v", kpi)
	}
	if len(kpi.Notes) < 3 {
		t.Fatalf("missing metrics have no explanation: %+v", kpi.Notes)
	}
}

func TestComputeCapacityKPISessionTurn(t *testing.T) {
	t.Parallel()
	plan := sessionTestPlan("openai-legacy")
	result := capacity.CapacityTierResult{Concurrency: 1, Completed: 2, CompletedRequestBytes: 2 << 20}
	kpi := computeCapacityKPI(plan, result, capacityKPIInputs{CPUStart: 0, CPUEnd: 2, CPUOK: true})
	if kpi.CPUmsPerTurn == nil || kpi.CPUmsPerRequest == nil || *kpi.CPUmsPerTurn != *kpi.CPUmsPerRequest {
		t.Fatalf("session CPU KPIs = per-request %v per-turn %v", kpi.CPUmsPerRequest, kpi.CPUmsPerTurn)
	}
}

func TestCapacityPairedTTFTRejectsDimensionMismatch(t *testing.T) {
	t.Parallel()
	proxy := map[capacitySampleKey]capacityControlSample{
		{Worker: 0, Seq: 0}: {TTFT: int64(200 * time.Millisecond), RequestSize: 100, Shape: "a", Turn: 0},
		{Worker: 1, Seq: 0}: {TTFT: int64(300 * time.Millisecond), RequestSize: 100, Shape: "a", Turn: 0},
	}
	control := map[capacitySampleKey]capacityControlSample{
		{Worker: 0, Seq: 0}: {TTFT: int64(100 * time.Millisecond), RequestSize: 100, Shape: "a", Turn: 0},
		{Worker: 1, Seq: 0}: {TTFT: int64(100 * time.Millisecond), RequestSize: 101, Shape: "a", Turn: 0},
	}
	deltas, mismatches, workload := capacityPairedTTFT(proxy, control)
	if len(deltas) != 1 || mismatches != 1 || deltas[0] != 100 {
		t.Fatalf("deltas=%v mismatches=%d", deltas, mismatches)
	}
	if len(workload) != 1 || workload[0] != (capacity.CapacityWorkloadCount{CapacityWorkloadDimensions: capacity.CapacityWorkloadDimensions{Shape: "a", RequestBytes: 100}, Count: 1}) {
		t.Fatalf("paired workload must exclude mismatches: %+v", workload)
	}
}

func TestCapacityAggregatorSessionSummary(t *testing.T) {
	t.Parallel()
	plan := capacity.MinimalCapacityPlan()
	plan.Normalize()
	agg := newCapacityAggregator(8, "proxy", time.Now(), &plan, nil)
	agg.add(capacitySample{Tier: 8, Worker: 0, Seq: 0, Session: "s0", Turn: 0, RequestSize: 1000, TTFT: time.Millisecond})
	agg.add(capacitySample{Tier: 8, Worker: 0, Seq: 1, Session: "s0", Turn: 1, RequestSize: 1100, PreviousRequestSize: 1000, CommonPrefixBytes: 100, TTFT: time.Millisecond})
	agg.add(capacitySample{Tier: 8, Worker: 0, Seq: 2, Session: "s0", Turn: 2, RequestSize: 1200, PreviousRequestSize: 1100, CommonPrefixBytes: 200, TTFT: time.Millisecond})
	agg.add(capacitySample{Tier: 8, Worker: 0, Seq: 3, Session: "s1", Turn: 0, Reset: true, RequestSize: 1000, TTFT: time.Millisecond})
	result := agg.finish(time.Second, capacity.CapacityUpstreamSnapshot{MaxActive: 1}, nil, nil)
	if result.Session == nil {
		t.Fatal("session summary missing")
	}
	session := result.Session
	if session.Starts != 2 || session.Resets != 1 || session.Turns != 4 || session.MaxTurn != 2 {
		t.Fatalf("session summary = %+v", session)
	}
	if session.CommonPrefixSamples != 2 || session.CommonPrefixBytesP50 != 100 {
		t.Fatalf("prefix summary = %+v", session)
	}
	if result.Completed != 4 || result.CompletedRequestBytes != 4300 {
		t.Fatalf("aggregate = %+v", result)
	}
	if len(result.CompletedWorkload) != 3 || result.CompletedWorkload[0] != (capacity.CapacityWorkloadCount{CapacityWorkloadDimensions: capacity.CapacityWorkloadDimensions{RequestBytes: 1000}, Count: 2}) || result.CompletedWorkload[2].Turn != 2 {
		t.Fatalf("completed workload = %+v", result.CompletedWorkload)
	}
}

func TestCapacitySamplesTSVIncludesSession(t *testing.T) {
	var raw strings.Builder
	writer := bufio.NewWriter(&raw)
	plan := sessionTestPlan("openai-legacy")
	agg := newCapacityAggregator(8, "proxy", time.Now(), plan, writer)
	agg.add(capacitySample{Worker: 3, Seq: 7, Session: "capacity-worker-03-e17-g002", Turn: 1, Shape: "base", TTFT: time.Millisecond, StartedAt: agg.start})
	if err := writer.Flush(); err != nil {
		t.Fatal(err)
	}
	header := strings.Split(capacitySamplesTSVHeader, "\t")
	fields := strings.Split(strings.TrimSuffix(raw.String(), "\n"), "\t")
	if len(header) != len(fields) || header[4] != "session" || fields[4] != "capacity-worker-03-e17-g002" {
		t.Fatalf("session and pairing dimensions missing from TSV: %q", raw.String())
	}
}

func TestCapacityPprofPathOptIn(t *testing.T) {
	for _, value := range []string{"", "0", "false"} {
		t.Setenv("AIP_CAPACITY_PPROF", value)
		if got := capacityPprofPath(); got != "" {
			t.Fatalf("disabled %q pprof path = %q", value, got)
		}
	}
	t.Setenv("AIP_CAPACITY_PPROF", "1")
	if got := capacityPprofPath(); got != "/debug/pprof" {
		t.Fatalf("enabled pprof path = %q", got)
	}
}

func TestCapacityProfileClientTimeout(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		ctx       func() (context.Context, context.CancelFunc)
		wantExact time.Duration
		wantMin   time.Duration
		wantMax   time.Duration
	}{
		{
			name: "no deadline keeps the 180s floor",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.Background(), func() {}
			},
			wantExact: 180 * time.Second,
		},
		{
			name: "nil ctx keeps the 180s floor (request then fails cleanly)",
			ctx: func() (context.Context, context.CancelFunc) {
				return nil, func() {}
			},
			wantExact: 180 * time.Second,
		},
		{
			name: "short deadline keeps the 180s floor",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 60*time.Second)
			},
			wantExact: 180 * time.Second,
		},
		{
			name: "HOLD cpu budget outlives the 480s profile",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 510*time.Second)
			},
			wantMin: 480 * time.Second,
			wantMax: 510 * time.Second,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := tc.ctx()
			defer cancel()
			got := capacityProfileClientTimeout(ctx)
			if tc.wantExact != 0 {
				if got != tc.wantExact {
					t.Fatalf("timeout = %v, want %v", got, tc.wantExact)
				}
				return
			}
			if got <= tc.wantMin || got > tc.wantMax {
				t.Fatalf("timeout = %v, want in (%v, %v]", got, tc.wantMin, tc.wantMax)
			}
		})
	}
}

// TestFetchCapacityProfileFileTimeoutWiring pins the call-site wiring that
// TestCapacityProfileClientTimeout cannot see: it only exercises the
// derivation helper, so reverting fetchCapacityProfileFile to a hardcoded
// floor timeout would leave it green while HOLD cpu profiles die at the
// floor again (#3143). The floor is scaled down (see
// capacityProfileFetchMinTimeout) so the wiring is observable in
// milliseconds instead of waiting out 180s; this test is therefore NOT
// parallel (it mutates the package var) and restores it on cleanup.
func TestFetchCapacityProfileFileTimeoutWiring(t *testing.T) {
	const (
		scaledFloor  = 60 * time.Millisecond
		serverDelay  = 300 * time.Millisecond
		profileBytes = "profile-bytes"
	)
	prevFloor := capacityProfileFetchMinTimeout
	capacityProfileFetchMinTimeout = scaledFloor
	t.Cleanup(func() { capacityProfileFetchMinTimeout = prevFloor })

	newServer := func(t *testing.T) string {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(serverDelay):
			case <-r.Context().Done():
				return
			}
			_, _ = w.Write([]byte(profileBytes))
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	dest := func(t *testing.T) string {
		t.Helper()
		return filepath.Join(t.TempDir(), "cpu.prof")
	}

	t.Run("caller deadline beyond the floor lets a slow profile complete", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		path := dest(t)
		if err := fetchCapacityProfileFile(ctx, newServer(t), "", "/profile", "?seconds=480", path); err != nil {
			t.Fatalf("fetch with long caller deadline: %v", err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read dest: %v", err)
		}
		if string(got) != profileBytes {
			t.Fatalf("dest bytes = %q, want %q", got, profileBytes)
		}
	})

	t.Run("no caller deadline keeps the floor bound", func(t *testing.T) {
		path := dest(t)
		if err := fetchCapacityProfileFile(context.Background(), newServer(t), "", "/profile", "?seconds=480", path); err == nil {
			t.Fatal("fetch without caller deadline succeeded past the scaled floor, want timeout error")
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("dest stat err = %v, want not-exist (fetch must not create the file on timeout)", err)
		}
	})

	t.Run("nil ctx fails cleanly without a file", func(t *testing.T) {
		path := dest(t)
		if err := fetchCapacityProfileFile(nil, newServer(t), "", "/profile", "?seconds=480", path); err == nil {
			t.Fatal("fetch with nil ctx succeeded, want clean request error")
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("dest stat err = %v, want not-exist", err)
		}
	})
}

func TestCapacityProfileOutDirOptIn(t *testing.T) {
	t.Setenv(capacityProfileOutEnv, "")
	if got := capacityProfileOutDir(); got != "" {
		t.Fatalf("unset profile out dir = %q, want empty", got)
	}
	t.Setenv(capacityProfileOutEnv, " /tmp/profiles ")
	if got := capacityProfileOutDir(); got != "/tmp/profiles" {
		t.Fatalf("profile out dir = %q, want trimmed %q", got, "/tmp/profiles")
	}
}
