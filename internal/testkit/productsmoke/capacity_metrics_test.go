//go:build productsmoke

package productsmoke

import (
	"bufio"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aiproxer/aiproxer/internal/testkit/capacity"
)

const capacitySamplesTSVHeader = "tier\tphase\tworker\tseq\tsession\tturn\tshape\tstarted_ms\tttft_ms\ttotal_ms\trequest_bytes\tresponse_bytes\tevents\tcommon_prefix_bytes\treset\tstatus\terror"

type capacityAggregator struct {
	tier          int
	phase         string
	start         time.Time
	scriptedTTFT  time.Duration
	scriptedTotal time.Duration
	tsv           *bufio.Writer
	maxTSV        int
	writtenTSV    int

	requests        int
	completed       int
	errors          int
	drained         int
	statusCounts    map[int]int
	shapeCounts     map[string]int
	errorClasses    map[string]int
	errorExamples   []string
	requestBytes    int64
	completedBytes  int64
	responseBytes   int64
	ttftByKey       map[capacitySampleKey]capacityControlSample
	sessionStarts   int
	sessionResets   int
	sessionResumed  int
	sessionTurns    int
	sessionMaxTurn  int
	prefixBytes     []int64
	prefixFractions []float64

	ttft       []int64
	total      []int64
	proxyTTFT  []int64
	proxyTotal []int64
}

func newCapacityAggregator(tier int, phase string, start time.Time, plan *capacity.CapacityPlan, tsv *bufio.Writer) *capacityAggregator {
	scriptedTotal := time.Duration(plan.Output.TTFTms+plan.Output.ChunkEvents*plan.Output.BetweenEventsMs) * time.Millisecond
	return &capacityAggregator{
		tier:          tier,
		phase:         phase,
		start:         start,
		scriptedTTFT:  time.Duration(plan.Output.TTFTms) * time.Millisecond,
		scriptedTotal: scriptedTotal,
		tsv:           tsv,
		maxTSV:        1_000_000,
		statusCounts:  map[int]int{},
		shapeCounts:   map[string]int{},
		errorClasses:  map[string]int{},
		ttftByKey:     map[capacitySampleKey]capacityControlSample{},
	}
}

func (a *capacityAggregator) add(sample capacitySample) {
	a.requests++
	a.requestBytes += sample.RequestSize
	a.responseBytes += sample.ResponseSize
	a.statusCounts[sample.Status]++
	a.shapeCounts[sample.Shape]++
	if sample.Session != "" {
		a.sessionTurns++
		a.sessionMaxTurn = max(a.sessionMaxTurn, sample.Turn)
		if sample.Turn == 0 {
			a.sessionStarts++
		}
		if sample.Reset {
			a.sessionResets++
		}
	}
	switch sample.ErrorClass {
	case "":
		a.completed++
		a.completedBytes += sample.RequestSize
		if sample.Resumed {
			a.sessionResumed++
		}
		// Only terminal successes contribute to latency percentiles. A request
		// canceled at the drain boundary has a truncated total by construction.
		a.ttft = append(a.ttft, int64(sample.TTFT))
		a.total = append(a.total, int64(sample.Total))
		a.proxyTTFT = append(a.proxyTTFT, int64(max(time.Duration(0), sample.TTFT-a.scriptedTTFT)))
		a.proxyTotal = append(a.proxyTotal, int64(max(time.Duration(0), sample.Total-a.scriptedTotal)))
		a.ttftByKey[capacitySampleKey{Worker: sample.Worker, Seq: sample.Seq}] = capacityControlSample{
			TTFT:        int64(sample.TTFT),
			RequestSize: sample.RequestSize,
			Shape:       sample.Shape,
			Session:     sample.Session,
			Turn:        sample.Turn,
		}
		if sample.Turn > 0 && sample.CommonPrefixBytes > 0 {
			a.prefixBytes = append(a.prefixBytes, sample.CommonPrefixBytes)
			if sample.PreviousRequestSize > 0 {
				a.prefixFractions = append(a.prefixFractions, float64(sample.CommonPrefixBytes)/float64(sample.PreviousRequestSize))
			}
		}
	case "canceled":
		a.drained++
	default:
		a.errors++
		a.errorClasses[sample.ErrorClass]++
		if len(a.errorExamples) < 20 {
			a.errorExamples = append(a.errorExamples, sample.ErrorClass)
		}
	}
	if a.tsv != nil && a.writtenTSV < a.maxTSV {
		class := sample.ErrorClass
		if class == "" {
			class = "-"
		}
		_, _ = fmt.Fprintf(a.tsv, "%d\t%s\t%d\t%d\t%s\t%d\t%s\t%d\t%.3f\t%.3f\t%d\t%d\t%d\t%d\t%t\t%d\t%s\n",
			a.tier,
			a.phase,
			sample.Worker,
			sample.Seq,
			sample.Session,
			sample.Turn,
			sample.Shape,
			sample.StartedAt.Sub(a.start).Milliseconds(),
			durationMs(sample.TTFT),
			durationMs(sample.Total),
			sample.RequestSize,
			sample.ResponseSize,
			sample.Events,
			sample.CommonPrefixBytes,
			sample.Reset,
			sample.Status,
			strings.NewReplacer("\t", " ", "\n", " ").Replace(class),
		)
		a.writtenTSV++
	}
}

func (a *capacityAggregator) finish(duration time.Duration, upstream capacity.CapacityUpstreamSnapshot, resources []capacity.CapacityResourceSample, notes []string) capacity.CapacityTierResult {
	workload := make(capacityWorkloadHistogram)
	for _, sample := range a.ttftByKey {
		workload.add(sample)
	}
	result := capacity.CapacityTierResult{
		CompletedWorkload:     workload.counts(),
		Concurrency:           a.tier,
		Requests:              a.requests,
		Completed:             a.completed,
		Errors:                a.errors,
		Drained:               a.drained,
		StatusCounts:          a.statusCounts,
		ShapeCounts:           a.shapeCounts,
		ErrorClasses:          a.errorClasses,
		ErrorExamples:         a.errorExamples,
		RequestBytes:          a.requestBytes,
		CompletedRequestBytes: a.completedBytes,
		ResponseBytes:         a.responseBytes,
		AchievedConcurrency:   upstream.MaxActive,
		TTFT:                  capacityPercentileResult(a.ttft),
		Total:                 capacityPercentileResult(a.total),
		ProxyTTFT:             capacityPercentileResult(a.proxyTTFT),
		ProxyTotal:            capacityPercentileResult(a.proxyTotal),
		Upstream:              upstream,
		Resources:             resources,
		Notes:                 notes,
	}
	if a.sessionTurns > 0 {
		result.Session = &capacity.CapacitySessionSummary{
			Starts:                  a.sessionStarts,
			Resets:                  a.sessionResets,
			ResumedTurns:            a.sessionResumed,
			Turns:                   a.sessionTurns,
			MaxTurn:                 a.sessionMaxTurn,
			CommonPrefixSamples:     len(a.prefixBytes),
			CommonPrefixBytesP50:    capacityPercentileFloat(a.prefixBytes, 0.50),
			CommonPrefixBytesP99:    capacityPercentileFloat(a.prefixBytes, 0.99),
			CommonPrefixFractionP50: capacityPercentileFloat64(a.prefixFractions, 0.50),
		}
	}
	if seconds := duration.Seconds(); seconds > 0 {
		result.RequestRate = float64(a.completed) / seconds
		result.PayloadRate = float64(a.requestBytes) / seconds
		result.ResponseRate = float64(a.responseBytes) / seconds
	}
	result.ResourceSummary = summarizeCapacityResources(resources)
	return result
}

func durationMs(d time.Duration) float64 {
	return float64(d) / float64(time.Millisecond)
}

func capacityPercentileResult(values []int64) capacity.CapacityPercentiles {
	if len(values) == 0 {
		return capacity.CapacityPercentiles{}
	}
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	at := func(p float64) float64 {
		idx := int(math.Ceil(p*float64(len(sorted)))) - 1
		idx = max(0, min(idx, len(sorted)-1))
		return float64(sorted[idx]) / float64(time.Millisecond)
	}
	return capacity.CapacityPercentiles{
		Count: len(sorted),
		P50:   at(0.50),
		P75:   at(0.75),
		P90:   at(0.90),
		P95:   at(0.95),
		P99:   at(0.99),
		Max:   float64(sorted[len(sorted)-1]) / float64(time.Millisecond),
	}
}

func summarizeCapacityResources(samples []capacity.CapacityResourceSample) capacity.CapacityResourceSummary {
	if len(samples) == 0 {
		return capacity.CapacityResourceSummary{Unavailable: "no /proc resource samples on this host"}
	}
	summary := capacity.CapacityResourceSummary{Samples: len(samples)}
	first := samples[0]
	last := samples[len(samples)-1]
	summary.RSSStart = first.RSSBytes
	summary.RSSEnd = last.RSSBytes
	summary.FDStart = first.FDs
	summary.FDEnd = last.FDs
	for _, sample := range samples {
		summary.RSSMax = max(summary.RSSMax, sample.RSSBytes)
		summary.FDMax = max(summary.FDMax, sample.FDs)
		summary.ThreadsMax = max(summary.ThreadsMax, sample.Threads)
	}
	if first.CPUSeconds > 0 || last.CPUSeconds > 0 {
		summary.CPUSeconds = max(0, last.CPUSeconds-first.CPUSeconds)
		if elapsed := last.At.Sub(first.At).Seconds(); elapsed > 0 {
			summary.CPUPercent = summary.CPUSeconds / elapsed * 100
		}
	}
	return summary
}

func writeCapacityResourceTSV(w *bufio.Writer, tier int, start time.Time, samples []capacity.CapacityResourceSample) {
	for _, sample := range samples {
		_, _ = fmt.Fprintf(w, "%d\t%d\t%d\t%d\t%d\t%.3f\n",
			tier,
			sample.At.Sub(start).Milliseconds(),
			sample.RSSBytes,
			sample.FDs,
			sample.Threads,
			sample.CPUSeconds,
		)
	}
}

func formatCapacityTier(result capacity.CapacityTierResult) string {
	if result.Paced != nil {
		p := result.Paced
		return fmt.Sprintf(
			"c=%d scenario=paced verdict=%s streams=%d/%d completed=%d errors=%d cancelled=%d achieved=%d events=%d missing=%d bad=%d interarrival_p50=%.1fms rate_ratio=%.3f steady_client=%.1f steady_upstream=%.1f emission_p50/p99=%.1f/%.1fms proxy_added_event_p50/p99=%s/%s pairs=%d rss_max=%s fds_max=%d cpu=%.1f%% cpu_ms_per_event=%s goroutines=%s->%s",
			result.Concurrency, result.Verdict, p.StreamsOpened, p.StreamsAttempted, p.StreamsCompleted, result.Errors, p.StreamsCancelled, result.AchievedConcurrency, p.ReceivedDeltaEvents, p.MissingDeltaEvents, p.BadSequenceEvents, p.InterArrivalMs.P50, p.DeliveryRateRatio, p.SteadyConcurrencyMean, p.SteadyUpstreamMean, p.EmissionToObservationMs.P50, p.EmissionToObservationMs.P99, formatCapacityMetric(capacityPercentilePtr(result.Paced.ProxyAddedPerEventMs, 50)), formatCapacityMetric(capacityPercentilePtr(result.Paced.ProxyAddedPerEventMs, 99)), p.ProxyAddedPerEventPairs, bytesLabel(result.ResourceSummary.RSSMax), result.ResourceSummary.FDMax, result.ResourceSummary.CPUPercent, formatCapacityMetric(result.KPI.CPUmsPerEvent), formatCapacityIntPtr(result.KPI.GoroutinesStart), formatCapacityIntPtr(result.KPI.GoroutinesEnd))
	}
	return fmt.Sprintf(
		"c=%d requests=%d completed=%d errors=%d drained=%d achieved=%d rate=%.1f/s payload=%.1f MiB/s ttft p50/p90/p99=%.1f/%.1f/%.1f ms total p50/p90/p99=%.1f/%.1f/%.1f ms rss_max=%s fds_max=%d cpu=%.1f%% cpu_ms_per_request=%s proxy_added_ttft_p50/p99=%s/%s alloc_bytes_per_request_byte=%s gc_cpu_fraction=%s",
		result.Concurrency,
		result.Requests,
		result.Completed,
		result.Errors,
		result.Drained,
		result.AchievedConcurrency,
		result.RequestRate,
		result.PayloadRate/(1<<20),
		result.TTFT.P50, result.TTFT.P90, result.TTFT.P99,
		result.Total.P50, result.Total.P90, result.Total.P99,
		bytesLabel(result.ResourceSummary.RSSMax),
		result.ResourceSummary.FDMax,
		result.ResourceSummary.CPUPercent,
		formatCapacityMetric(result.KPI.CPUmsPerRequest),
		formatCapacityMetric(result.KPI.ProxyAddedTTFTP50),
		formatCapacityMetric(result.KPI.ProxyAddedTTFTP99),
		formatCapacityMetric(result.KPI.AllocBytesPerRequestByte),
		formatCapacityMetric(result.KPI.GCCPUFraction),
	)
}

func capacityPercentilePtr(p *capacity.CapacityPercentiles, which int) *float64 {
	if p == nil {
		return nil
	}
	var v float64
	switch which {
	case 50:
		v = p.P50
	case 99:
		v = p.P99
	}
	return &v
}

func formatCapacityIntPtr(value *int) string {
	if value == nil {
		return "missing"
	}
	return strconv.Itoa(*value)
}

func formatCapacityMetric(value *float64) string {
	if value == nil {
		return "missing"
	}
	return fmt.Sprintf("%.4g", *value)
}

func bytesLabel(n uint64) string {
	const unit = 1 << 20
	if n < unit {
		return strconv.FormatUint(n, 10) + " B"
	}
	return fmt.Sprintf("%.1f MiB", float64(n)/unit)
}
