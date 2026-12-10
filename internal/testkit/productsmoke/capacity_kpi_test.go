//go:build productsmoke

package productsmoke

import (
	"bufio"
	"strings"
	"testing"
	"time"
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
	plan := minimalCapacityPlan()
	plan.Workload = CapacityWorkloadCold
	plan.Normalize()
	result := CapacityTierResult{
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
	plan := minimalCapacityPlan()
	plan.Normalize()
	kpi := computeCapacityKPI(&plan, CapacityTierResult{Concurrency: 1}, capacityKPIInputs{})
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
	result := CapacityTierResult{Concurrency: 1, Completed: 2, CompletedRequestBytes: 2 << 20}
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
	if len(workload) != 1 || workload[0] != (CapacityWorkloadCount{CapacityWorkloadDimensions: CapacityWorkloadDimensions{Shape: "a", RequestBytes: 100}, Count: 1}) {
		t.Fatalf("paired workload must exclude mismatches: %+v", workload)
	}
}

func TestCapacityAggregatorSessionSummary(t *testing.T) {
	t.Parallel()
	plan := minimalCapacityPlan()
	plan.Normalize()
	agg := newCapacityAggregator(8, "proxy", time.Now(), &plan, nil)
	agg.add(capacitySample{Tier: 8, Worker: 0, Seq: 0, Session: "s0", Turn: 0, RequestSize: 1000, TTFT: time.Millisecond})
	agg.add(capacitySample{Tier: 8, Worker: 0, Seq: 1, Session: "s0", Turn: 1, RequestSize: 1100, PreviousRequestSize: 1000, CommonPrefixBytes: 100, TTFT: time.Millisecond})
	agg.add(capacitySample{Tier: 8, Worker: 0, Seq: 2, Session: "s0", Turn: 2, RequestSize: 1200, PreviousRequestSize: 1100, CommonPrefixBytes: 200, TTFT: time.Millisecond})
	agg.add(capacitySample{Tier: 8, Worker: 0, Seq: 3, Session: "s1", Turn: 0, Reset: true, RequestSize: 1000, TTFT: time.Millisecond})
	result := agg.finish(time.Second, CapacityUpstreamSnapshot{MaxActive: 1}, nil, nil)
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
	if len(result.CompletedWorkload) != 3 || result.CompletedWorkload[0] != (CapacityWorkloadCount{CapacityWorkloadDimensions: CapacityWorkloadDimensions{RequestBytes: 1000}, Count: 2}) || result.CompletedWorkload[2].Turn != 2 {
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

func TestCapacityStableConfigIgnoresLoopbackPorts(t *testing.T) {
	t.Parallel()
	first := []byte("server:\n  address: \"127.0.0.1:41001\"\n    base_url: \"http://127.0.0.1:41002/v1\"\n")
	second := []byte("server:\n  address: \"127.0.0.1:52001\"\n    base_url: \"http://127.0.0.1:52002/v1\"\n")
	if string(capacityStableConfig(first)) != string(capacityStableConfig(second)) {
		t.Fatalf("loopback ports changed the stable config hash:\n%s\n%s", capacityStableConfig(first), capacityStableConfig(second))
	}
	changed := append(append([]byte(nil), first...), []byte("logging:\n  level: debug\n")...)
	if string(capacityStableConfig(first)) == string(capacityStableConfig(changed)) {
		t.Fatal("a real config change was normalized away")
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
