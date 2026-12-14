//go:build productsmoke

package productsmoke

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aiproxer/aiproxer/internal/testkit/capacity"
)

type capacitySampleKey struct {
	Worker int
	Seq    int
}

type capacityControlSample struct {
	TTFT        int64
	RequestSize int64
	Shape       string
	Session     string
	Turn        int
}

type capacityWorkloadHistogram map[capacity.CapacityWorkloadDimensions]int

func (h capacityWorkloadHistogram) add(sample capacityControlSample) {
	h[capacity.CapacityWorkloadDimensions{Shape: sample.Shape, RequestBytes: sample.RequestSize, Turn: sample.Turn}]++
}

func (h capacityWorkloadHistogram) counts() []capacity.CapacityWorkloadCount {
	counts := make([]capacity.CapacityWorkloadCount, 0, len(h))
	for dimensions, count := range h {
		counts = append(counts, capacity.CapacityWorkloadCount{CapacityWorkloadDimensions: dimensions, Count: count})
	}
	slices.SortFunc(counts, func(a, b capacity.CapacityWorkloadCount) int {
		return cmp.Or(cmp.Compare(a.Shape, b.Shape), cmp.Compare(a.RequestBytes, b.RequestBytes), cmp.Compare(a.Turn, b.Turn))
	})
	return counts
}

type capacityPprofSnapshot struct {
	TotalAllocBytes uint64
	GCs             int
	OK              bool
	RuntimeCPU      *capacityRuntimeCPU
}

type capacityRuntimeCPU struct {
	GC    *float64 `json:"gc_seconds"`
	Total *float64 `json:"total_seconds"`
	Idle  *float64 `json:"idle_seconds"`
}

type capacityKPIInputs struct {
	CPUStart        float64
	CPUEnd          float64
	CPUOK           bool
	PprofStart      capacityPprofSnapshot
	PprofEnd        capacityPprofSnapshot
	ProxyTTFT       map[capacitySampleKey]capacityControlSample
	ControlTTFT     map[capacitySampleKey]capacityControlSample
	GoroutinesStart *int
	GoroutinesEnd   *int
}

func capacityPercentileFloat(values []int64, p float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	idx = max(0, min(idx, len(sorted)-1))
	return float64(sorted[idx])
}

func capacityPercentileFloat64(values []float64, p float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	idx = max(0, min(idx, len(sorted)-1))
	return sorted[idx]
}

// capacityPairedTTFT subtracts only per-request measurements that share the
// same worker, sequence, request size, shape, session, and turn. It never
// subtracts one quantile from another or treats the scripted provider delay as
// a control.
func capacityPairedTTFT(proxy, control map[capacitySampleKey]capacityControlSample) ([]float64, int, []capacity.CapacityWorkloadCount) {
	var deltas []float64
	mismatches := 0
	workload := make(capacityWorkloadHistogram)
	for key, p := range proxy {
		c, ok := control[key]
		if !ok {
			continue
		}
		if p.RequestSize != c.RequestSize || p.Shape != c.Shape || p.Session != c.Session || p.Turn != c.Turn {
			mismatches++
			continue
		}
		deltas = append(deltas, float64(p.TTFT-c.TTFT)/float64(time.Millisecond))
		workload.add(p)
	}
	slices.Sort(deltas)
	return deltas, mismatches, workload.counts()
}

func computeCapacityKPI(plan *capacity.CapacityPlan, result capacity.CapacityTierResult, in capacityKPIInputs) capacity.CapacityKPI {
	kpi := capacity.CapacityKPI{
		Requests:            result.Requests,
		Completed:           result.Completed,
		AchievedConcurrency: result.AchievedConcurrency,
	}
	if result.Errors > 0 {
		kpi.Notes = append(kpi.Notes, "integrity errors present; this tier is not capacity evidence")
	}
	if result.AchievedConcurrency > 0 && result.AchievedConcurrency < int64(result.Concurrency) {
		kpi.Notes = append(kpi.Notes, fmt.Sprintf("achieved concurrency %d below requested %d", result.AchievedConcurrency, result.Concurrency))
	}
	if result.Control != nil && result.Control.Errors > 0 {
		kpi.Notes = append(kpi.Notes, fmt.Sprintf("direct control had %d errors; paired TTFT omits failed control requests", result.Control.Errors))
	}
	if in.CPUOK && in.CPUEnd > in.CPUStart && result.Completed > 0 {
		cpuSeconds := in.CPUEnd - in.CPUStart
		ms := cpuSeconds * 1000 / float64(result.Completed)
		kpi.CPUmsPerRequest = &ms
		if result.Paced != nil {
			perStream := ms
			kpi.CPUmsPerStream = &perStream
			if result.Paced.ReceivedDeltaEvents > 0 {
				perEvent := cpuSeconds * 1000 / float64(result.Paced.ReceivedDeltaEvents)
				kpi.CPUmsPerEvent = &perEvent
			}
		}
		if plan.IsSession() {
			turn := ms
			kpi.CPUmsPerTurn = &turn
		}
		if result.CompletedRequestBytes > 0 {
			mib := float64(result.CompletedRequestBytes) / (1 << 20) / cpuSeconds
			kpi.RequestMiBPerCPUSecond = &mib
		}
	} else {
		kpi.Notes = append(kpi.Notes, "proxy CPU seconds unavailable; CPU-derived KPIs are missing, not zero")
	}
	if in.PprofStart.OK && in.PprofEnd.OK {
		if in.PprofEnd.TotalAllocBytes >= in.PprofStart.TotalAllocBytes {
			delta := in.PprofEnd.TotalAllocBytes - in.PprofStart.TotalAllocBytes
			allocDelta := int64(delta)
			kpi.AllocBytesDelta = &allocDelta
			if result.CompletedRequestBytes > 0 {
				perByte := float64(delta) / float64(result.CompletedRequestBytes)
				kpi.AllocBytesPerRequestByte = &perByte
				kpi.Notes = append(kpi.Notes, "allocation delta includes pprof snapshot overhead")
			}
		}
		gcs := in.PprofEnd.GCs - in.PprofStart.GCs
		if gcs >= 0 {
			kpi.GCs = &gcs
		}
	} else {
		kpi.Notes = append(kpi.Notes, "pprof allocs snapshot unavailable; allocation and GC KPIs are missing, not zero")
	}
	gc, fraction, ok := capacityGCCPU(in.PprofStart.RuntimeCPU, in.PprofEnd.RuntimeCPU)
	if ok {
		kpi.GCCPUSecondsDelta = &gc
		kpi.GCCPUFraction = &fraction
	} else {
		kpi.Notes = append(kpi.Notes, "runtime GC CPU counters unavailable or invalid")
	}
	if in.GoroutinesStart != nil && in.GoroutinesEnd != nil {
		kpi.GoroutinesStart = in.GoroutinesStart
		kpi.GoroutinesEnd = in.GoroutinesEnd
		delta := *in.GoroutinesEnd - *in.GoroutinesStart
		kpi.GoroutinesDelta = &delta
	} else {
		kpi.Notes = append(kpi.Notes, "proxy goroutine counts unavailable; missing, not zero")
	}
	deltas, mismatches, workload := capacityPairedTTFT(in.ProxyTTFT, in.ControlTTFT)
	kpi.ProxyAddedTTFTPairs = len(deltas)
	kpi.PairedTTFTWorkload = workload
	if len(deltas) > 0 {
		p50 := capacityPercentileFloat64(deltas, 0.50)
		p99 := capacityPercentileFloat64(deltas, 0.99)
		kpi.ProxyAddedTTFTP50 = &p50
		kpi.ProxyAddedTTFTP99 = &p99
		kpi.Notes = append(kpi.Notes, fmt.Sprintf("proxy-added TTFT is the paired proxy-minus-direct-control difference over %d matching worker/sequence requests", len(deltas)))
	} else {
		kpi.Notes = append(kpi.Notes, "no paired direct-control TTFT samples; proxy-added TTFT is missing, not zero")
	}
	if mismatches > 0 {
		kpi.Notes = append(kpi.Notes, fmt.Sprintf("%d proxy/control pairs had different request dimensions and were excluded", mismatches))
	}
	return kpi
}

func capacityGCCPU(start, end *capacityRuntimeCPU) (float64, float64, bool) {
	if start == nil || end == nil || start.GC == nil || end.GC == nil || start.Total == nil || end.Total == nil || start.Idle == nil || end.Idle == nil {
		return 0, 0, false
	}
	gc := *end.GC - *start.GC
	total := *end.Total - *start.Total
	idle := *end.Idle - *start.Idle
	busy := total - idle
	if idle < 0 || gc < 0 || busy <= 0 || gc > busy {
		return 0, 0, false
	}
	return gc, gc / busy, true
}

func parseCapacityPprof(body io.Reader) (capacityPprofSnapshot, error) {
	snapshot := capacityPprofSnapshot{}
	sawTotalAlloc := false
	scanner := bufio.NewScanner(io.LimitReader(body, 64<<20))
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		switch {
		case strings.HasPrefix(line, "# TotalAlloc = "):
			value, err := strconv.ParseUint(strings.TrimSpace(strings.TrimPrefix(line, "# TotalAlloc = ")), 10, 64)
			if err != nil {
				return capacityPprofSnapshot{}, fmt.Errorf("parse TotalAlloc: %w", err)
			}
			snapshot.TotalAllocBytes = value
			sawTotalAlloc = true
		case strings.HasPrefix(line, "# NumGC = "):
			value, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "# NumGC = ")))
			if err != nil {
				return capacityPprofSnapshot{}, fmt.Errorf("parse NumGC: %w", err)
			}
			snapshot.GCs = value
		}
	}
	if err := scanner.Err(); err != nil {
		return capacityPprofSnapshot{}, err
	}
	if !sawTotalAlloc {
		return capacityPprofSnapshot{}, fmt.Errorf("pprof allocs response had no TotalAlloc field")
	}
	snapshot.OK = true
	return snapshot, nil
}

func fetchCapacityPprof(ctx context.Context, baseURL, prefix string, final bool) (capacityPprofSnapshot, error) {
	if strings.TrimSpace(prefix) == "" {
		return capacityPprofSnapshot{}, fmt.Errorf("pprof endpoint is disabled")
	}
	url := strings.TrimRight(baseURL, "/") + strings.TrimRight(prefix, "/")
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil, DisableCompression: true}}
	defer client.CloseIdleConnections()
	var counters *capacityRuntimeCPU
	var cpuErr error
	if final {
		counters, cpuErr = fetchCapacityRuntimeCPU(ctx, client, url)
	}
	resp, err := capacityProfileGet(ctx, client, url+"/allocs?debug=1")
	if err != nil {
		return capacityPprofSnapshot{RuntimeCPU: counters}, err
	}
	defer func() { _ = resp.Body.Close() }()
	snapshot, err := parseCapacityPprof(resp.Body)
	if !final {
		counters, cpuErr = fetchCapacityRuntimeCPU(ctx, client, url)
	}
	snapshot.RuntimeCPU = counters
	return snapshot, errors.Join(err, cpuErr)
}

func fetchCapacityRuntimeCPU(ctx context.Context, client *http.Client, url string) (*capacityRuntimeCPU, error) {
	resp, err := capacityProfileGet(ctx, client, url+"/runtime-cpu")
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	var counters capacityRuntimeCPU
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&counters); err != nil {
		return nil, fmt.Errorf("runtime CPU snapshot: %w", err)
	}
	return &counters, nil
}

func capacityProfileGet(ctx context.Context, client *http.Client, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("profiling endpoint status %d", resp.StatusCode)
	}
	return resp, nil
}
