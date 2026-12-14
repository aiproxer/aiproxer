//go:build productsmoke

package productsmoke

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/testkit/capacity"
)

const (
	capacityPlanEnv = "AIP_CAPACITY_PLAN"
	capacityOutEnv  = "AIP_CAPACITY_OUT"
)

// TestProductCapacity is an opt-in, bounded end-to-end capacity experiment. It
// is deliberately absent from Required and never runs in ordinary product
// smoke. A plan path is mandatory; without one the test skips.
func TestProductCapacity(t *testing.T) {
	planPath := strings.TrimSpace(os.Getenv(capacityPlanEnv))
	if planPath == "" {
		t.Skipf("%s is not set; capacity experiment skipped", capacityPlanEnv)
	}
	plan, err := capacity.LoadCapacityPlan(planPath)
	if err != nil {
		t.Fatal(err)
	}
	outDir := strings.TrimSpace(os.Getenv(capacityOutEnv))
	if outDir == "" {
		outDir, err = os.MkdirTemp("", "aip-capacity-"+capacitySlug(plan.Name)+"-")
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("capacity: %s is unset; artifacts written to %s", capacityOutEnv, outDir)
	} else if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}

	var prefixReuse *capacity.CapacityPrefixReuse
	if raw := os.Getenv("AIP_CAPACITY_PREFIX_REUSE"); raw != "" {
		prefixReuse, err = capacity.ParseCapacityPrefixReuse(raw)
		if err != nil {
			t.Fatalf("capacity: invalid prefix_reuse: %v", err)
		}
	}
	canary := newCanary(t)
	upstream := newCapacityUpstream(t, plan)
	kind, err := plan.BackendKind()
	if err != nil {
		t.Fatal(err)
	}
	frontends := []string{"openai-legacy"}
	if plan.Frontend != "openai-legacy" {
		frontends = append(frontends, plan.Frontend)
	}
	pprofPath := capacityPprofPath()
	h := startSUT(t, sutConfig{
		Canary:              canary,
		PrefixReuse:         prefixReuse,
		Frontends:           frontends,
		Backends:            []backendWiring{{ID: "capacity", Kind: kind, BaseURL: upstream.URL() + "/v1", Models: []modelWiring{{Canonical: plan.Model, Native: plan.Model}}}},
		DefaultRoute:        "capacity:" + plan.Model,
		MaxAttempts:         1,
		LogLevel:            "error",
		MaxRequestBodyBytes: plan.MaxRequestBodyBytes,
		PprofPath:           pprofPath,
		ExtraEnv:            []string{fmt.Sprintf("GOMAXPROCS=%d", runtime.GOMAXPROCS(0))},
	})
	if pprofPath != "" {
		t.Logf("capacity: pprof diagnostics at %s%s/", h.BaseURL(), pprofPath)
	}
	if got := upstream.Snapshot(); got.BadRequests != 0 || got.Requests != 0 {
		t.Fatalf("capacity: upstream was polled before the tier started: %+v", got)
	}

	samplesFile, err := os.Create(filepath.Join(outDir, "samples.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = samplesFile.Close() }()
	samplesTSV := bufio.NewWriterSize(samplesFile, 256<<10)
	defer func() { _ = samplesTSV.Flush() }()
	_, _ = fmt.Fprintln(samplesTSV, capacitySamplesTSVHeader)

	resourcesFile, err := os.Create(filepath.Join(outDir, "resources.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resourcesFile.Close() }()
	resourcesTSV := bufio.NewWriterSize(resourcesFile, 64<<10)
	defer func() { _ = resourcesTSV.Flush() }()
	_, _ = fmt.Fprintln(resourcesTSV, "tier\telapsed_ms\trss_bytes\tfds\tthreads\tcpu_seconds")

	configPath := filepath.Join(outDir, "proxy.yaml")
	configBytes, err := os.ReadFile(h.configPath)
	if err != nil {
		t.Fatalf("capacity: read rendered proxy config: %v", err)
	}
	if err := os.WriteFile(configPath, configBytes, 0o600); err != nil {
		t.Fatalf("capacity: write proxy config: %v", err)
	}
	configIdentity, err := capacity.CapacityConfigIdentity(configBytes)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(configIdentity.PrefixReuse, prefixReuse) {
		t.Fatal("capacity: actual rendered prefix_reuse differs from requested settings")
	}
	report := capacity.CapacityReport{
		Name:      plan.Name,
		Plan:      plan,
		StartedAt: time.Now(),
		Host:      capacityHostInfo(),
		Binary:    capacityBinaryInfo(t),
		Config:    configIdentity,
		Notes: []string{
			"proxy_ttft and proxy_total subtract the scripted provider delays; they are estimates, not the KPI and not a direct-to-fake control.",
			"kpi.proxy_added_ttft_* are percentiles of per-request proxy-minus-control differences.",
		},
	}
	var stopAt int
	for i, concurrency := range plan.Load.Concurrency {
		stopAt = i
		var result capacity.CapacityTierResult
		if plan.IsPaced() {
			result = runPacedTier(t, h, upstream, plan, concurrency, pprofPath, samplesTSV, resourcesTSV)
		} else {
			result = runCapacityTier(t, h, upstream, plan, concurrency, pprofPath, samplesTSV, resourcesTSV)
		}
		report.Tiers = append(report.Tiers, result)
		t.Logf("capacity: %s", formatCapacityTier(result))
		controlFailed := result.Control == nil || result.Control.Completed == 0 || result.Control.Errors > 0 || !result.Control.Upstream.IntegrityOK()
		fixedFailed := plan.Load.TurnsPerWorker > 0 && !result.FixedWorkComplete(plan.Load.TurnsPerWorker)
		pacedFailed := plan.IsPaced() && result.Verdict != pacedVerdictMeasured
		if result.Errors > 0 || result.Completed == 0 || !result.Upstream.IntegrityOK() || controlFailed || fixedFailed || pacedFailed {
			report.Notes = append(report.Notes,
				fmt.Sprintf("stopped after concurrency %d: errors=%d completed=%d control_completed=%d control_errors=%d fixed_work_failed=%t verdict=%q", concurrency, result.Errors, result.Completed, controlCompleted(result), controlErrors(result), fixedFailed, result.Verdict))
			t.Errorf("capacity: concurrency %d failed integrity: errors=%d completed=%d upstream=%+v control=%+v fixed_work_failed=%t verdict=%q", concurrency, result.Errors, result.Completed, result.Upstream, result.Control, fixedFailed, result.Verdict)
			break
		}
	}
	if stopAt < len(plan.Load.Concurrency)-1 {
		for _, concurrency := range plan.Load.Concurrency[stopAt+1:] {
			report.Tiers = append(report.Tiers, capacity.CapacityTierResult{
				Concurrency: concurrency,
				Notes:       []string{"unmeasured: stopped after an earlier tier failed"},
			})
		}
	}
	report.EndedAt = time.Now()
	if err := writeCapacityReport(outDir, &report, plan); err != nil {
		t.Fatal(err)
	}
	_ = samplesTSV.Flush()
	_ = resourcesTSV.Flush()
	t.Logf("capacity: artifacts written to %s", outDir)
}

func controlCompleted(result capacity.CapacityTierResult) int {
	if result.Control == nil {
		return 0
	}
	return result.Control.Completed
}

func controlErrors(result capacity.CapacityTierResult) int {
	if result.Control == nil {
		return 0
	}
	return result.Control.Errors
}

func capacityHostInfo() capacity.CapacityHost {
	host := capacity.CapacityHost{
		GOOS:       runtime.GOOS,
		GOARCH:     runtime.GOARCH,
		NumCPU:     runtime.NumCPU(),
		GOMAXPROCS: runtime.GOMAXPROCS(0),
		GoVersion:  runtime.Version(),
	}
	if os.Getenv("AIP_CAPACITY_INCLUDE_HOSTNAME") == "1" {
		host.Hostname, _ = os.Hostname()
	}
	if raw, err := os.ReadFile("/proc/loadavg"); err == nil {
		fields := strings.Fields(string(raw))
		if len(fields) >= 3 {
			host.Load1, _ = strconv.ParseFloat(fields[0], 64)
			host.Load5, _ = strconv.ParseFloat(fields[1], 64)
			host.Load15, _ = strconv.ParseFloat(fields[2], 64)
		}
	}
	return host
}

func capacityBinaryInfo(t *testing.T) capacity.CapacityBinary {
	t.Helper()
	path := requireProductSmokeBinary(t)
	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("capacity: read binary %q: %v", path, err)
	}
	defer func() { _ = file.Close() }()
	hash := sha256.New()
	size, err := io.Copy(hash, file)
	if err != nil {
		t.Fatalf("capacity: hash binary %q: %v", path, err)
	}
	return capacity.CapacityBinary{Path: path, SHA256: hex.EncodeToString(hash.Sum(nil)), Bytes: size}
}

func runCapacityTier(t *testing.T, h *sut, upstream *capacityUpstream, plan *capacity.CapacityPlan, concurrency int, pprofPath string, samplesTSV, resourcesTSV *bufio.Writer) capacity.CapacityTierResult {
	t.Helper()
	if plan.Load.WarmupSeconds > 0 {
		warmup := newCapacityClient(t, plan, h.BaseURL(), concurrency, false, 0)
		runCapacityPhase(t, h, warmup, upstream, plan, concurrency, plan.Load.WarmupSeconds, false, false, nil)
		warmup.http.CloseIdleConnections()
		upstream.ResetCounters()
	}
	// A fresh client starts every measurement at worker sequence zero, so the
	// direct-control phase can replay exactly the same request sequence.
	client := newCapacityClient(t, plan, h.BaseURL(), concurrency, false, 1)
	defer client.http.CloseIdleConnections()

	pprofStart, pprofStartErr := fetchCapacityPprof(t.Context(), h.BaseURL(), pprofPath, false)
	cpuStart, cpuOK := capacityCPUSeconds(h.cmd.Process.Pid)
	start := time.Now()
	agg := newCapacityAggregator(concurrency, "proxy", start, plan, samplesTSV)
	resources := runCapacityPhase(t, h, client, upstream, plan, concurrency, plan.Load.DurationSeconds, true, true, agg)
	end := time.Now()
	proxyUpstream := upstream.Snapshot()
	cpuEnd, cpuEndOK := capacityCPUSeconds(h.cmd.Process.Pid)
	pprofEnd, pprofEndErr := fetchCapacityPprof(t.Context(), h.BaseURL(), pprofPath, true)
	cpuOK = cpuOK && cpuEndOK
	result := agg.finish(end.Sub(start), proxyUpstream, resources, nil)
	result.Workload = plan.Workload
	result.WarmupSeconds = plan.Load.WarmupSeconds
	result.DurationSeconds = plan.Load.DurationSeconds
	result.TurnsPerWorker = plan.Load.TurnsPerWorker
	result.DrainSeconds = plan.Load.DrainSeconds
	result.StartedAt = start
	result.EndedAt = end
	writeCapacityResourceTSV(resourcesTSV, concurrency, start, resources)
	if pprofStartErr != nil || pprofEndErr != nil {
		result.Notes = append(result.Notes, fmt.Sprintf("pprof unavailable: start=%v end=%v", pprofStartErr, pprofEndErr))
	}

	upstream.ResetCounters()
	if plan.Load.WarmupSeconds > 0 {
		controlWarmup := newCapacityClient(t, plan, upstream.URL(), concurrency, true, 0)
		runCapacityPhase(t, h, controlWarmup, upstream, plan, concurrency, plan.Load.WarmupSeconds, false, false, nil)
		controlWarmup.http.CloseIdleConnections()
		upstream.ResetCounters()
	}
	controlClient := newCapacityClient(t, plan, upstream.URL(), concurrency, true, 1)
	defer controlClient.http.CloseIdleConnections()
	controlStart := time.Now()
	controlAgg := newCapacityAggregator(concurrency, "control", controlStart, plan, samplesTSV)
	runCapacityPhase(t, h, controlClient, upstream, plan, concurrency, plan.Load.DurationSeconds, true, false, controlAgg)
	controlEnd := time.Now()
	controlUpstream := upstream.Snapshot()
	control := controlAgg.finish(controlEnd.Sub(controlStart), controlUpstream, nil, nil)
	result.Control = &capacity.CapacityControl{
		Requests:  control.Requests,
		Completed: control.Completed,
		Errors:    control.Errors,
		TTFT:      control.TTFT,
		Upstream:  controlUpstream,
	}
	upstream.ResetCounters()
	result.KPI = computeCapacityKPI(plan, result, capacityKPIInputs{
		CPUStart:    cpuStart,
		CPUEnd:      cpuEnd,
		CPUOK:       cpuOK,
		PprofStart:  pprofStart,
		PprofEnd:    pprofEnd,
		ProxyTTFT:   agg.ttftByKey,
		ControlTTFT: controlAgg.ttftByKey,
	})
	return result
}

func runCapacityPhase(t *testing.T, h *sut, client *capacityClient, upstream *capacityUpstream, plan *capacity.CapacityPlan, concurrency, seconds int, collect, sampleResources bool, agg *capacityAggregator) []capacity.CapacityResourceSample {
	t.Helper()
	duration := time.Duration(seconds) * time.Second
	drain := time.Duration(plan.Load.DrainSeconds) * time.Second
	issueCtx, issueCancel := context.WithTimeout(t.Context(), duration)
	defer issueCancel()
	phaseCtx, phaseCancel := context.WithTimeout(t.Context(), duration+drain)
	defer phaseCancel()

	samples := make(chan capacitySample, 1024)
	var workers sync.WaitGroup
	for worker := range concurrency {
		workers.Go(func() {
			client.worker(issueCtx, phaseCtx, concurrency, worker, samples)
		})
	}
	var aggregator sync.WaitGroup
	aggregator.Go(func() {
		if collect {
			for sample := range samples {
				agg.add(sample)
			}
			return
		}
		for range samples {
		}
	})

	var resources []capacity.CapacityResourceSample
	stopResources := make(chan struct{})
	resourcesDone := make(chan struct{})
	if collect && sampleResources {
		go func() {
			defer close(resourcesDone)
			pid := h.cmd.Process.Pid
			if sample, ok := sampleCapacityResources(pid); ok {
				resources = append(resources, sample)
			}
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-stopResources:
					if sample, ok := sampleCapacityResources(pid); ok {
						resources = append(resources, sample)
					}
					return
				case <-ticker.C:
					if sample, ok := sampleCapacityResources(pid); ok {
						resources = append(resources, sample)
					}
				}
			}
		}()
	} else {
		close(resourcesDone)
	}

	done := make(chan struct{})
	go func() {
		workers.Wait()
		close(done)
	}()
	if plan.Load.TurnsPerWorker > 0 {
		select {
		case <-done:
		case <-issueCtx.Done():
		}
	} else {
		<-issueCtx.Done()
	}
	issueCancel()
	<-done
	close(samples)
	aggregator.Wait()
	if plan.Load.TurnsPerWorker > 0 {
		// Include the end of any outstanding upstream legs in the measured
		// phase, bounded by the same drain budget. A non-idle snapshot fails
		// fixed-work validation instead of silently mixing phase counters.
		idleCtx, cancel := context.WithTimeout(phaseCtx, drain)
		waitCapacityUpstreamIdle(idleCtx, upstream)
		cancel()
	}
	if collect && sampleResources {
		close(stopResources)
		<-resourcesDone
	}
	return resources
}

func waitCapacityUpstreamIdle(ctx context.Context, upstream *capacityUpstream) {
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for upstream.active.Load() != 0 {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func capacityPprofPath() string {
	if os.Getenv("AIP_CAPACITY_PPROF") == "1" {
		return "/debug/pprof"
	}
	return ""
}

func writeCapacityReport(outDir string, report *capacity.CapacityReport, plan *capacity.CapacityPlan) error {
	rawPlan, err := json.MarshalIndent(plan, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(outDir, "plan.json"), append(rawPlan, '\n'), 0o600); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(outDir, "summary.json"), append(raw, '\n'), 0o600); err != nil {
		return err
	}
	return nil
}

func capacitySlug(name string) string {
	slug := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		case r >= 'A' && r <= 'Z':
			return r + ('a' - 'A')
		default:
			return '-'
		}
	}, name)
	slug = strings.Trim(slug, "-_")
	if slug == "" {
		return "run"
	}
	return slug
}
