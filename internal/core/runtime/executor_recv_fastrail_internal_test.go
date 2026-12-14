package runtime

// Differential parity and eligibility truth-table tests for the
// committed-text-delta fast rail (refs #3129). Every scenario drains the
// same scripted stream twice — once with the rail enabled, once with it
// disabled on the attempt — and requires identical event sequences,
// terminal/accounting facts, accumulator contents, and retained evidence.

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/securesession/app"
	"github.com/aiproxer/aiproxer/internal/infra/compactiondetect"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/response"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/toolcall"
	"github.com/stretchr/testify/require"
)

// fastRailScriptStream yields its events then a fixed terminal error.
type fastRailScriptStream struct {
	events []aipapi.Event
	err    error
	next   int
}

func (s *fastRailScriptStream) Recv(context.Context) (aipapi.Event, error) {
	if s.next < len(s.events) {
		ev := s.events[s.next]
		s.next++
		return ev, nil
	}
	if s.err != nil {
		return aipapi.Event{}, s.err
	}
	return aipapi.Event{}, io.EOF
}

func (s *fastRailScriptStream) Cancel(context.Context, aipapi.CancelCause) aipapi.CancelResult {
	return aipapi.CancelResult{}
}

func (s *fastRailScriptStream) Close() error { return nil }

// fastRailRecorder fakes the secure-session GateRecording port. boundary
// simulates a #3128 boundary-mode recorder: it declares no per-delta
// requirement and internally records no text deltas.
type fastRailRecorder struct {
	boundary bool
	kinds    []aipapi.EventKind
}

func (r *fastRailRecorder) RecordClientTurnAfterGate(context.Context, app.ClientTurnRecordInput) error {
	return nil
}

func (r *fastRailRecorder) RecordPostHookStreamEvent(_ context.Context, in app.StreamEventRecordInput) error {
	kind := aipapi.EventKind(in.EventKind)
	if r.boundary && kind == aipapi.EventTextDelta {
		return nil
	}
	r.kinds = append(r.kinds, kind)
	return nil
}

func (r *fastRailRecorder) RequiresPerDeltaStreamEvents() bool { return !r.boundary }

// fastRailHook is a mutating response-part hook: every text delta the slow
// path delivers gains a trailing "!".
type fastRailHook struct{ calls int }

func (h *fastRailHook) ID() string                        { return "fastrail-hook" }
func (h *fastRailHook) Order() int                        { return 0 }
func (h *fastRailHook) FailureMode() sdkhooks.FailureMode { return sdkhooks.FailOpen }
func (h *fastRailHook) HandleEvent(_ context.Context, ev *aipapi.Event, _ sdkhooks.PartMeta) error {
	h.calls++
	if ev.Kind == aipapi.EventTextDelta {
		ev.Delta += "!"
	}
	return nil
}

// fastRailReactor is a pass-through tool reactor used only to prove its
// presence gates the rail at attempt open.
type fastRailReactor struct{}

func (fastRailReactor) ID() string { return "fastrail-reactor" }
func (fastRailReactor) Order() int { return 0 }
func (fastRailReactor) HandleToolEvent(_ context.Context, te aipapi.ToolEvent, _ sdkhooks.ToolMeta) (sdkhooks.ToolDecision, aipapi.ToolEvent, error) {
	return sdkhooks.ToolPass, te, nil
}

// fastRailObserverFactory opens a no-op final-stream observer.
type fastRailObserverFactory struct{}

func (fastRailObserverFactory) ID() string                        { return "fastrail-observer" }
func (fastRailObserverFactory) Order() int                        { return 0 }
func (fastRailObserverFactory) FailureMode() sdkhooks.FailureMode { return sdkhooks.FailOpen }
func (fastRailObserverFactory) Open(context.Context, response.StreamMeta, response.Services) (response.StreamObserver, error) {
	return fastRailObserver{}, nil
}

type fastRailObserver struct{}

func (fastRailObserver) Observe(context.Context, aipapi.Event) error { return nil }
func (fastRailObserver) Finish(context.Context, response.StreamOutcome) error {
	return nil
}

type fastRailOutcome struct {
	events            []aipapi.Event
	finalErr          string
	hits              uint64
	text              string
	reasoning         string
	toolArgs          string
	accEvents         int
	accounting        attemptAccountingSnapshot
	meaningful        bool
	seen              []aipapi.Event
	producedVisible   bool
	producedReasoning bool
	disabled          bool
}

var fastRailFixedTime = time.Unix(1700, 0)

func runFastRailScenario(t *testing.T, inner func() aipapi.ManagedEventStream, configure func(*retryRecvStream)) fastRailOutcome {
	t.Helper()
	s := newCharacterizationStream(t, inner())
	s.responsePipeline.now = func() time.Time { return fastRailFixedTime }
	if configure != nil {
		configure(s)
	}
	var events []aipapi.Event
	var finalErr error
	for range 64 {
		ev, err := s.Recv(context.Background())
		if err != nil {
			finalErr = err
			break
		}
		events = append(events, ev)
	}
	require.NotNil(t, finalErr, "stream did not terminate within 64 events")
	attempt := s.attempt.require()
	text, reasoning, toolArgs, accEvents := s.responsePipeline.customer.Snapshot()
	out := fastRailOutcome{
		events:            events,
		finalErr:          finalErr.Error(),
		hits:              s.responsePipeline.fastRailHits.Load(),
		text:              text,
		reasoning:         reasoning,
		toolArgs:          toolArgs,
		accEvents:         accEvents,
		accounting:        attempt.accountingSnapshot(),
		meaningful:        s.responsePipeline.omitMeaningfulContent(),
		seen:              s.responsePipeline.seenEventsCopy(),
		producedVisible:   attempt.producedVisible,
		producedReasoning: attempt.producedReasoning,
		disabled:          attempt.fastRailDisabled,
	}
	_ = s.Close()
	return out
}

func disableFastRailOnAttempt(s *retryRecvStream) {
	s.attempt.require().fastRailDisabled = true
}

func requireFastRailParity(t *testing.T, fast, slow fastRailOutcome) {
	t.Helper()
	require.Equal(t, slow.events, fast.events, "event sequences diverged")
	require.Equal(t, slow.finalErr, fast.finalErr, "terminal errors diverged")
	require.Equal(t, slow.text, fast.text, "accumulated text diverged")
	require.Equal(t, slow.reasoning, fast.reasoning, "accumulated reasoning diverged")
	require.Equal(t, slow.toolArgs, fast.toolArgs, "accumulated tool args diverged")
	require.Equal(t, slow.accEvents, fast.accEvents, "accumulator event counts diverged")
	require.Equal(t, slow.accounting, fast.accounting, "accounting snapshots diverged")
	require.Equal(t, slow.meaningful, fast.meaningful, "meaningful-content facts diverged")
	require.Equal(t, slow.seen, fast.seen, "retained evidence diverged")
	require.Equal(t, slow.producedVisible, fast.producedVisible, "producedVisible diverged")
	require.Equal(t, slow.producedReasoning, fast.producedReasoning, "producedReasoning diverged")
}

func fastRailTextEvents() []aipapi.Event {
	return []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: "hello"},
		{Kind: aipapi.EventTextDelta, Delta: "  "},
		{Kind: aipapi.EventTextDelta, Delta: " world"},
		{Kind: aipapi.EventTextDelta, Delta: "!"},
		{Kind: aipapi.EventResponseFinished},
	}
}

func TestFastRail_TextOnlyDifferential(t *testing.T) {
	t.Parallel()
	inner := func() aipapi.ManagedEventStream {
		return aipapi.NewFixedEventStream(fastRailTextEvents())
	}
	fast := runFastRailScenario(t, inner, nil)
	slow := runFastRailScenario(t, inner, disableFastRailOnAttempt)

	requireFastRailParity(t, fast, slow)
	require.Equal(t, "hello   world!", slow.text)
	// The first text delta commits on the slow path; the remaining three
	// take the rail. Whitespace deltas count as rail deliveries too.
	require.Equal(t, uint64(3), fast.hits)
	require.Equal(t, uint64(0), slow.hits)
	require.True(t, fast.meaningful)
	require.True(t, fast.producedVisible)
}

func TestFastRail_ReasoningThenTextDifferential(t *testing.T) {
	t.Parallel()
	events := []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventReasoningDelta, Delta: "thinking"},
		{Kind: aipapi.EventTextDelta, Delta: "answer"},
		{Kind: aipapi.EventTextDelta, Delta: " more"},
		{Kind: aipapi.EventResponseFinished},
	}
	inner := func() aipapi.ManagedEventStream { return aipapi.NewFixedEventStream(events) }
	fast := runFastRailScenario(t, inner, nil)
	slow := runFastRailScenario(t, inner, disableFastRailOnAttempt)

	requireFastRailParity(t, fast, slow)
	require.Equal(t, uint64(2), fast.hits)
	require.Equal(t, uint64(0), slow.hits)
	require.True(t, fast.producedReasoning)
	require.Equal(t, "thinking", fast.reasoning)
}

func TestFastRail_ToolEventAfterCommitLatchesOff(t *testing.T) {
	t.Parallel()
	events := []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventTextDelta, Delta: "a"},
		{Kind: aipapi.EventToolCallStarted, ToolCallID: "c1", ToolName: "lookup"},
		{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "c1", ToolName: "lookup", Delta: "{}"},
		{Kind: aipapi.EventToolCallFinished, ToolCallID: "c1", ToolName: "lookup"},
		{Kind: aipapi.EventTextDelta, Delta: "b"},
		{Kind: aipapi.EventResponseFinished},
	}
	inner := func() aipapi.ManagedEventStream { return aipapi.NewFixedEventStream(events) }
	fast := runFastRailScenario(t, inner, nil)
	slow := runFastRailScenario(t, inner, disableFastRailOnAttempt)

	requireFastRailParity(t, fast, slow)
	// The tool lifecycle after commitment latches the rail off permanently:
	// the trailing text delta is provably slow in both runs.
	require.True(t, fast.disabled)
	require.Equal(t, uint64(0), fast.hits)
	require.Equal(t, uint64(0), slow.hits)
}

func TestFastRail_EOFAfterCommitDifferential(t *testing.T) {
	t.Parallel()
	inner := func() aipapi.ManagedEventStream {
		return &fastRailScriptStream{events: []aipapi.Event{
			{Kind: aipapi.EventResponseStarted},
			{Kind: aipapi.EventTextDelta, Delta: "a"},
			{Kind: aipapi.EventTextDelta, Delta: "b"},
		}}
	}
	fast := runFastRailScenario(t, inner, nil)
	slow := runFastRailScenario(t, inner, disableFastRailOnAttempt)

	requireFastRailParity(t, fast, slow)
	require.Equal(t, uint64(1), fast.hits)
	require.Equal(t, uint64(0), slow.hits)
	require.True(t, fast.disabled, "a committed receive error must latch the rail off")
}

func TestFastRail_HookActiveGatesOff(t *testing.T) {
	t.Parallel()
	inner := func() aipapi.ManagedEventStream {
		return aipapi.NewFixedEventStream(fastRailTextEvents())
	}
	var hook *fastRailHook
	configure := func(s *retryRecvStream) {
		hook = &fastRailHook{}
		s.responsePipeline.bus = hooks.New(hooks.Config{ResponsePartHooks: []sdkhooks.ResponsePartHook{hook}})
	}
	fast := runFastRailScenario(t, inner, configure)
	fastHookCalls := hook.calls
	slow := runFastRailScenario(t, inner, func(s *retryRecvStream) {
		configure(s)
		disableFastRailOnAttempt(s)
	})

	requireFastRailParity(t, fast, slow)
	require.Equal(t, uint64(0), fast.hits, "hook-bearing streams must never take the rail")
	require.Equal(t, fastHookCalls, hook.calls, "hook invocations diverged")
	require.Equal(t, "hello!  ! world!!!", fast.text, "hook mutation must apply in both runs")
}

func TestFastRail_RecorderPerDeltaGatesOff(t *testing.T) {
	t.Parallel()
	inner := func() aipapi.ManagedEventStream {
		return aipapi.NewFixedEventStream(fastRailTextEvents())
	}
	var rec *fastRailRecorder
	configure := func(s *retryRecvStream) {
		rec = &fastRailRecorder{}
		s.responsePipeline.secureSessionRecorder = rec
		s.facts.secureTurnOK = true
	}
	fast := runFastRailScenario(t, inner, configure)
	fastKinds := append([]aipapi.EventKind(nil), rec.kinds...)
	slow := runFastRailScenario(t, inner, func(s *retryRecvStream) {
		configure(s)
		disableFastRailOnAttempt(s)
	})

	requireFastRailParity(t, fast, slow)
	require.Equal(t, uint64(0), fast.hits, "per-delta recorder must gate the rail off")
	require.Equal(t, fastKinds, rec.kinds, "recorded kinds diverged")
	require.Contains(t, fastKinds, aipapi.EventTextDelta)
}

// fastRailRecvNext returns the next delivered event, failing on error.
func fastRailRecvNext(t *testing.T, s *retryRecvStream) aipapi.Event {
	t.Helper()
	ev, err := s.Recv(context.Background())
	require.NoError(t, err)
	return ev
}

// TestFastRail_RecorderSplitWiringTakesSlowPath pins P2-1 (review #3129):
// a boundary-declaring recorder wired with the pipeline stream mode left
// unset (per-delta authority, split wiring as in
// internal/testkit/executor_secure_stub.go) must take the slow path. The
// slow path's per-delta recorder call builds evidence (one extra clock
// tick) and resets a standing mandatory-post-commit recording outcome;
// the rail must not skip either.
func TestFastRail_RecorderSplitWiringTakesSlowPath(t *testing.T) {
	t.Parallel()
	run := func(t *testing.T, disable bool) (nowCalls int, outcome responseRecordingOutcome, hits uint64) {
		t.Helper()
		events := []aipapi.Event{
			{Kind: aipapi.EventResponseStarted},
			{Kind: aipapi.EventMessageStarted},
			{Kind: aipapi.EventTextDelta, Delta: "a"},
			{Kind: aipapi.EventTextDelta, Delta: "b"},
			{Kind: aipapi.EventResponseFinished},
		}
		s := newCharacterizationStream(t, aipapi.NewFixedEventStream(events))
		t.Cleanup(func() { _ = s.Close() })
		s.responsePipeline.now = func() time.Time { return fastRailFixedTime }
		s.responsePipeline.secureSessionRecorder = &fastRailRecorder{boundary: true}
		// Pipeline mode deliberately left zero (not Boundary): split wiring.
		require.NotEqual(t, app.StreamRecordingBoundary, s.responsePipeline.secureStreamRecording)
		s.facts.secureTurnOK = true
		if disable {
			disableFastRailOnAttempt(s)
		}
		fastRailRecvNext(t, s)
		fastRailRecvNext(t, s)
		require.Equal(t, "a", fastRailRecvNext(t, s).Delta)
		s.responsePipeline.setRecordingOutcome(responseRecordingMandatoryPostCommitFailure)
		base := time.Unix(1700, 0)
		s.responsePipeline.now = func() time.Time {
			nowCalls++
			return base.Add(time.Duration(nowCalls) * time.Second)
		}
		require.Equal(t, "b", fastRailRecvNext(t, s).Delta)
		s.responsePipeline.eventsMu.Lock()
		outcome = s.responsePipeline.recordingOutcome
		s.responsePipeline.eventsMu.Unlock()
		return nowCalls, outcome, s.responsePipeline.fastRailHits.Load()
	}
	fastCalls, fastOutcome, fastHits := run(t, false)
	slowCalls, slowOutcome, slowHits := run(t, true)
	require.Equal(t, uint64(0), fastHits, "split wiring must not take the rail")
	require.Equal(t, uint64(0), slowHits)
	require.Equal(t, slowCalls, fastCalls, "clock calls must match the slow path")
	require.Equal(t, slowOutcome, fastOutcome, "recording outcome must match the slow path")
	require.Equal(t, responseRecordingRecorded, fastOutcome, "slow per-delta call resets the standing mandatory outcome")
}

func TestFastRail_RecorderBoundaryModeDifferential(t *testing.T) {
	t.Parallel()
	inner := func() aipapi.ManagedEventStream {
		return aipapi.NewFixedEventStream(fastRailTextEvents())
	}
	var rec *fastRailRecorder
	configure := func(s *retryRecvStream) {
		rec = &fastRailRecorder{boundary: true}
		s.responsePipeline.secureSessionRecorder = rec
		// Coupled wiring (as in production composition): the pipeline mode
		// is the slow path's skip authority and must agree with the recorder.
		s.responsePipeline.secureStreamRecording = app.StreamRecordingBoundary
		s.facts.secureTurnOK = true
	}
	fast := runFastRailScenario(t, inner, configure)
	fastKinds := append([]aipapi.EventKind(nil), rec.kinds...)
	slow := runFastRailScenario(t, inner, func(s *retryRecvStream) {
		configure(s)
		disableFastRailOnAttempt(s)
	})

	requireFastRailParity(t, fast, slow)
	require.Equal(t, uint64(3), fast.hits)
	require.Equal(t, uint64(0), slow.hits)
	require.Equal(t, fastKinds, rec.kinds, "boundary recordings diverged")
	require.NotContains(t, fastKinds, aipapi.EventTextDelta)
}

// TestFastRail_CorrectionHoldReleasedDrainedPassThrough pins P3-1 (review
// #3129): after a correction hold releases and its queue drains, the hold
// state stays Released forever and the slow path still routes every frame
// through append-then-pop within the same Recv. The rail bypasses that
// pass-through hop; delivered events and accumulator/pending facts must be
// identical to the slow run.
func TestFastRail_CorrectionHoldReleasedDrainedPassThrough(t *testing.T) {
	t.Parallel()
	type outcome struct {
		events    []aipapi.Event
		hits      uint64
		text      string
		accEvents int
		seen      []aipapi.Event
		produced  bool
		queuesOK  bool
		holdState correctionHoldState
	}
	run := func(t *testing.T, disable bool) outcome {
		t.Helper()
		events := []aipapi.Event{
			{Kind: aipapi.EventResponseStarted},
			{Kind: aipapi.EventMessageStarted},
			{Kind: aipapi.EventTextDelta, Delta: "a"},
			{Kind: aipapi.EventTextDelta, Delta: "b"},
			{Kind: aipapi.EventTextDelta, Delta: "c"},
			{Kind: aipapi.EventResponseFinished},
		}
		s := newCharacterizationStream(t, aipapi.NewFixedEventStream(events))
		t.Cleanup(func() { _ = s.Close() })
		s.responsePipeline.now = func() time.Time { return fastRailFixedTime }
		if disable {
			disableFastRailOnAttempt(s)
		}
		var delivered []aipapi.Event
		delivered = append(delivered, fastRailRecvNext(t, s))
		delivered = append(delivered, fastRailRecvNext(t, s))
		aEv := fastRailRecvNext(t, s)
		require.Equal(t, "a", aEv.Delta)
		delivered = append(delivered, aEv)
		// Force the released+drained state a correctable attempt reaches
		// after its hold releases on first visible output and drains:
		// state Released, queue empty, correctionHoldOpen()==false.
		attempt := s.attempt.require()
		attempt.withholdMu.Lock()
		attempt.correctionHold = correctionHold{state: correctionHoldReleased}
		attempt.withholdMu.Unlock()
		require.False(t, attempt.correctionHoldOpen())
		delivered = append(delivered, fastRailRecvNext(t, s)) // "b": pass-through vs rail
		delivered = append(delivered, fastRailRecvNext(t, s)) // "c"
		holdAfterDeltas := attempt.correctionHoldState()
		// ResponseFinished takes the slow path in both runs (non-text).
		finished := fastRailRecvNext(t, s)
		require.Equal(t, aipapi.EventResponseFinished, finished.Kind)
		delivered = append(delivered, finished)
		text, _, _, accEvents := s.responsePipeline.customer.Snapshot()
		return outcome{
			events:    delivered,
			hits:      s.responsePipeline.fastRailHits.Load(),
			text:      text,
			accEvents: accEvents,
			seen:      s.responsePipeline.seenEventsCopy(),
			produced:  attempt.producedVisible,
			queuesOK:  s.responsePipeline.fastRailQueuesEmpty(),
			holdState: holdAfterDeltas,
		}
	}
	fast := run(t, false)
	slow := run(t, true)
	// The rail fires in the released+drained state (both "b" and "c"); the
	// slow path routes them through the hold queue but delivers identically.
	require.Equal(t, uint64(2), fast.hits, "released+drained hold must not gate the rail")
	require.Equal(t, uint64(0), slow.hits)
	require.Equal(t, slow.events, fast.events, "delivered events diverged")
	require.Equal(t, "abc", fast.text)
	require.Equal(t, slow.text, fast.text, "accumulator text diverged")
	require.Equal(t, slow.accEvents, fast.accEvents, "accumulator counts diverged")
	require.Equal(t, slow.seen, fast.seen, "retained evidence diverged")
	require.Equal(t, slow.produced, fast.produced, "produced-visible fact diverged")
	require.True(t, fast.queuesOK && slow.queuesOK, "pending/gate/recovery queues must be empty in both runs")
	require.Equal(t, slow.holdState, fast.holdState)
	require.Equal(t, correctionHoldReleased, fast.holdState)
}

func TestFastRail_CompletionGatesGateOff(t *testing.T) {
	t.Parallel()
	inner := func() aipapi.ManagedEventStream {
		return aipapi.NewFixedEventStream(fastRailTextEvents())
	}
	configure := func(s *retryRecvStream) {
		s.responsePipeline.runtimeSnapshot = correctionGatesSnapshot()
		// A directly constructed pipeline has no policy-evidence emitter wiring;
		// the slow path would call the nil func once a snapshot exists.
		s.responsePipeline.policyEvidenceEmitter = func(*extensions.RequestRuntimeSnapshot) *extensions.EvidenceEmitter {
			return nil
		}
	}
	fast := runFastRailScenario(t, inner, configure)
	slow := runFastRailScenario(t, inner, func(s *retryRecvStream) {
		configure(s)
		disableFastRailOnAttempt(s)
	})

	requireFastRailParity(t, fast, slow)
	require.Equal(t, uint64(0), fast.hits, "completion-gated streams must never take the rail")
}

func TestFastRailEligibilityTruthTable(t *testing.T) {
	t.Parallel()
	facts := recvTurnFacts{}
	secureFacts := recvTurnFacts{secureTurnOK: true}

	classify := func(t *testing.T, p *responsePipeline, attempt *attemptSession, f recvTurnFacts) uint32 {
		t.Helper()
		attempt.computeFastRailEligibility(p, f)
		require.True(t, attempt.fastRailComputed)
		return attempt.fastRailMask
	}

	t.Run("unwired pipeline and attempt are fully eligible", func(t *testing.T) {
		require.Equal(t, uint32(fastRailAllBits), classify(t, newResponsePipeline(), &attemptSession{}, facts))
	})

	t.Run("nil pipeline is never eligible", func(t *testing.T) {
		require.Equal(t, uint32(0), classify(t, nil, &attemptSession{}, facts))
	})

	t.Run("traffic sink clears only the traffic bit", func(t *testing.T) {
		p := newResponsePipeline()
		p.runtimeSnapshot = extensions.NewRequestRuntimeSnapshot(hooks.New(hooks.Config{}), extensions.SnapshotOptions{
			RawCapture: &mutatingRawSink{},
		})
		require.Equal(t, uint32(fastRailAllBits&^fastRailTrafficNoop), classify(t, p, &attemptSession{}, facts))
	})

	t.Run("response part hook clears only the hook bit", func(t *testing.T) {
		p := newResponsePipeline()
		p.bus = hooks.New(hooks.Config{ResponsePartHooks: []sdkhooks.ResponsePartHook{&fastRailHook{}}})
		require.Equal(t, uint32(fastRailAllBits&^fastRailNoResponsePartHooks), classify(t, p, &attemptSession{}, facts))
	})

	t.Run("tool reactor clears only the reactor bit", func(t *testing.T) {
		p := newResponsePipeline()
		p.bus = hooks.New(hooks.Config{ToolReactors: []sdkhooks.ToolReactor{fastRailReactor{}}})
		require.Equal(t, uint32(fastRailAllBits&^fastRailNoToolReactors), classify(t, p, &attemptSession{}, facts))
	})

	t.Run("compaction detector clears only the compaction bit", func(t *testing.T) {
		p := newResponsePipeline()
		p.compaction.detector = compactiondetect.New(compactiondetect.Config{})
		require.Equal(t, uint32(fastRailAllBits&^fastRailNoCompaction), classify(t, p, &attemptSession{}, facts))
	})

	t.Run("control capture clears only the capture bit", func(t *testing.T) {
		attempt := &attemptSession{controlCapture: &controlCallCapture{}}
		require.Equal(t, uint32(fastRailAllBits&^fastRailNoControlCapture), classify(t, newResponsePipeline(), attempt, facts))
	})

	t.Run("enabled tool assembler clears the assembler bit", func(t *testing.T) {
		attempt := &attemptSession{}
		attempt.toolFinal = newToolCallAssembler([]toolcall.Finalizer{twSteerFin()}, 64*1024, steerCatalog())
		mask := classify(t, newResponsePipeline(), attempt, facts)
		require.Zero(t, mask&fastRailNoToolAssembler)
	})

	t.Run("tool validation clears only the validation bit", func(t *testing.T) {
		attempt := &attemptSession{toolValidation: &toolValidationState{}}
		require.Equal(t, uint32(fastRailAllBits&^fastRailNoToolValidation), classify(t, newResponsePipeline(), attempt, facts))
	})

	t.Run("opened final-stream observer clears only the final-obs bit", func(t *testing.T) {
		session := &extensions.FinalStreamObservationSession{}
		require.NoError(t, session.Open(context.Background(), []response.StreamObserverFactory{fastRailObserverFactory{}}, response.StreamMeta{}, response.Services{}))
		attempt := &attemptSession{finalStreamObs: session}
		require.Equal(t, uint32(fastRailAllBits&^fastRailNoFinalStreamObs), classify(t, newResponsePipeline(), attempt, facts))
	})

	t.Run("per-delta recorder on a secure turn clears only the recorder bit", func(t *testing.T) {
		p := newResponsePipeline()
		p.secureSessionRecorder = &fastRailRecorder{}
		require.Equal(t, uint32(fastRailAllBits&^fastRailRecorderBoundaryOK), classify(t, p, &attemptSession{}, secureFacts))
	})

	t.Run("per-delta recorder without a secure turn keeps the recorder bit", func(t *testing.T) {
		p := newResponsePipeline()
		p.secureSessionRecorder = &fastRailRecorder{}
		require.Equal(t, uint32(fastRailAllBits), classify(t, p, &attemptSession{}, facts))
	})

	t.Run("boundary recorder on a secure turn keeps the recorder bit", func(t *testing.T) {
		p := newResponsePipeline()
		p.secureSessionRecorder = &fastRailRecorder{boundary: true}
		p.secureStreamRecording = app.StreamRecordingBoundary
		require.Equal(t, uint32(fastRailAllBits), classify(t, p, &attemptSession{}, secureFacts))
	})

	t.Run("boundary recorder with pipeline mode unset clears only the recorder bit (split wiring)", func(t *testing.T) {
		p := newResponsePipeline()
		p.secureSessionRecorder = &fastRailRecorder{boundary: true}
		// Pipeline mode left zero: the recorder's declaration alone must not
		// keep the bit (P2-1 mirror of TestFastRail_RecorderSplitWiringTakesSlowPath).
		require.Equal(t, uint32(fastRailAllBits&^fastRailRecorderBoundaryOK), classify(t, p, &attemptSession{}, secureFacts))
	})

	t.Run("real boundary recorder on a secure turn keeps the recorder bit", func(t *testing.T) {
		p, _, _, _ := boundaryRowTestPipeline(t, app.StreamRecordingBoundary, "sess-fastrail-real-boundary")
		require.False(t, p.recorderRequiresPerDeltaStreamEvents())
		require.Equal(t, uint32(fastRailAllBits), classify(t, p, &attemptSession{}, secureFacts))
	})

	t.Run("real per-delta recorder on a secure turn clears only the recorder bit", func(t *testing.T) {
		p, _, _, _ := boundaryRowTestPipeline(t, app.StreamRecordingPerDelta, "sess-fastrail-real-perdelta")
		require.True(t, p.recorderRequiresPerDeltaStreamEvents())
		require.Equal(t, uint32(fastRailAllBits&^fastRailRecorderBoundaryOK), classify(t, p, &attemptSession{}, secureFacts))
	})

	t.Run("snapshot completion gates clear only the gates bit", func(t *testing.T) {
		p := newResponsePipeline()
		p.runtimeSnapshot = correctionGatesSnapshot()
		require.Equal(t, uint32(fastRailAllBits&^fastRailNoSnapshotGates), classify(t, p, &attemptSession{}, facts))
	})
}

// TestFastRail_ExecutePathTaken proves the rail fires on the full
// production Execute wiring: eligibility is computed at Prepare (attempt
// open) and every text delta after the committing first one is delivered
// by the rail.
func TestFastRail_ExecutePathTaken(t *testing.T) {
	t.Parallel()
	st, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	require.NoError(t, err)
	const deltas = 32
	events := []aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}}
	for range deltas {
		events = append(events, aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "x"})
	}
	events = append(events, aipapi.Event{Kind: aipapi.EventResponseFinished})
	ex := TestExecutor()
	ex.Store = st
	ex.Bus = hooks.New(hooks.Config{})
	ex.Rand = routing.NewSeededRng(42)
	ex.Backends = map[string]execbackend.Backend{
		"stub": {
			Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
			Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				return aipapi.NewFixedEventStream(events), nil
			},
		},
	}
	call := &aipapi.Call{
		Route: aipapi.RouteIntent{Selector: "stub:m"},
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "bench"}}}},
	}
	ctx := diag.EnsureCallDiag(context.Background(), call.ID, call.Session.ALegID)
	s, err := ex.Execute(ctx, call)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	rs, ok := s.(*retryRecvStream)
	require.True(t, ok)
	attempt := rs.attempt.snapshot()
	require.NotNil(t, attempt)
	require.True(t, attempt.fastRailComputed, "eligibility must be computed at attempt open (Prepare)")
	require.Equal(t, uint32(fastRailAllBits), attempt.fastRailMask)
	for {
		if _, err := s.Recv(ctx); err != nil {
			break
		}
	}
	require.Equal(t, uint64(deltas-1), rs.responsePipeline.fastRailHits.Load(),
		"every delta after the committing first must take the rail")
}

// BenchmarkFastRailTextDrain drains a snapshot-wired characterization
// stream of plain text deltas. With a runtime snapshot bound, the slow
// path pays the per-Recv decision-evidence wrap and the full
// prepare/transform/dispatch chain per delta; the fast rail skips both.
// The minimal executor benches wire no snapshot, so they cannot see this
// difference (their fixture's slow path is already allocation-free).
func BenchmarkFastRailTextDrain(b *testing.B) {
	const deltas = 512
	textEvents := func() []aipapi.Event {
		ev := make([]aipapi.Event, 0, deltas+3)
		ev = append(ev, aipapi.Event{Kind: aipapi.EventResponseStarted}, aipapi.Event{Kind: aipapi.EventMessageStarted})
		for range deltas {
			ev = append(ev, aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "x"})
		}
		return append(ev, aipapi.Event{Kind: aipapi.EventResponseFinished})
	}
	sel, err := routing.Parse("openai:gpt-4")
	if err != nil {
		b.Fatal(err)
	}
	newStream := func() *retryRecvStream {
		pipeline := newResponsePipeline()
		pipeline.runtimeSnapshot = extensions.NewRequestRuntimeSnapshot(hooks.New(hooks.Config{}), extensions.SnapshotOptions{})
		pipeline.policyEvidenceEmitter = func(*extensions.RequestRuntimeSnapshot) *extensions.EvidenceEmitter { return nil }
		s := &retryRecvStream{
			facts: testRecvTurnFacts(recvTurnFacts{
				baseline: aipapi.Call{
					Route: aipapi.RouteIntent{Selector: "openai:gpt-4"},
					Items: []aipapi.Item{textMessageItem(aipapi.RoleUser, "x")},
				},
				aLegID:  "a-fastrail-bench",
				traceID: "t-fastrail-bench",
			}),
			recovery:         &recoveryController{budget: &attemptBudget{max: 3}, sel: sel, session: &routing.SessionRoutingState{}, excluded: map[string]struct{}{}, rng: routing.NewSeededRng(1)},
			attempt:          testAttemptSlot(b2bua.BLegRecord{BLegID: "b-fastrail-bench", Seq: 1}, routing.AttemptCandidate{Key: "openai:gpt-4", Primary: routing.Primary{Backend: "openai", Model: "gpt-4"}}, authorityLifecycle{}),
			responsePipeline: pipeline,
		}
		testStoreInner(s, aipapi.NewFixedEventStream(textEvents()))
		return s
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		s := newStream()
		for {
			if _, err := s.Recv(context.Background()); err != nil {
				break
			}
		}
		_ = s.Close()
	}
}

func TestRecvContextWithDecisionEvidence_CachedPerProjection(t *testing.T) {
	t.Parallel()
	p := newResponsePipeline()
	p.runtimeSnapshot = extensions.NewRequestRuntimeSnapshot(hooks.New(hooks.Config{}), extensions.SnapshotOptions{})
	p.policyEvidenceEmitter = func(*extensions.RequestRuntimeSnapshot) *extensions.EvidenceEmitter { return nil }
	terminal := newTurnTerminal()
	parent := context.Background()

	first := p.recvContextWithDecisionEvidence(parent, recvTurnFacts{}, terminal)
	second := p.recvContextWithDecisionEvidence(parent, recvTurnFacts{}, terminal)
	require.True(t, first == second, "same parent must reuse the cached decision-evidence wrapper")

	otherParent := context.WithValue(parent, struct{ k string }{"k"}, "v")
	third := p.recvContextWithDecisionEvidence(otherParent, recvTurnFacts{}, terminal)
	require.False(t, first == third, "a new parent must rebuild the wrapper")
}
