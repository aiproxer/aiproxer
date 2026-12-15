//go:build productsmoke

package productsmoke

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/testkit/capacity"
)

// Paced tiers hold every stream live at once instead of issuing closed-loop
// finite requests. Each stream must deliver ChunkEvents delta events whose
// text embeds the zero-based sequence number and the sender timestamp; the
// client verifies order and content incrementally, feeds timing histograms
// as each event arrives, and retains no stream timeline.

const (
	pacedVerdictMeasured         = "measured"
	pacedVerdictProxyFailed      = "proxy_failed"
	pacedVerdictGeneratorLimited = "generator_limited"
	pacedVerdictUnmeasured       = "unmeasured"
)

// pacedAttainmentTolerance is the predeclared fraction of scripted load a
// phase must actually sustain (steady live concurrency and event delivery
// rate) for a tier to count as measured. It separates supply collapse from
// a completed-but-stretched run; it relaxes no integrity check and none of
// the #2555 acceptance budgets, which remain the owner's judgement.
const (
	pacedAttainmentTolerance = 0.80

	// pacedRampAllowance discounts connection ramp from the delivery-rate
	// expectation on short windows; on multi-second tiers it is negligible
	// beside the scripted stream duration.
	pacedRampAllowance = 250 * time.Millisecond

	// pacedMaxExtraEvents bounds per-stream excess processing: past this many
	// surplus deltas the reader stops consuming the stream (the caller closes
	// the body) instead of processing unbounded corrupt output.
	pacedMaxExtraEvents = 1024
)

// pacedDeltaObserver receives each delta as it arrives. seq is the
// zero-based arrival index, at the client observation time, and sentAt the
// sender timestamp embedded in the payload (zero when the text did not
// parse). Implementations must be cheap: they run per event.
type pacedDeltaObserver func(seq int, at time.Time, sentAt time.Time)

// pacedDeltaTextPrefixLen is len("ev-%08d-") plus 16 timestamp digits plus
// the following '-'.
const pacedDeltaTextPrefixLen = 29

// pacedDeltaText is the exact delta text for one sequence position at
// textBytes length: "ev-<seq>-<sender UnixMicro>-<x padding>". The sender
// timestamp replaces padding bytes, so the total delta size is unchanged.
// The upstream patches a fresh timestamp into its prebuilt payload per
// send; the client parses and validates seq, digits, separator, and
// padding, so truncation or substitution still fails verification.
func pacedDeltaText(seq, textBytes int, sentAt time.Time) string {
	prefix := fmt.Sprintf("ev-%08d-%016d-", seq, sentAt.UnixMicro())
	return prefix + strings.Repeat("x", max(0, textBytes-len(prefix)))
}

func parsePacedDeltaText(text string, wantSeq, textBytes int) (time.Time, bool) {
	if len(text) != textBytes || textBytes < pacedDeltaTextPrefixLen {
		return time.Time{}, false
	}
	if text[:12] != fmt.Sprintf("ev-%08d-", wantSeq) || text[28] != '-' {
		return time.Time{}, false
	}
	for _, r := range text[29:] {
		if r != 'x' {
			return time.Time{}, false
		}
	}
	micros, err := strconv.ParseInt(text[12:28], 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	return time.UnixMicro(micros), true
}

type pacedStreamOutcome struct {
	TTFT          time.Duration
	ResponseBytes int64
	DeltaEvents   int
	BadSequence   int
	Extra         int
	Missing       int
	Terminal      bool
	Truncated     bool
	ErrorClass    string
	ReadErr       error
}

// readPacedStream consumes one held stream incrementally. A stream is
// terminal only in scripted order: deltas, then the finish/completed
// chunk, then [DONE], then EOF. Content after the finish chunk or after
// [DONE], a premature [DONE], a missing finish chunk, or a missing
// [DONE] never counts as success. Delta timings are reported through
// onDelta as events arrive; nothing per-event is retained here.
func readPacedStream(body io.Reader, frontend string, wantEvents, deltaBytes int, start time.Time, onDelta pacedDeltaObserver) pacedStreamOutcome {
	reader := bufio.NewReaderSize(body, 4096)
	out := pacedStreamOutcome{}
	var sawFinish, sawDone, postTerminal bool
	legacySeen := frontend == "openai-legacy"
	observeDelta := func(text string, at time.Time) {
		seq := out.DeltaEvents
		out.DeltaEvents++
		if out.TTFT == 0 {
			out.TTFT = at.Sub(start)
		}
		sentAt, ok := parsePacedDeltaText(text, seq, deltaBytes)
		if onDelta != nil {
			onDelta(seq, at, sentAt)
		}
		if seq >= wantEvents {
			out.Extra++
			if out.Extra > pacedMaxExtraEvents {
				out.Truncated = true
			}
			return
		}
		if !ok {
			out.BadSequence++
		}
	}
	for {
		line, readErr := reader.ReadBytes('\n')
		out.ResponseBytes += int64(len(line))
		trimmed := bytes.TrimSpace(line)
		if bytes.HasPrefix(trimmed, []byte("data:")) {
			payload := bytes.TrimSpace(trimmed[len("data:"):])
			at := time.Now()
			if len(payload) > 0 {
				switch {
				case string(payload) == "[DONE]":
					if sawDone {
						postTerminal = true
					}
					sawDone = true
				case legacySeen:
					texts, finish := capacityLegacyChunk(payload)
					if (sawFinish || sawDone) && (len(texts) > 0 || finish) {
						postTerminal = true
					}
					for _, text := range texts {
						observeDelta(text, at)
						if out.Truncated {
							break
						}
					}
					if finish {
						sawFinish = true
					}
				default:
					text, completed, isDelta := capacityResponsesDelta(payload)
					switch {
					case completed:
						if sawFinish || sawDone {
							postTerminal = true
						}
						sawFinish = true
					case isDelta && text != "":
						if sawFinish || sawDone {
							postTerminal = true
						}
						observeDelta(text, at)
					}
				}
			}
		}
		if out.Truncated || readErr == io.EOF {
			break
		}
		if readErr != nil {
			out.ReadErr = readErr
			out.Terminal = sawFinish && sawDone && !postTerminal
			out.Missing = max(0, wantEvents-out.DeltaEvents)
			return out
		}
	}
	out.Terminal = sawFinish && sawDone && !postTerminal
	out.Missing = max(0, wantEvents-out.DeltaEvents)
	switch {
	case postTerminal:
		out.ErrorClass = "post_terminal_output"
	case out.Extra > 0:
		out.ErrorClass = "extra_output"
	case out.BadSequence > 0:
		out.ErrorClass = "bad_sequence"
	case !out.Terminal:
		out.ErrorClass = "incomplete_terminal"
	case out.DeltaEvents < wantEvents:
		out.ErrorClass = "short_output"
	case out.TTFT <= 0:
		out.ErrorClass = "missing_output"
	}
	return out
}

func capacityLegacyChunk(payload []byte) ([]string, bool) {
	var chunk struct {
		Choices []struct {
			Delta struct {
				Content string `json:"content"`
			} `json:"delta"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if json.Unmarshal(payload, &chunk) != nil {
		return nil, false
	}
	var texts []string
	finish := false
	for _, choice := range chunk.Choices {
		if choice.Delta.Content != "" {
			texts = append(texts, choice.Delta.Content)
		}
		if choice.FinishReason != "" {
			finish = true
		}
	}
	return texts, finish
}

func capacityResponsesDelta(payload []byte) (string, bool, bool) {
	var event struct {
		Type  string `json:"type"`
		Delta string `json:"delta"`
	}
	if json.Unmarshal(payload, &event) != nil {
		return "", false, false
	}
	switch event.Type {
	case "response.output_text.delta":
		return event.Delta, false, true
	case "response.completed":
		return "", true, false
	default:
		return "", false, false
	}
}

type pacedPairKey struct {
	Stream int
	Seq    int
}

type pacedEventOffset struct {
	Seq        int
	Forwarding time.Duration // sender timestamp -> client observation for this event
}

type pacedStreamSample struct {
	Stream         int
	Shape          string
	StartedAt      time.Time
	TTFT           time.Duration
	Total          time.Duration
	ResponseBytes  int64
	DeltaEvents    int
	Missing        int
	Extra          int
	BadSequence    int
	Status         int
	ErrorClass     string
	ErrorBody      string
	RequestSize    int64
	SampledOffsets []pacedEventOffset
}

type pacedStreamInterval struct {
	start time.Time
	total time.Duration
}

type pacedUpstreamSample struct {
	at     time.Time
	active int64
}

type pacedLiveGauge struct {
	current atomic.Int64
	maximum atomic.Int64
}

func (g *pacedLiveGauge) inc() {
	current := g.current.Add(1)
	for {
		maximum := g.maximum.Load()
		if current <= maximum || g.maximum.CompareAndSwap(maximum, current) {
			return
		}
	}
}

func (g *pacedLiveGauge) dec()       { g.current.Add(-1) }
func (g *pacedLiveGauge) max() int64 { return g.maximum.Load() }

// pacedHistogramMaxMs bounds the 1ms bins. 900s covers the shipped HOLD
// derived lifetime (600.01s) plus scheduling-drift headroom; observations
// above it are counted as overflow instead of binned.
const pacedHistogramMaxMs = 900000

type pacedMillisecondHistogram struct {
	buckets  []int64
	overflow int64
	count    int64
	maxMs    int64
}

func (h *pacedMillisecondHistogram) add(d time.Duration) {
	if h.buckets == nil {
		h.buckets = make([]int64, pacedHistogramMaxMs+1)
	}
	ms := d.Milliseconds()
	if ms < 0 {
		ms = 0
	}
	h.count++
	if ms > h.maxMs {
		h.maxMs = ms
	}
	if ms > pacedHistogramMaxMs {
		h.overflow++
		return
	}
	h.buckets[ms]++
}

func (h *pacedMillisecondHistogram) percentiles() capacity.CapacityPercentiles {
	if h.count == 0 {
		return capacity.CapacityPercentiles{}
	}
	at := func(p float64) float64 {
		threshold := int64(math.Ceil(p * float64(h.count)))
		var cumulative int64
		for ms, count := range h.buckets {
			cumulative += count
			if cumulative >= threshold {
				return float64(ms)
			}
		}
		return float64(pacedHistogramMaxMs + 1)
	}
	return capacity.CapacityPercentiles{
		Count:         int(h.count),
		P50:           at(0.50),
		P75:           at(0.75),
		P90:           at(0.90),
		P95:           at(0.95),
		P99:           at(0.99),
		Max:           float64(h.maxMs),
		OverflowCount: int(h.overflow),
	}
}

// pacedLiveHistogram is a mutex-guarded histogram fed from stream reader
// goroutines as events arrive, so no per-event timeline is retained.
type pacedLiveHistogram struct {
	mu sync.Mutex
	h  pacedMillisecondHistogram
}

func (l *pacedLiveHistogram) add(d time.Duration) {
	l.mu.Lock()
	l.h.add(d)
	l.mu.Unlock()
}

func (l *pacedLiveHistogram) percentiles() capacity.CapacityPercentiles {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.h.percentiles()
}

const (
	pacedPairSampleTarget  = 32768
	pacedPairSampleHardCap = 131072
)

type pacedAggregator struct {
	tier          int
	phase         string
	start         time.Time
	plan          *capacity.CapacityPlan
	pairedSource  map[pacedPairKey]int64
	pairedOffsets map[pacedPairKey]int64
	pairedDiffs   []float64
	pairedDropped int
	pairStride    int64
	live          *pacedLiveGauge

	submitted    int
	opened       int
	completed    int
	cancelled    int
	errors       int
	shortStreams int
	statusCounts map[int]int
	shapeCounts  map[string]int
	errorClasses map[string]int
	errorBodies  map[string]int

	expectedEvents int64
	receivedEvents int64
	missingEvents  int64
	extraEvents    int64
	badEvents      int64
	requestBytes   int64
	completedBytes int64
	responseBytes  int64

	ttftByKey   map[capacitySampleKey]capacityControlSample
	ttftValues  []int64
	totalValues []int64

	interarrivalLive pacedLiveHistogram
	elapsedLive      pacedLiveHistogram
	forwardingLive   pacedLiveHistogram
	intervals        []pacedStreamInterval
	upstreamSamples  []pacedUpstreamSample
	phaseDuration    time.Duration
}

func newPacedAggregator(tier int, phase string, start time.Time, plan *capacity.CapacityPlan, _ *bufio.Writer, pairedSource map[pacedPairKey]int64) *pacedAggregator {
	stride := int64(1)
	if expected := int64(tier) * int64(plan.Output.ChunkEvents); expected > pacedPairSampleTarget {
		stride = (expected + pacedPairSampleTarget - 1) / pacedPairSampleTarget
	}
	a := &pacedAggregator{
		tier:         tier,
		phase:        phase,
		start:        start,
		plan:         plan,
		pairedSource: pairedSource,
		pairStride:   stride,
		statusCounts: map[int]int{},
		shapeCounts:  map[string]int{},
		errorClasses: map[string]int{},
		errorBodies:  map[string]int{},
		ttftByKey:    map[capacitySampleKey]capacityControlSample{},
	}
	if phase == "proxy" {
		a.pairedOffsets = make(map[pacedPairKey]int64)
	}
	return a
}

func pacedPairSampled(stream, seq int, stride int64) bool {
	if stride <= 1 {
		return true
	}
	x := uint64(uint32(stream))*0x9e3779b97f4a7c15 ^ uint64(uint32(seq))*0xbf58476d1ce4e5b9
	x ^= x >> 29
	x *= 0x94d049bb133111eb
	x ^= x >> 32
	return int64(x%uint64(stride)) == 0
}

func (a *pacedAggregator) add(sample pacedStreamSample) {
	a.submitted++
	a.statusCounts[sample.Status]++
	a.shapeCounts[sample.Shape]++
	a.requestBytes += sample.RequestSize
	a.responseBytes += sample.ResponseBytes
	opened := sample.Status == http.StatusOK
	if opened {
		a.opened++
	}
	isCancelled := sample.ErrorClass == "canceled"
	if isCancelled {
		a.cancelled++
	} else if opened {
		a.expectedEvents += int64(a.plan.Output.ChunkEvents)
		a.missingEvents += int64(sample.Missing)
	}
	a.receivedEvents += int64(sample.DeltaEvents)
	a.extraEvents += int64(sample.Extra)
	a.badEvents += int64(sample.BadSequence)
	if opened && !isCancelled && sample.DeltaEvents < a.plan.Output.ChunkEvents {
		a.shortStreams++
	}
	if !sample.StartedAt.IsZero() && sample.Total > 0 {
		a.intervals = append(a.intervals, pacedStreamInterval{start: sample.StartedAt, total: sample.Total})
	}
	for _, sampled := range sample.SampledOffsets {
		key := pacedPairKey{Stream: sample.Stream, Seq: sampled.Seq}
		switch {
		case a.phase == "proxy":
			if len(a.pairedOffsets) < pacedPairSampleHardCap {
				a.pairedOffsets[key] = int64(sampled.Forwarding)
			} else {
				a.pairedDropped++
			}
		case a.pairedSource != nil:
			if source, ok := a.pairedSource[key]; ok {
				a.pairedDiffs = append(a.pairedDiffs, float64(source-int64(sampled.Forwarding))/float64(time.Millisecond))
			}
		}
	}
	switch {
	case sample.ErrorClass == "":
		a.completed++
		a.completedBytes += sample.RequestSize
		a.ttftValues = append(a.ttftValues, int64(sample.TTFT))
		a.totalValues = append(a.totalValues, int64(sample.Total))
		a.ttftByKey[capacitySampleKey{Worker: sample.Stream, Seq: 0}] = capacityControlSample{
			TTFT: int64(sample.TTFT), RequestSize: sample.RequestSize, Shape: sample.Shape,
		}
	case isCancelled:
		// Counted above as drained; cancellation is not an integrity error.
	default:
		a.errors++
		a.errorClasses[sample.ErrorClass]++
		if sample.ErrorBody != "" {
			a.errorBodies[sample.ErrorBody]++
		}
	}
}

func capacityPercentilesFromFloats(values []float64) capacity.CapacityPercentiles {
	if len(values) == 0 {
		return capacity.CapacityPercentiles{}
	}
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	at := func(p float64) float64 {
		idx := int(math.Ceil(p*float64(len(sorted)))) - 1
		idx = max(0, min(idx, len(sorted)-1))
		return sorted[idx]
	}
	return capacity.CapacityPercentiles{
		Count: len(sorted),
		P50:   at(0.50), P75: at(0.75), P90: at(0.90), P95: at(0.95), P99: at(0.99),
		Max: sorted[len(sorted)-1],
	}
}

func (a *pacedAggregator) finish(duration time.Duration, upstream capacity.CapacityUpstreamSnapshot, resources []capacity.CapacityResourceSample, notes []string) capacity.CapacityTierResult {
	result := capacity.CapacityTierResult{
		Scenario:              capacity.CapacityScenarioPaced,
		Concurrency:           a.tier,
		Requests:              a.submitted,
		Completed:             a.completed,
		Errors:                a.errors,
		Drained:               a.cancelled,
		StatusCounts:          a.statusCounts,
		ShapeCounts:           a.shapeCounts,
		RequestBytes:          a.requestBytes,
		CompletedRequestBytes: a.completedBytes,
		ResponseBytes:         a.responseBytes,
		AchievedConcurrency:   upstream.MaxActive,
		TTFT:                  capacityPercentileResult(a.ttftValues),
		Total:                 capacityPercentileResult(a.totalValues),
		Upstream:              upstream,
		Resources:             resources,
		Notes:                 notes,
	}
	if len(a.errorClasses) > 0 {
		result.ErrorClasses = a.errorClasses
	}
	var maxLiveClient int64
	if a.live != nil {
		maxLiveClient = a.live.max()
	}
	phaseDuration := a.phaseDuration
	if phaseDuration <= 0 {
		phaseDuration = duration
	}
	derived := a.plan.PacedStreamDuration()
	var steadyClient, steadyUpstream, deliveryRate, expectedRate, deliveryRatio float64
	if phaseDuration > 0 {
		windowStart := a.start.Add(phaseDuration / 10)
		windowEnd := a.start.Add(phaseDuration - phaseDuration/10)
		if windowEnd.After(windowStart) {
			steadyClient = pacedTimeWeightedMean(a.intervals, windowStart, windowEnd)
			steadyUpstream = pacedStepMean(a.upstreamSamples, windowStart, windowEnd)
		}
		deliveryRate = float64(a.receivedEvents) / phaseDuration.Seconds()
		if a.expectedEvents > 0 && derived > 0 {
			expectedRate = float64(a.expectedEvents) / derived.Seconds()
			deliveryRatio = float64(a.receivedEvents) * (derived + pacedRampAllowance).Seconds() / (float64(a.expectedEvents) * phaseDuration.Seconds())
		}
	}
	paced := &capacity.CapacityPacedSummary{
		StreamsAttempted:            a.tier,
		StreamsOpened:               a.opened,
		StreamsCompleted:            a.completed,
		StreamsShort:                a.shortStreams,
		StreamsCancelled:            a.cancelled,
		ExpectedDeltaEvents:         a.expectedEvents,
		ReceivedDeltaEvents:         a.receivedEvents,
		MissingDeltaEvents:          a.missingEvents,
		ExtraDeltaEvents:            a.extraEvents,
		BadSequenceEvents:           a.badEvents,
		EventIntervalMs:             int(a.plan.PacedInterval() / time.Millisecond),
		DeltaTextBytes:              a.plan.PacedDeltaTextBytes(),
		DerivedStreamDurationMs:     derived.Milliseconds(),
		PhaseDurationMs:             phaseDuration.Milliseconds(),
		DeliveryRatePerSec:          deliveryRate,
		ExpectedDeliveryRatePerSec:  expectedRate,
		DeliveryRateRatio:           deliveryRatio,
		SteadyConcurrencyMean:       steadyClient,
		SteadyUpstreamMean:          steadyUpstream,
		MaxLiveClient:               maxLiveClient,
		MaxLiveUpstream:             upstream.MaxActive,
		InterArrivalMs:              a.interarrivalLive.percentiles(),
		ElapsedMs:                   a.elapsedLive.percentiles(),
		EmissionToObservationMs:     a.forwardingLive.percentiles(),
		ProxyAddedPerEventPairs:     len(a.pairedDiffs),
		ProxyAddedPerEventTruncated: a.pairedDropped > 0,
	}
	if len(a.errorClasses) > 0 {
		paced.ErrorClasses = a.errorClasses
	}
	if len(a.errorBodies) > 0 {
		paced.ErrorBodies = a.errorBodies
	}
	if len(a.pairedDiffs) > 0 {
		added := capacityPercentilesFromFloats(a.pairedDiffs)
		paced.ProxyAddedPerEventMs = &added
	}
	result.Paced = paced
	if seconds := duration.Seconds(); seconds > 0 {
		result.RequestRate = float64(a.completed) / seconds
		result.PayloadRate = float64(a.requestBytes) / seconds
		result.ResponseRate = float64(a.responseBytes) / seconds
	}
	result.ResourceSummary = summarizeCapacityResources(resources)
	return result
}

// pacedTimeWeightedMean is the time-weighted mean number of live streams
// over [windowStart, windowEnd] from per-stream [start, start+total)
// intervals clipped to the window.
func pacedTimeWeightedMean(intervals []pacedStreamInterval, windowStart, windowEnd time.Time) float64 {
	type point struct {
		at    time.Time
		delta int
	}
	var points []point
	for _, iv := range intervals {
		start := iv.start
		if start.Before(windowStart) {
			start = windowStart
		}
		end := iv.start.Add(iv.total)
		if end.After(windowEnd) {
			end = windowEnd
		}
		if end.After(start) {
			points = append(points, point{start, 1}, point{end, -1})
		}
	}
	if len(points) == 0 || !windowEnd.After(windowStart) {
		return 0
	}
	slices.SortFunc(points, func(a, b point) int { return a.at.Compare(b.at) })
	var area float64
	live := 0
	prev := points[0].at
	for _, p := range points {
		area += float64(live) * p.at.Sub(prev).Seconds()
		prev = p.at
		live += p.delta
	}
	return area / windowEnd.Sub(windowStart).Seconds()
}

// pacedStepMean integrates step-held upstream active samples over the
// window. Samples must be in time order (the phase sampler appends them).
func pacedStepMean(samples []pacedUpstreamSample, windowStart, windowEnd time.Time) float64 {
	if len(samples) == 0 || !windowEnd.After(windowStart) {
		return 0
	}
	activeAt := func(t time.Time) int64 {
		active := samples[0].active
		for _, s := range samples {
			if s.at.After(t) {
				break
			}
			active = s.active
		}
		return active
	}
	var area float64
	prev := windowStart
	current := activeAt(windowStart)
	for _, s := range samples {
		if !s.at.After(windowStart) {
			continue
		}
		if !s.at.Before(windowEnd) {
			break
		}
		area += float64(current) * s.at.Sub(prev).Seconds()
		prev = s.at
		current = s.active
	}
	area += float64(current) * windowEnd.Sub(prev).Seconds()
	return area / windowEnd.Sub(windowStart).Seconds()
}

func classifyPacedTier(proxy, control capacity.CapacityTierResult) string {
	if proxy.Paced == nil || control.Paced == nil {
		return pacedVerdictUnmeasured
	}
	attempted := int64(proxy.Paced.StreamsAttempted)
	if attempted <= 0 {
		attempted = int64(proxy.Concurrency)
	}
	if attempted <= 0 {
		return pacedVerdictUnmeasured
	}
	attained := func(r capacity.CapacityTierResult) bool {
		if r.Paced == nil || r.Errors != 0 || int64(r.Completed) < attempted ||
			int64(r.Paced.StreamsCompleted) < attempted || r.AchievedConcurrency < attempted {
			return false
		}
		return r.Paced.DeliveryRateRatio >= pacedAttainmentTolerance &&
			r.Paced.SteadyConcurrencyMean >= pacedAttainmentTolerance*float64(attempted) &&
			r.Paced.SteadyUpstreamMean >= pacedAttainmentTolerance*float64(attempted)
	}
	if !attained(control) {
		return pacedVerdictGeneratorLimited
	}
	if !attained(proxy) {
		return pacedVerdictProxyFailed
	}
	return pacedVerdictMeasured
}

func executePacedPhase(t *testing.T, ctx context.Context, plan *capacity.CapacityPlan, concurrency int, baseURL string, direct bool, agg *pacedAggregator, upstream *capacityUpstream) time.Duration {
	t.Helper()
	client := newCapacityClient(t, plan, baseURL, concurrency, direct, 1)
	gauge := &pacedLiveGauge{}
	agg.live = gauge
	samples := make(chan pacedStreamSample, min(1024, max(1, concurrency)))
	aggDone := make(chan struct{})
	go func() {
		defer close(aggDone)
		for sample := range samples {
			agg.add(sample)
		}
	}()
	start := time.Now()
	agg.start = start
	stopUpstream := make(chan struct{})
	upstreamDone := make(chan struct{})
	if upstream != nil {
		go func() {
			defer close(upstreamDone)
			agg.upstreamSamples = append(agg.upstreamSamples, pacedUpstreamSample{at: start, active: upstream.active.Load()})
			ticker := time.NewTicker(5 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-stopUpstream:
					agg.upstreamSamples = append(agg.upstreamSamples, pacedUpstreamSample{at: time.Now(), active: upstream.active.Load()})
					return
				case at := <-ticker.C:
					agg.upstreamSamples = append(agg.upstreamSamples, pacedUpstreamSample{at: at, active: upstream.active.Load()})
				}
			}
		}()
	} else {
		close(upstreamDone)
	}
	var workers sync.WaitGroup
	startGate := make(chan struct{})
	for stream := range concurrency {
		workers.Go(func() {
			<-startGate
			samples <- runPacedStream(ctx, client, plan, stream, agg, gauge)
		})
	}
	close(startGate)
	workers.Wait()
	close(samples)
	<-aggDone
	agg.phaseDuration = time.Since(start)
	close(stopUpstream)
	<-upstreamDone
	// Close this phase's pooled client connections before any post-drain
	// observation; t.Cleanup in newCapacityClient is only a backstop.
	client.http.CloseIdleConnections()
	return agg.phaseDuration
}

func runPacedStream(ctx context.Context, client *capacityClient, plan *capacity.CapacityPlan, stream int, agg *pacedAggregator, gauge *pacedLiveGauge) pacedStreamSample {
	name := client.pick(stream, 0)
	body, ok := client.bodies[name]
	sample := pacedStreamSample{
		Stream: stream, Shape: name,
		Missing: plan.Output.ChunkEvents,
	}
	if !ok {
		sample.ErrorClass = "shape_missing"
		return sample
	}
	sample.RequestSize = int64(len(body))
	gauge.inc()
	defer gauge.dec()
	start := time.Now()
	sample.StartedAt = start
	reqCtx := ctx
	cancel := context.CancelFunc(func() {})
	if plan.Load.RequestTimeoutSeconds > 0 {
		reqCtx, cancel = context.WithTimeout(ctx, time.Duration(plan.Load.RequestTimeoutSeconds)*time.Second)
	}
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, client.baseURL+client.path, bytes.NewReader(body))
	if err != nil {
		sample.ErrorClass = "request_build"
		sample.Total = time.Since(start)
		return sample
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.http.Do(req)
	if err != nil {
		sample.Total = time.Since(start)
		switch {
		case ctx.Err() != nil:
			sample.ErrorClass = "canceled"
		case errors.Is(err, context.DeadlineExceeded):
			sample.ErrorClass = "timeout"
		case errors.Is(err, context.Canceled):
			sample.ErrorClass = "canceled"
		default:
			sample.ErrorClass = "transport"
		}
		return sample
	}
	sample.Status = resp.StatusCode
	if resp.StatusCode != http.StatusOK {
		if body, err := io.ReadAll(io.LimitReader(resp.Body, 512)); err == nil && len(body) > 0 {
			sample.ErrorBody = string(body)
			if ra := resp.Header.Get("Retry-After"); ra != "" {
				sample.ErrorBody = "Retry-After: " + ra + "\n" + sample.ErrorBody
			}
		}
		_ = resp.Body.Close()
		sample.Total = time.Since(start)
		sample.ErrorClass = fmt.Sprintf("http_%d", resp.StatusCode)
		return sample
	}
	var lastDeltaAt time.Time
	onDelta := func(seq int, at time.Time, sentAt time.Time) {
		if !lastDeltaAt.IsZero() {
			agg.interarrivalLive.add(at.Sub(lastDeltaAt))
		}
		lastDeltaAt = at
		agg.elapsedLive.add(at.Sub(start))
		if sentAt.IsZero() {
			return
		}
		agg.forwardingLive.add(at.Sub(sentAt))
		if seq < plan.Output.ChunkEvents && pacedPairSampled(stream, seq, agg.pairStride) {
			sample.SampledOffsets = append(sample.SampledOffsets, pacedEventOffset{Seq: seq, Forwarding: at.Sub(sentAt)})
		}
	}
	outcome := readPacedStream(resp.Body, plan.Frontend, plan.Output.ChunkEvents, plan.PacedDeltaTextBytes(), start, onDelta)
	_ = resp.Body.Close()
	sample.Total = time.Since(start)
	sample.TTFT = outcome.TTFT
	sample.ResponseBytes = outcome.ResponseBytes
	sample.DeltaEvents = outcome.DeltaEvents
	sample.Missing = outcome.Missing
	sample.Extra = outcome.Extra
	sample.BadSequence = outcome.BadSequence
	switch {
	case outcome.ReadErr != nil && ctx.Err() != nil:
		sample.ErrorClass = "canceled"
	case outcome.ReadErr != nil && reqCtx.Err() != nil:
		sample.ErrorClass = "timeout"
	case outcome.ReadErr != nil:
		sample.ErrorClass = "read_error"
	default:
		sample.ErrorClass = outcome.ErrorClass
	}
	return sample
}

func parseCapacityGoroutineCount(firstLine string) (int, error) {
	const prefix = "goroutine profile: total "
	if !strings.HasPrefix(firstLine, prefix) {
		return 0, fmt.Errorf("goroutine profile header %q", firstLine)
	}
	n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(firstLine, prefix)))
	if err != nil || n < 0 {
		return 0, fmt.Errorf("parse goroutine count: %w", err)
	}
	return n, nil
}

const capacityProfileOutEnv = "AIP_CAPACITY_PPROF_OUT"

// capacityProfileFetchMinTimeout is the floor timeout for one profile
// fetch. It is a var (not a const) solely so the call-site wiring test can
// scale it down instead of waiting out the real 180s bound; test code
// restores it afterwards.
var capacityProfileFetchMinTimeout = 180 * time.Second

// capacityProfileClientTimeout bounds one profile fetch: at least the
// previous 180s bound, extended to the caller's remaining deadline when
// that budget is longer (e.g. the HOLD-tier CPU profile's 480s window
// plus margin, #3143), so the client timeout cannot cut a profile the
// caller already budgeted for.
func capacityProfileClientTimeout(ctx context.Context) time.Duration {
	timeout := capacityProfileFetchMinTimeout
	if ctx != nil {
		if deadline, ok := ctx.Deadline(); ok {
			if remaining := time.Until(deadline); remaining > timeout {
				timeout = remaining
			}
		}
	}
	return timeout
}

func capacityProfileOutDir() string {
	return strings.TrimSpace(os.Getenv(capacityProfileOutEnv))
}

// fetchCapacityProfileFile downloads one binary pprof profile (path is the
// profile name under the pprof prefix, query appended verbatim) to disk.
// It is only used when AIP_CAPACITY_PPROF_OUT names an artifact directory;
// failures are reported to the caller, never silently swallowed there.
func fetchCapacityProfileFile(ctx context.Context, baseURL, prefix, path, query, dest string) error {
	url := strings.TrimRight(baseURL, "/") + strings.TrimRight(prefix, "/") + path + query
	client := &http.Client{Timeout: capacityProfileClientTimeout(ctx), Transport: &http.Transport{Proxy: nil, DisableCompression: true}}
	defer client.CloseIdleConnections()
	resp, err := capacityProfileGet(ctx, client, url)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	f, err := os.Create(dest)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if _, err := io.Copy(f, resp.Body); err != nil {
		return err
	}
	return f.Close()
}

func fetchCapacityGoroutineCount(ctx context.Context, baseURL, prefix string) (int, error) {
	if strings.TrimSpace(prefix) == "" {
		return 0, fmt.Errorf("pprof endpoint is disabled")
	}
	url := strings.TrimRight(baseURL, "/") + strings.TrimRight(prefix, "/") + "/goroutine?debug=1"
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil, DisableCompression: true}}
	defer client.CloseIdleConnections()
	resp, err := capacityProfileGet(ctx, client, url)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	line, readErr := bufio.NewReader(io.LimitReader(resp.Body, 4096)).ReadString('\n')
	if readErr != nil && line == "" {
		return 0, readErr
	}
	return parseCapacityGoroutineCount(strings.TrimSpace(line))
}

func runPacedTier(t *testing.T, h *sut, upstream *capacityUpstream, plan *capacity.CapacityPlan, concurrency int, pprofPath string, _ *bufio.Writer, resourcesTSV *bufio.Writer) capacity.CapacityTierResult {
	t.Helper()
	pid := h.cmd.Process.Pid
	pprofStart, pprofStartErr := fetchCapacityPprof(t.Context(), h.BaseURL(), pprofPath, false)
	goroutinesStart, goroutinesStartErr := fetchCapacityGoroutineCount(t.Context(), h.BaseURL(), pprofPath)
	cpuStart, cpuOK := capacityCPUSeconds(pid)

	window := plan.PacedStreamDuration()
	if declared := time.Duration(plan.Load.DurationSeconds) * time.Second; declared > window {
		window = declared
	}
	phaseTimeout := window + time.Duration(plan.Load.DrainSeconds)*time.Second + 15*time.Second

	proxyAgg := newPacedAggregator(concurrency, "proxy", time.Now(), plan, nil, nil)
	var resources []capacity.CapacityResourceSample
	stopResources := make(chan struct{})
	resourcesDone := make(chan struct{})
	go func() {
		defer close(resourcesDone)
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
	profileDir := capacityProfileOutDir()
	profileTierDir := ""
	if profileDir != "" && strings.TrimSpace(pprofPath) != "" {
		profileTierDir = filepath.Join(profileDir, fmt.Sprintf("tier-%d", concurrency))
		if err := os.MkdirAll(profileTierDir, 0o755); err != nil {
			t.Logf("capacity: profile dir %s: %v", profileTierDir, err)
			profileTierDir = ""
		}
	}
	if profileTierDir != "" {
		bg := t.Context()
		if err := fetchCapacityProfileFile(bg, h.BaseURL(), pprofPath, "/heap", "", filepath.Join(profileTierDir, "heap-before.prof")); err != nil {
			t.Logf("capacity: heap-before profile: %v", err)
		}
		if err := fetchCapacityProfileFile(bg, h.BaseURL(), pprofPath, "/goroutine", "", filepath.Join(profileTierDir, "goroutine-before.prof")); err != nil {
			t.Logf("capacity: goroutine-before profile: %v", err)
		}
		cpuSeconds := max(5, int(window.Seconds()*4/5))
		go func() {
			ctx, cancel := context.WithTimeout(bg, time.Duration(cpuSeconds)*time.Second+30*time.Second)
			defer cancel()
			query := fmt.Sprintf("?seconds=%d", cpuSeconds)
			if err := fetchCapacityProfileFile(ctx, h.BaseURL(), pprofPath, "/profile", query, filepath.Join(profileTierDir, "cpu.prof")); err != nil {
				t.Logf("capacity: cpu profile: %v", err)
			}
		}()
		go func() {
			timer := time.NewTimer(window / 2)
			defer timer.Stop()
			<-timer.C
			ctx, cancel := context.WithTimeout(bg, 60*time.Second)
			defer cancel()
			if err := fetchCapacityProfileFile(ctx, h.BaseURL(), pprofPath, "/heap", "", filepath.Join(profileTierDir, "heap-mid.prof")); err != nil {
				t.Logf("capacity: heap-mid profile: %v", err)
			}
			if err := fetchCapacityProfileFile(ctx, h.BaseURL(), pprofPath, "/goroutine", "", filepath.Join(profileTierDir, "goroutine-mid.prof")); err != nil {
				t.Logf("capacity: goroutine-mid profile: %v", err)
			}
		}()
	}
	proxyCtx, proxyCancel := context.WithTimeout(t.Context(), phaseTimeout)
	start := time.Now()
	proxyAgg.start = start
	executePacedPhase(t, proxyCtx, plan, concurrency, h.BaseURL(), false, proxyAgg, upstream)
	proxyCancel()
	idleCtx, idleCancel := context.WithTimeout(t.Context(), time.Duration(plan.Load.DrainSeconds)*time.Second+5*time.Second)
	waitCapacityUpstreamIdle(idleCtx, upstream)
	idleCancel()
	close(stopResources)
	<-resourcesDone
	end := time.Now()

	proxyUpstream := upstream.Snapshot()
	cpuEnd, cpuEndOK := capacityCPUSeconds(pid)
	cpuOK = cpuOK && cpuEndOK
	pprofEnd, pprofEndErr := fetchCapacityPprof(t.Context(), h.BaseURL(), pprofPath, true)
	goroutinesEnd, goroutinesEndErr := fetchCapacityGoroutineCount(t.Context(), h.BaseURL(), pprofPath)
	if profileTierDir != "" {
		bg := t.Context()
		if err := fetchCapacityProfileFile(bg, h.BaseURL(), pprofPath, "/heap", "", filepath.Join(profileTierDir, "heap-after.prof")); err != nil {
			t.Logf("capacity: heap-after profile: %v", err)
		}
		if err := fetchCapacityProfileFile(bg, h.BaseURL(), pprofPath, "/goroutine", "", filepath.Join(profileTierDir, "goroutine-after.prof")); err != nil {
			t.Logf("capacity: goroutine-after profile: %v", err)
		}
	}

	result := proxyAgg.finish(end.Sub(start), proxyUpstream, resources, nil)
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
	if goroutinesStartErr != nil || goroutinesEndErr != nil {
		result.Notes = append(result.Notes, fmt.Sprintf("proxy goroutine counts unavailable (start=%v end=%v); reported as missing, not zero", goroutinesStartErr, goroutinesEndErr))
	} else {
		result.Notes = append(result.Notes, fmt.Sprintf("proxy goroutines start=%d end=%d; client idle connections were closed per phase before this post-drain fetch, so the end count is the actual value at fetch time while proxy-side cleanup may still be in flight; exact return to baseline is not asserted", goroutinesStart, goroutinesEnd))
	}

	upstream.ResetCounters()
	controlAgg := newPacedAggregator(concurrency, "control", time.Now(), plan, nil, proxyAgg.pairedOffsets)
	controlCtx, controlCancel := context.WithTimeout(t.Context(), phaseTimeout)
	defer controlCancel()
	controlStart := time.Now()
	controlAgg.start = controlStart
	controlElapsed := executePacedPhase(t, controlCtx, plan, concurrency, upstream.URL(), true, controlAgg, upstream)
	controlUpstream := upstream.Snapshot()
	controlResult := controlAgg.finish(controlElapsed, controlUpstream, nil, nil)
	upstream.ResetCounters()

	if result.Paced != nil && controlResult.Paced != nil {
		result.Paced.ProxyAddedPerEventMs = controlResult.Paced.ProxyAddedPerEventMs
		result.Paced.ProxyAddedPerEventPairs = controlResult.Paced.ProxyAddedPerEventPairs
		result.Paced.ProxyAddedPerEventTruncated = proxyAgg.pairedDropped > 0 || controlResult.Paced.ProxyAddedPerEventTruncated
	}
	result.Control = &capacity.CapacityControl{
		Requests:  controlResult.Requests,
		Completed: controlResult.Completed,
		Errors:    controlResult.Errors,
		TTFT:      controlResult.TTFT,
		Upstream:  controlUpstream,
		Paced:     controlResult.Paced,
	}
	var goroutinesStartPtr, goroutinesEndPtr *int
	if goroutinesStartErr == nil {
		goroutinesStartPtr = &goroutinesStart
	}
	if goroutinesEndErr == nil {
		goroutinesEndPtr = &goroutinesEnd
	}
	result.KPI = computeCapacityKPI(plan, result, capacityKPIInputs{
		CPUStart: cpuStart, CPUEnd: cpuEnd, CPUOK: cpuOK,
		PprofStart: pprofStart, PprofEnd: pprofEnd,
		ProxyTTFT: proxyAgg.ttftByKey, ControlTTFT: controlAgg.ttftByKey,
		GoroutinesStart: goroutinesStartPtr, GoroutinesEnd: goroutinesEndPtr,
	})
	result.Verdict = classifyPacedTier(result, controlResult)
	result.Notes = append(result.Notes, fmt.Sprintf(
		"paced cleanup: per-phase client idle connections closed before post-drain observation; upstream active at proxy snapshot=%d control snapshot=%d (actual values, exact baseline return not asserted)",
		proxyUpstream.Active, controlUpstream.Active))
	result.Notes = append(result.Notes, fmt.Sprintf(
		"paced verdict=%s attempted=%d proxy_completed=%d proxy_errors=%d proxy_achieved=%d control_completed=%d control_errors=%d control_achieved=%d proxy_added_per_event_pairs=%d proxy_delivery_ratio=%.3f control_delivery_ratio=%.3f proxy_steady_client=%.1f proxy_steady_upstream=%.1f control_steady_client=%.1f control_steady_upstream=%.1f",
		result.Verdict, concurrency, result.Completed, result.Errors, result.AchievedConcurrency,
		controlResult.Completed, controlResult.Errors, controlResult.AchievedConcurrency, len(controlAgg.pairedDiffs),
		result.Paced.DeliveryRateRatio, controlResult.Paced.DeliveryRateRatio,
		result.Paced.SteadyConcurrencyMean, result.Paced.SteadyUpstreamMean,
		controlResult.Paced.SteadyConcurrencyMean, controlResult.Paced.SteadyUpstreamMean))
	return result
}

// --- tests ---

func pacedTestPlan(frontend string, intervalMs, chunkEvents int) *capacity.CapacityPlan {
	plan := capacity.MinimalCapacityPlan()
	plan.Frontend = frontend
	plan.Scenario = capacity.CapacityScenarioPaced
	plan.Paced = &capacity.CapacityPaced{EventIntervalMs: intervalMs, DeltaTextBytes: 40}
	plan.Shapes = []capacity.CapacityShape{{
		Name: "small", BodyBytes: 4096, HistoryMessages: 2,
		SystemBytes: 512, ToolResultBytes: 0, ToolCount: 1,
	}}
	plan.Mix = []capacity.CapacityMix{{Shape: "small", Weight: 1}}
	plan.Output = capacity.CapacityOutput{
		Tokens: chunkEvents, ChunkEvents: chunkEvents,
		TTFTms: 5, BetweenEventsMs: intervalMs,
	}
	plan.Load.Concurrency = []int{1}
	plan.Load.WarmupSeconds = 0
	plan.Load.DurationSeconds = 30
	plan.Load.DrainSeconds = 2
	plan.Normalize()
	return &plan
}

// pacedTestDeltaText builds a synthetically timestamped client-side
// fixture text at a fixed sender instant.
func pacedTestDeltaText(seq int) string {
	return pacedDeltaText(seq, 40, time.UnixMicro(1700000000000000))
}

func TestCapacityPlanPaced(t *testing.T) {
	plan := pacedTestPlan("openai-legacy", 1000, 3)
	if !plan.IsPaced() || plan.PacedInterval() != time.Second {
		t.Fatalf("paced plan = %+v interval=%s", plan.Paced, plan.PacedInterval())
	}
	if plan.Load.WarmupSeconds != 0 {
		t.Fatalf("warmup defaulted to %d for paced", plan.Load.WarmupSeconds)
	}
	derived := plan.PacedStreamDuration()
	if derived != 5*time.Millisecond+3*time.Second {
		t.Fatalf("derived stream duration = %s", derived)
	}

	cases := []struct {
		name   string
		mutate func(*capacity.CapacityPlan)
		want   string
	}{
		{"zero interval", func(p *capacity.CapacityPlan) { p.Paced.EventIntervalMs = 0 }, "event_interval_ms"},
		{"short delta", func(p *capacity.CapacityPlan) { p.Paced.DeltaTextBytes = 8 }, "delta_text_bytes"},
		{"session", func(p *capacity.CapacityPlan) {
			p.Workload = capacity.CapacityWorkloadSession
			p.Session = &capacity.CapacitySession{}
		}, "cold workload"},
		{"fixed work", func(p *capacity.CapacityPlan) { p.Load.TurnsPerWorker = 3 }, "turns_per_worker"},
		{"warmup", func(p *capacity.CapacityPlan) { p.Load.WarmupSeconds = 1 }, "warmup_seconds"},
		{"zero chunk events", func(p *capacity.CapacityPlan) { p.Output.ChunkEvents = 0 }, "chunk_events"},
		{"paced block without scenario", func(p *capacity.CapacityPlan) { p.Scenario = "" }, "requires scenario"},
		{"unknown scenario", func(p *capacity.CapacityPlan) { p.Scenario = "bogus" }, "scenario"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := pacedTestPlan("openai-legacy", 1000, 3)
			tc.mutate(p)
			if err := p.Validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestPacedDeltaText_EmbedsSequenceAtExactLength(t *testing.T) {
	sent := time.UnixMicro(1700000000000000)
	for _, seq := range []int{0, 7, 123456} {
		text := pacedDeltaText(seq, 40, sent)
		if len(text) != 40 || !strings.HasPrefix(text, fmt.Sprintf("ev-%08d-", seq)) {
			t.Fatalf("seq %d text = %q len=%d", seq, text, len(text))
		}
		got, ok := parsePacedDeltaText(text, seq, 40)
		if !ok || !got.Equal(sent) {
			t.Fatalf("seq %d parsed sentAt=%s ok=%t, want %s", seq, got, ok, sent)
		}
		if _, ok := parsePacedDeltaText(text, seq+1, 40); ok {
			t.Fatalf("seq %d text accepted for wrong sequence", seq)
		}
		corrupt := text[:35] + "y" + text[36:]
		if _, ok := parsePacedDeltaText(corrupt, seq, 40); ok {
			t.Fatalf("seq %d corrupt-padding text accepted", seq)
		}
	}
	if pacedDeltaText(1, 40, sent) == pacedDeltaText(2, 40, sent) {
		t.Fatal("sequence positions produced identical text")
	}
}

func pacedSSEStream(frontend string, texts []string, terminal bool) string {
	var b strings.Builder
	write := func(v any) { b.Write(mustSSELine(v)) }
	if frontend != "openai-legacy" {
		write(map[string]any{"type": "response.created", "response": map[string]any{"id": "r"}})
	}
	for _, text := range texts {
		if frontend == "openai-legacy" {
			write(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": text}}}})
		} else {
			write(map[string]any{"type": "response.output_text.delta", "delta": text})
		}
	}
	if terminal {
		if frontend == "openai-legacy" {
			write(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}}})
		} else {
			write(map[string]any{"type": "response.completed", "response": map[string]any{"id": "r"}})
		}
		b.WriteString("data: [DONE]\n\n")
	}
	return b.String()
}

func TestReadPacedStream_VerifiesSequenceAndTerminal(t *testing.T) {
	texts := func(seqs ...int) []string {
		out := make([]string, len(seqs))
		for i, s := range seqs {
			out[i] = pacedTestDeltaText(s)
		}
		return out
	}
	cases := []struct {
		name                string
		frontend            string
		stream              string
		want                int
		class               string
		deltas              int
		bad, extra, missing int
	}{
		{"good legacy", "openai-legacy", pacedSSEStream("openai-legacy", texts(0, 1, 2), true), 3, "", 3, 0, 0, 0},
		{"good responses", "openai-responses", pacedSSEStream("openai-responses", texts(0, 1), true), 2, "", 2, 0, 0, 0},
		{"corrupt sequence", "openai-legacy", pacedSSEStream("openai-legacy", []string{texts(0)[0], "ev-00000099-xxxxxxxxxxxxxxxxxxxxxxxxxxxx", texts(2)[0]}, true), 3, "bad_sequence", 3, 1, 0, 0},
		{"short output", "openai-legacy", pacedSSEStream("openai-legacy", texts(0, 1), true), 5, "short_output", 2, 0, 0, 3},
		{"missing terminal", "openai-legacy", pacedSSEStream("openai-legacy", texts(0, 1, 2), false), 3, "incomplete_terminal", 3, 0, 0, 0},
		{"extra output", "openai-legacy", pacedSSEStream("openai-legacy", texts(0, 1, 2, 3), true), 3, "extra_output", 4, 0, 1, 0},
		{"metadata only", "openai-legacy", pacedSSEStream("openai-legacy", nil, true), 3, "short_output", 0, 0, 0, 3},
		{"done without finish", "openai-legacy", pacedSSEStream("openai-legacy", texts(0), false) + "data: [DONE]\n\n", 1, "incomplete_terminal", 1, 0, 0, 0},
		{"responses done without completed", "openai-responses", pacedSSEStream("openai-responses", texts(0), false) + "data: [DONE]\n\n", 1, "incomplete_terminal", 1, 0, 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			observed := 0
			out := readPacedStream(strings.NewReader(tc.stream), tc.frontend, tc.want, 40, time.Now(), func(int, time.Time, time.Time) { observed++ })
			if out.ReadErr != nil {
				t.Fatalf("read err = %v", out.ReadErr)
			}
			if out.ErrorClass != tc.class || out.DeltaEvents != tc.deltas || out.BadSequence != tc.bad || out.Extra != tc.extra || out.Missing != tc.missing {
				t.Fatalf("outcome = %+v, want class=%q deltas=%d bad=%d extra=%d missing=%d", out, tc.class, tc.deltas, tc.bad, tc.extra, tc.missing)
			}
			if observed != tc.deltas {
				t.Fatalf("observed live deltas = %d, want %d", observed, tc.deltas)
			}
			if tc.class == "" && (!out.Terminal || out.TTFT <= 0) {
				t.Fatalf("successful stream terminal=%t ttft=%s", out.Terminal, out.TTFT)
			}
		})
	}
}

func TestReadPacedStream_RejectsInvalidTerminalProgression(t *testing.T) {
	delta := func(seq int) string {
		return string(mustSSELine(map[string]any{
			"choices": []any{map[string]any{"delta": map[string]any{"content": pacedTestDeltaText(seq)}}},
		}))
	}
	finish := string(mustSSELine(map[string]any{
		"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}},
	}))
	const done = "data: [DONE]\n\n"
	cases := []struct {
		name   string
		stream string
		want   int
		class  string
	}{
		{"done without finish", delta(0) + done, 1, "incomplete_terminal"},
		{"done before delta", done + delta(0), 1, "post_terminal_output"},
		{"delta after finish", delta(0) + finish + delta(1) + done, 2, "post_terminal_output"},
		{"delta after done", delta(0) + finish + done + delta(1), 1, "post_terminal_output"},
		{"finish without done", delta(0) + finish, 1, "incomplete_terminal"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := readPacedStream(strings.NewReader(tc.stream), "openai-legacy", tc.want, 40, time.Now(), nil)
			if out.ErrorClass != tc.class || out.Terminal {
				t.Fatalf("outcome = %+v, want class=%q terminal=false", out, tc.class)
			}
		})
	}
}

func TestReadPacedStream_BoundsRetainedStateOnExcessOutput(t *testing.T) {
	const n = 150000
	var b strings.Builder
	for range n {
		b.Write(mustSSELine(map[string]any{
			"choices": []any{map[string]any{"delta": map[string]any{"content": pacedTestDeltaText(0)}}},
		}))
	}
	b.WriteString("data: [DONE]\n\n")
	observed := 0
	out := readPacedStream(strings.NewReader(b.String()), "openai-legacy", 1, 40, time.Now(), func(int, time.Time, time.Time) { observed++ })
	if out.ErrorClass != "extra_output" || !out.Truncated || out.DeltaEvents > pacedMaxExtraEvents+2 || observed > pacedMaxExtraEvents+2 {
		t.Fatalf("outcome deltas=%d class=%q truncated=%t observed=%d, want bounded extra_output", out.DeltaEvents, out.ErrorClass, out.Truncated, observed)
	}
}

func TestPacedHistogram_ClampsAndCounts(t *testing.T) {
	h := &pacedMillisecondHistogram{}
	for range 100 {
		h.add(10*time.Millisecond + 900*time.Microsecond)
	}
	h.add(5 * time.Second)
	h.add(-time.Millisecond)
	p := h.percentiles()
	if p.Count != 102 || p.P50 != 10 || p.P99 != 10 || p.Max != 5000 {
		t.Fatalf("percentiles = %+v, want count=102 p50=10 p99=10 max=5000", p)
	}
}

func TestPacedHistogram_HoldElapsedQuantilesCoverTenMinutes(t *testing.T) {
	var h pacedMillisecondHistogram
	for seq := range 600 {
		h.add(10*time.Millisecond + time.Duration(seq)*time.Second)
	}
	p := h.percentiles()
	if p.Count != 600 || p.P50 != 299010 || p.P75 != 449010 || p.P90 != 539010 || p.P95 != 569010 || p.P99 != 593010 || p.Max != 599010 {
		t.Fatalf("HOLD elapsed percentiles = %+v, want count=600 p50=299010 p75=449010 p90=539010 p95=569010 p99=593010 max=599010", p)
	}
	if p.OverflowCount != 0 {
		t.Fatalf("HOLD elapsed overflow = %d, want 0", p.OverflowCount)
	}
}

func TestPacedHistogram_OverflowBeyondSupportedRangeIsCounted(t *testing.T) {
	var h pacedMillisecondHistogram
	for range 100 {
		h.add(10 * time.Millisecond)
	}
	h.add(901 * time.Second)
	h.add(950 * time.Second)
	p := h.percentiles()
	if p.Count != 102 || p.P50 != 10 || p.P75 != 10 || p.P99 != pacedHistogramMaxMs+1 || p.Max != 950000 || p.OverflowCount != 2 {
		t.Fatalf("overflow percentiles = %+v, want count=102 p50=10 p75=10 p99=%d max=950000 overflow=2", p, pacedHistogramMaxMs+1)
	}
	encoded, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"overflow_count":2`) {
		t.Fatalf("overflow percentiles JSON = %s, want overflow_count=2", encoded)
	}
	short, err := json.Marshal(capacity.CapacityPercentiles{Count: 1, P50: 10})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(short), "overflow_count") {
		t.Fatalf("short percentiles JSON = %s, want no overflow_count", short)
	}
}

func TestPacedAggregator_FinishReportsElapsedOverflow(t *testing.T) {
	plan := pacedTestPlan("openai-legacy", 1000, 4)
	agg := newPacedAggregator(1, "control", time.Now(), plan, nil, nil)
	for range 100 {
		agg.elapsedLive.add(10 * time.Millisecond)
	}
	agg.elapsedLive.add(901 * time.Second)
	agg.elapsedLive.add(950 * time.Second)
	result := agg.finish(time.Second, capacity.CapacityUpstreamSnapshot{}, nil, nil)
	if result.Paced == nil {
		t.Fatal("finish returned no paced summary")
	}
	elapsed := result.Paced.ElapsedMs
	if elapsed.Count != 102 || elapsed.P50 != 10 || elapsed.P99 != pacedHistogramMaxMs+1 || elapsed.Max != 950000 || elapsed.OverflowCount != 2 {
		t.Fatalf("finish elapsed = %+v, want count=102 p50=10 p99=%d max=950000 overflow=2", elapsed, pacedHistogramMaxMs+1)
	}
}

func TestPacedAggregator_PairsSampledPerEventOffsets(t *testing.T) {
	plan := pacedTestPlan("openai-legacy", 20, 4)
	proxy := newPacedAggregator(2, "proxy", time.Now(), plan, nil, nil)
	sample := func(forwarding ...time.Duration) pacedStreamSample {
		s := pacedStreamSample{Stream: 0, Shape: "small", Status: 200, DeltaEvents: len(forwarding)}
		for i, fwd := range forwarding {
			s.SampledOffsets = append(s.SampledOffsets, pacedEventOffset{Seq: i, Forwarding: fwd})
		}
		return s
	}
	proxy.add(sample(100*time.Millisecond, 120*time.Millisecond, 140*time.Millisecond))
	control := newPacedAggregator(2, "control", time.Now(), plan, nil, proxy.pairedOffsets)
	control.add(sample(40*time.Millisecond, 50*time.Millisecond))
	// Proxy seq 2 has no control counterpart and must be excluded.
	result := control.finish(time.Second, capacity.CapacityUpstreamSnapshot{}, nil, nil)
	if result.Paced == nil || result.Paced.ProxyAddedPerEventPairs != 2 {
		t.Fatalf("paired result = %+v", result.Paced)
	}
	added := result.Paced.ProxyAddedPerEventMs
	if added == nil || added.P50 != 60 || added.Max != 70 {
		t.Fatalf("proxy-added per-event = %+v, want p50=60 max=70 over 2 pairs", added)
	}
}

func TestPacedRun_DirectUpstreamCompletesHeldStreams(t *testing.T) {
	for _, tc := range []struct {
		frontend           string
		intervalMs, chunks int
		concurrency        int
	}{
		{"openai-legacy", 50, 6, 8},
		{"openai-responses", 20, 6, 4},
	} {
		t.Run(tc.frontend, func(t *testing.T) {
			plan := pacedTestPlan(tc.frontend, tc.intervalMs, tc.chunks)
			upstream := newCapacityUpstream(t, plan)
			agg := newPacedAggregator(tc.concurrency, "control", time.Now(), plan, nil, nil)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			elapsed := executePacedPhase(t, ctx, plan, tc.concurrency, upstream.URL(), true, agg, upstream)
			result := agg.finish(elapsed, upstream.Snapshot(), nil, nil)
			p := result.Paced
			if p == nil {
				t.Fatal("no paced summary")
			}
			wantEvents := int64(tc.concurrency * tc.chunks)
			if p.StreamsAttempted != tc.concurrency || p.StreamsOpened != tc.concurrency || p.StreamsCompleted != tc.concurrency {
				t.Fatalf("streams attempted/opened/completed = %d/%d/%d, want %d", p.StreamsAttempted, p.StreamsOpened, p.StreamsCompleted, tc.concurrency)
			}
			if p.ReceivedDeltaEvents != wantEvents || p.ExpectedDeltaEvents != wantEvents || p.MissingDeltaEvents != 0 || p.BadSequenceEvents != 0 {
				t.Fatalf("events received/expected/missing/bad = %d/%d/%d/%d, want %d", p.ReceivedDeltaEvents, p.ExpectedDeltaEvents, p.MissingDeltaEvents, p.BadSequenceEvents, wantEvents)
			}
			if p.MaxLiveClient != int64(tc.concurrency) || p.MaxLiveUpstream != int64(tc.concurrency) {
				t.Fatalf("max live client/upstream = %d/%d, want both %d (streams were not held concurrently)", p.MaxLiveClient, p.MaxLiveUpstream, tc.concurrency)
			}
			median := p.InterArrivalMs.P50
			lo, hi := float64(tc.intervalMs)*0.6, float64(tc.intervalMs)*1.8+5
			if median < lo || median > hi {
				t.Fatalf("interarrival p50 = %.1fms, want within %.1f..%.1fms for %dms cadence", median, lo, hi, tc.intervalMs)
			}
			if p.DeliveryRateRatio < pacedAttainmentTolerance {
				t.Fatalf("delivery rate ratio = %.3f, want >= %.2f (completed streams delivered too slowly to measure)", p.DeliveryRateRatio, pacedAttainmentTolerance)
			}
			if minSteady := pacedAttainmentTolerance * float64(tc.concurrency); p.SteadyConcurrencyMean < minSteady || p.SteadyUpstreamMean < minSteady {
				t.Fatalf("steady concurrency client=%.1f upstream=%.1f, want both >= %.1f", p.SteadyConcurrencyMean, p.SteadyUpstreamMean, minSteady)
			}
			if p.EmissionToObservationMs.Count != int(wantEvents) {
				t.Fatalf("emission-to-observation count = %d, want %d (every event carries a sender timestamp)", p.EmissionToObservationMs.Count, wantEvents)
			}
			if got := upstream.Snapshot(); got.Active != 0 || got.Requests != int64(tc.concurrency) {
				t.Fatalf("upstream after join = %+v", got)
			}
		})
	}
}

func TestPacedRun_OneHertzHoldCadence(t *testing.T) {
	plan := pacedTestPlan("openai-legacy", 1000, 3)
	upstream := newCapacityUpstream(t, plan)
	agg := newPacedAggregator(4, "control", time.Now(), plan, nil, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	elapsed := executePacedPhase(t, ctx, plan, 4, upstream.URL(), true, agg, upstream)
	result := agg.finish(elapsed, upstream.Snapshot(), nil, nil)
	p := result.Paced
	if p == nil || p.StreamsCompleted != 4 || p.ReceivedDeltaEvents != 12 {
		t.Fatalf("paced = %+v, want 4 completed streams / 12 events", p)
	}
	if p.InterArrivalMs.P50 < 900 || p.InterArrivalMs.P50 > 1500 {
		t.Fatalf("1Hz interarrival p50 = %.1fms, want ~1000ms", p.InterArrivalMs.P50)
	}
	if p.DerivedStreamDurationMs != 3005 {
		t.Fatalf("derived duration = %dms, want 3005ms (5ms TTFT + emit-then-wait for 3 events at 1000ms)", p.DerivedStreamDurationMs)
	}
}

func TestPacedRun_CancellationIsCountedAndCleanedUp(t *testing.T) {
	plan := pacedTestPlan("openai-legacy", 200, 10)
	upstream := newCapacityUpstream(t, plan)
	agg := newPacedAggregator(1, "control", time.Now(), plan, nil, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	time.AfterFunc(450*time.Millisecond, cancel)
	elapsed := executePacedPhase(t, ctx, plan, 1, upstream.URL(), true, agg, upstream)
	result := agg.finish(elapsed, upstream.Snapshot(), nil, nil)
	p := result.Paced
	if p == nil || p.StreamsCancelled != 1 || p.StreamsCompleted != 0 {
		t.Fatalf("paced = %+v, want exactly one cancelled stream", p)
	}
	if result.Errors != 0 || result.Drained != 1 {
		t.Fatalf("tier errors=%d drained=%d, want cancelled counted as drained, not integrity errors", result.Errors, result.Drained)
	}
	upstream.srv.Close() // Wait for the cancelled request handler before reading its counters.
	if got := upstream.Snapshot(); got.Active != 0 || got.Cancelled < 1 {
		t.Fatalf("upstream after cancellation = %+v, want active=0 cancelled>=1", got)
	}
}

func TestClassifyPacedTier_AttributesShortfall(t *testing.T) {
	mk := func(completed, errs, achieved int, class string) capacity.CapacityTierResult {
		r := capacity.CapacityTierResult{
			Concurrency: 8, Completed: completed, Errors: errs,
			AchievedConcurrency: int64(achieved),
			Paced: &capacity.CapacityPacedSummary{
				StreamsAttempted: 8, StreamsCompleted: completed,
				DeliveryRateRatio: 1, SteadyConcurrencyMean: 8, SteadyUpstreamMean: 8,
			},
		}
		if class != "" {
			r.Paced.ErrorClasses = map[string]int{class: errs}
		}
		return r
	}
	cases := []struct {
		name           string
		proxy, control capacity.CapacityTierResult
		want           string
	}{
		{"measured", mk(8, 0, 8, ""), mk(8, 0, 8, ""), pacedVerdictMeasured},
		{"both fail integrity", mk(4, 4, 8, "bad_sequence"), mk(4, 4, 8, "bad_sequence"), pacedVerdictGeneratorLimited},
		{"control cannot hold concurrency", mk(8, 0, 4, ""), mk(8, 0, 4, ""), pacedVerdictGeneratorLimited},
		{"proxy cannot hold concurrency", mk(8, 0, 4, ""), mk(8, 0, 8, ""), pacedVerdictProxyFailed},
		{"proxy integrity only", mk(6, 2, 8, "bad_sequence"), mk(8, 0, 8, ""), pacedVerdictProxyFailed},
		{"proxy short only", mk(6, 2, 8, "short_output"), mk(8, 0, 8, ""), pacedVerdictProxyFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyPacedTier(tc.proxy, tc.control); got != tc.want {
				t.Fatalf("classify = %q, want %q", got, tc.want)
			}
		})
	}
	unmeasured := mk(0, 0, 0, "")
	unmeasured.Paced = nil
	if got := classifyPacedTier(unmeasured, mk(8, 0, 8, "")); got != pacedVerdictUnmeasured {
		t.Fatalf("missing paced summary classified %q, want %q", got, pacedVerdictUnmeasured)
	}
	proxyRateCollapse := mk(8, 0, 8, "")
	proxyRateCollapse.Paced.DeliveryRateRatio = 0.53
	if got := classifyPacedTier(proxyRateCollapse, mk(8, 0, 8, "")); got != pacedVerdictProxyFailed {
		t.Fatalf("proxy delivery-rate collapse classified %q, want %q", got, pacedVerdictProxyFailed)
	}
	controlRateCollapse := mk(8, 0, 8, "")
	controlRateCollapse.Paced.DeliveryRateRatio = 0.53
	if got := classifyPacedTier(mk(8, 0, 8, ""), controlRateCollapse); got != pacedVerdictGeneratorLimited {
		t.Fatalf("control delivery-rate collapse classified %q, want %q", got, pacedVerdictGeneratorLimited)
	}
	proxySteadyCollapse := mk(8, 0, 8, "")
	proxySteadyCollapse.Paced.SteadyUpstreamMean = 2
	if got := classifyPacedTier(proxySteadyCollapse, mk(8, 0, 8, "")); got != pacedVerdictProxyFailed {
		t.Fatalf("proxy steady-concurrency collapse classified %q, want %q", got, pacedVerdictProxyFailed)
	}
	controlSteadyCollapse := mk(8, 0, 8, "")
	controlSteadyCollapse.Paced.SteadyConcurrencyMean = 2
	if got := classifyPacedTier(mk(8, 0, 8, ""), controlSteadyCollapse); got != pacedVerdictGeneratorLimited {
		t.Fatalf("control steady-concurrency collapse classified %q, want %q", got, pacedVerdictGeneratorLimited)
	}
}

func TestPacedSteadyMeans_TimeWeightedAndStep(t *testing.T) {
	base := time.Unix(1700000000, 0)
	intervals := []pacedStreamInterval{
		{start: base, total: 10 * time.Second},
		{start: base.Add(2 * time.Second), total: 10 * time.Second},
	}
	if got := pacedTimeWeightedMean(intervals, base, base.Add(10*time.Second)); got != 1.8 {
		t.Fatalf("time-weighted mean = %.2f, want 1.8", got)
	}
	samples := []pacedUpstreamSample{
		{at: base, active: 0},
		{at: base.Add(2 * time.Second), active: 2},
		{at: base.Add(10 * time.Second), active: 1},
	}
	if got := pacedStepMean(samples, base, base.Add(10*time.Second)); got != 1.6 {
		t.Fatalf("step mean = %.2f, want 1.6", got)
	}
}

func TestParseCapacityGoroutineCount(t *testing.T) {
	if got, err := parseCapacityGoroutineCount("goroutine profile: total 12345"); err != nil || got != 12345 {
		t.Fatalf("got=%d err=%v, want 12345", got, err)
	}
	if _, err := parseCapacityGoroutineCount("not a profile"); err == nil {
		t.Fatal("junk header accepted")
	}
	if got, err := parseCapacityGoroutineCount("goroutine profile: total 0"); err != nil || got != 0 {
		t.Fatalf("zero profile got=%d err=%v", got, err)
	}
}
