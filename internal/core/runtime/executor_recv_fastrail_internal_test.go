package runtime

// Differential parity and eligibility truth-table tests for the
// committed-text-delta fast rail (refs #3129). Every scenario drains the
// same scripted stream twice — once with the rail enabled, once with it
// disabled on the attempt — and requires identical event sequences,
// terminal/accounting facts, accumulator contents, and retained evidence.

import (
	"context"
	"errors"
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
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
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

// fastRailReactor is a pass-through tool reactor used to prove its
// presence does not gate the rail (reactors run only for tool events).
type fastRailReactor struct{}

func (fastRailReactor) ID() string { return "fastrail-reactor" }
func (fastRailReactor) Order() int { return 0 }
func (fastRailReactor) HandleToolEvent(_ context.Context, te aipapi.ToolEvent, _ sdkhooks.ToolMeta) (sdkhooks.ToolDecision, aipapi.ToolEvent, error) {
	return sdkhooks.ToolPass, te, nil
}

// fastRailCountingReactor records every tool event it sees, so a differential
// can prove a wired reactor still observes the tool lifecycle while plain
// text deltas take the rail.
type fastRailCountingReactor struct{ calls int }

func (r *fastRailCountingReactor) ID() string { return "fastrail-counting-reactor" }
func (r *fastRailCountingReactor) Order() int { return 0 }
func (r *fastRailCountingReactor) HandleToolEvent(_ context.Context, te aipapi.ToolEvent, _ sdkhooks.ToolMeta) (sdkhooks.ToolDecision, aipapi.ToolEvent, error) {
	r.calls++
	return sdkhooks.ToolPass, te, nil
}

// fastRailRepairFin records every completed call it finalizes and rewrites
// its arguments to a fixed repaired payload, so differential runs can prove
// identical finalizer outcomes (invocation count, observed raw args, and
// the delivered rewritten lifecycle) with and without the rail.
type fastRailRepairFin struct {
	calls int
	names []string
	args  []string
}

func (f *fastRailRepairFin) ID() string { return "fastrail-repair" }
func (f *fastRailRepairFin) Order() int { return 10 }

func (f *fastRailRepairFin) Finalize(_ context.Context, call toolcall.CompletedCall, _ aipapi.ToolDef, _ []aipapi.ToolDef, _ toolcall.Meta) (toolcall.Result, error) {
	f.calls++
	f.names = append(f.names, call.ToolName)
	f.args = append(f.args, string(call.ArgsJSON))
	return toolcall.Result{
		Action:     toolcall.ActionRewrite,
		ToolName:   call.ToolName,
		ArgsJSON:   []byte(`{"q":"x","repaired":true}`),
		ReasonCode: toolcall.ReasonValidPassThrough,
	}, nil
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

// TestFastRail_AssemblerEnabledInterleavedDifferential proves the assembler
// relaxation (#3048): with a finalizer-enabled assembler on the attempt,
// post-commitment plain text deltas take the rail while the interleaved tool
// lifecycle (partial fragments, malformed accumulated args repaired by the
// finalizer, certified drain delivery) still runs on the slow path,
// producing a client-visible sequence and finalizer outcome identical to
// the rail-forced-off run.
func TestFastRail_AssemblerEnabledInterleavedDifferential(t *testing.T) {
	t.Parallel()
	events := []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: "pre "},
		{Kind: aipapi.EventTextDelta, Delta: "tool:"},
		{Kind: aipapi.EventToolCallStarted, ToolCallID: "c1", ToolName: steerToolName},
		{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "c1", ToolName: steerToolName, Delta: `{"q":`},
		{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "c1", ToolName: steerToolName, Delta: `"x"`},
		{Kind: aipapi.EventToolCallFinished, ToolCallID: "c1", ToolName: steerToolName},
		{Kind: aipapi.EventTextDelta, Delta: " after"},
		{Kind: aipapi.EventResponseFinished},
	}
	inner := func() aipapi.ManagedEventStream {
		return aipapi.NewFixedEventStream(events)
	}
	var fin *fastRailRepairFin
	configure := func(s *retryRecvStream) {
		fin = &fastRailRepairFin{}
		s.attempt.require().toolFinal = newToolCallAssembler([]toolcall.Finalizer{fin}, 64*1024, steerCatalog())
	}
	fast := runFastRailScenario(t, inner, configure)
	fastFin := *fin
	slow := runFastRailScenario(t, inner, func(s *retryRecvStream) {
		configure(s)
		disableFastRailOnAttempt(s)
	})
	slowFin := *fin

	requireFastRailParity(t, fast, slow)
	require.Equal(t, "pre tool: after", fast.text)
	// Only the pre-tool post-commitment delta takes the rail; the committed
	// tool lifecycle latches it off for the trailing delta in both runs.
	require.Equal(t, uint64(1), fast.hits)
	require.Equal(t, uint64(0), slow.hits)
	require.Equal(t, 1, fastFin.calls)
	require.Equal(t, fastFin, slowFin, "finalizer outcomes diverged")
	require.Equal(t, []string{steerToolName}, fastFin.names)
	require.Equal(t, []string{`{"q":"x"`}, fastFin.args, "finalizer must observe the malformed accumulated args")
	// The repaired args, not the malformed fragments, reach the client.
	require.Contains(t, fast.toolArgs, "repaired")
}

// TestFastRail_AssemblerPendingStateBlocksPerEvent pins the per-event
// rechecks that make skipping assembler ingest for a plain text delta
// sequence-equivalent: the rail fires with an enabled assembler whose drain
// is empty, and refuses while certified drain work (drain events or a
// standing drain error), a failed enrollment (initErr, which fails every
// event before the kind switch), an armed correction hold, or withholding
// owns the attempt.
func TestFastRail_AssemblerPendingStateBlocksPerEvent(t *testing.T) {
	t.Parallel()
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
	attempt := s.attempt.require()
	asm := newToolCallAssembler([]toolcall.Finalizer{twSteerFin()}, 64*1024, steerCatalog())
	require.True(t, asm.enabled())
	attempt.toolFinal = asm

	fastRailRecvNext(t, s)
	fastRailRecvNext(t, s)
	require.Equal(t, "a", fastRailRecvNext(t, s).Delta) // commits the turn

	ctx := context.Background()
	facts := receiveRequestFacts(s)
	rail := func(delta string) bool {
		t.Helper()
		return tryFastRailTextDelta(ctx, facts, attempt, s.terminal, s.recovery, s.responsePipeline, &s.attempt, aipapi.Event{Kind: aipapi.EventTextDelta, Delta: delta})
	}

	require.True(t, rail("b"), "enabled assembler with empty drain must not gate the rail")
	require.Equal(t, uint64(1), s.responsePipeline.fastRailHits.Load())

	asm.enqueue(aipapi.Event{Kind: aipapi.EventToolCallFinished, ToolCallID: "c1", ToolName: steerToolName})
	require.False(t, rail("c"), "pending certified drain must block the rail")
	_, _ = asm.popDrain()

	asm.drainErr = errors.New("finalizer failed")
	require.False(t, rail("d"), "standing drain error must block the rail")
	asm.drainErr = nil

	asm.drainReceipts = []*toolReleaseFragment{nil}
	require.False(t, rail("d2"), "owed release receipts must block the rail")
	asm.drainReceipts = nil

	attempt.toolFinal = &toolCallAssembler{initErr: errors.New("enrollment failed")}
	require.False(t, rail("e"), "init-error assembler must block the rail")
	attempt.toolFinal = asm

	attempt.withholdMu.Lock()
	attempt.correctionHold = correctionHold{state: correctionHoldArmed}
	attempt.withholdMu.Unlock()
	require.False(t, rail("f"), "armed correction hold must block the rail")
	attempt.withholdMu.Lock()
	attempt.correctionHold = correctionHold{}
	attempt.withholdMu.Unlock()

	attempt.withholding.Store(true)
	require.False(t, rail("g"), "withholding attempt must block the rail")
	attempt.withholding.Store(false)

	require.True(t, rail("h"), "rail must fire again once pending assembler state clears")
	require.Equal(t, uint64(2), s.responsePipeline.fastRailHits.Load())
}

// TestFastRail_InitErrAssemblerEndToEnd pins the failed-enrollment gate
// through the real Recv loop, complementing the direct rail calls above:
// an initErr assembler computes a fully eligible mask at attempt open (the
// assembler is no longer an open bit), yet the rail never delivers a delta
// for it — the per-event blocksTextDeltaFastRail recheck refuses and the
// slow path's ingest surfaces the enrollment failure instead. The second
// subtest swaps the failed assembler in only after commitment, the one
// shape where the per-event recheck (not first-event ingest failure) is
// what stands between delivery and the rail.
func TestFastRail_InitErrAssemblerEndToEnd(t *testing.T) {
	t.Parallel()
	errInit := errors.New("enrollment failed")
	initErrAssembler := func() *toolCallAssembler { return &toolCallAssembler{initErr: errInit} }
	installAssembler := func(attempt *attemptSession, asm *toolCallAssembler) {
		attempt.sidebandMu.Lock()
		attempt.toolFinal = asm
		attempt.sidebandMu.Unlock()
	}

	t.Run("initErr assembler at open computes an eligible mask but Recv fails closed", func(t *testing.T) {
		t.Parallel()
		events := []aipapi.Event{
			{Kind: aipapi.EventResponseStarted},
			{Kind: aipapi.EventMessageStarted},
			{Kind: aipapi.EventTextDelta, Delta: "a"},
			{Kind: aipapi.EventResponseFinished},
		}
		s := newCharacterizationStream(t, aipapi.NewFixedEventStream(events))
		t.Cleanup(func() { _ = s.Close() })
		attempt := s.attempt.require()
		installAssembler(attempt, initErrAssembler())

		require.True(t, attempt.fastRailEligibleMask(s.responsePipeline, receiveRequestFacts(s)),
			"failed enrollment is not an attempt-open bit; eligibility alone must not deliver")
		_, err := s.Recv(context.Background())
		require.ErrorIs(t, err, errInit)
		require.Equal(t, uint64(0), s.responsePipeline.fastRailHits.Load())
	})

	t.Run("initErr assembler after commitment blocks the rail through Recv", func(t *testing.T) {
		t.Parallel()
		events := []aipapi.Event{
			{Kind: aipapi.EventResponseStarted},
			{Kind: aipapi.EventMessageStarted},
			{Kind: aipapi.EventTextDelta, Delta: "a"},
			{Kind: aipapi.EventTextDelta, Delta: "b"},
			{Kind: aipapi.EventResponseFinished},
		}
		s := newCharacterizationStream(t, aipapi.NewFixedEventStream(events))
		t.Cleanup(func() { _ = s.Close() })
		attempt := s.attempt.require()
		installAssembler(attempt, newToolCallAssembler([]toolcall.Finalizer{twSteerFin()}, 64*1024, steerCatalog()))

		fastRailRecvNext(t, s)
		fastRailRecvNext(t, s)
		require.Equal(t, "a", fastRailRecvNext(t, s).Delta) // commits the turn

		installAssembler(attempt, initErrAssembler())
		_, err := s.Recv(context.Background())
		require.ErrorIs(t, err, errInit, "the rail must refuse so the slow path surfaces the enrollment failure")
		require.Equal(t, uint64(0), s.responsePipeline.fastRailHits.Load())
	})
}

// requireAttemptPristineForRewire fails loudly when old carries any state
// that newAttemptSession does not accept through attemptSessionInput (or
// re-derives), because installValidatedAssemblerAttempt replaces the whole
// session: calling it after the first Recv would silently drop that state.
// Every install site runs in fixture setup before the first Recv, where the
// old attempt is constructor-fresh apart from the Input fields the helper
// copies. Caller must hold old.recvMu (see installValidatedAssemblerAttempt).
func requireAttemptPristineForRewire(t *testing.T, old *attemptSession) {
	t.Helper()
	const premise = "installValidatedAssemblerAttempt must run before the first Recv on a pristine attempt"

	old.usageMu.Lock()
	require.Empty(t, old.internalUsageKeys, premise)
	require.Empty(t, old.accumulatedUsage, premise)
	require.Empty(t, old.usageEvidence, premise)
	require.Empty(t, old.usageEvidenceOrder, premise)
	require.Empty(t, old.usageConflicts, premise)
	old.usageMu.Unlock()

	old.economicMu.Lock()
	require.Empty(t, old.economicObservations, premise)
	require.Empty(t, old.economicIdentities, premise)
	require.Empty(t, old.economicConflicts, premise)
	require.Empty(t, old.economicRetentionConflicts, premise)
	require.False(t, old.evidenceCaptureLoss.present, premise)
	old.economicMu.Unlock()

	old.checkpointMu.Lock()
	require.Empty(t, old.checkpointPending, premise)
	require.Empty(t, old.checkpointOrder, premise)
	require.Empty(t, old.checkpointDeferred, premise)
	require.Empty(t, old.checkpointDeferredOrder, premise)
	require.NoError(t, old.checkpointErr, premise)
	require.False(t, old.checkpointCapacityDiagnosticPending, premise)
	require.False(t, old.checkpointCapacityDiagnosticEmitted, premise)
	require.Zero(t, old.checkpointCapacityDiagnosticSemantics, premise)
	require.Zero(t, old.checkpointCapacityDiagnosticRevision, premise)
	old.checkpointMu.Unlock()

	old.checkpointLocalMu.Lock()
	require.Empty(t, old.localCheckpointHeads, premise)
	require.Empty(t, old.localCheckpointHashes, premise)
	require.True(t, old.checkpointLastFlush.IsZero(), premise)
	old.checkpointLocalMu.Unlock()

	old.billingMu.Lock()
	require.False(t, old.billingLegRecorded, premise)
	require.False(t, old.boundaryDrained, premise)
	old.billingMu.Unlock()

	// The capture is re-derived from controlTool by the constructor, so a
	// pristine old attempt must not yet carry capture observations.
	old.controlMu.Lock()
	require.Nil(t, old.controlCapture, premise)
	require.Nil(t, old.controlOutcome, premise)
	require.False(t, old.controlHandled, premise)
	require.False(t, old.controlReleased, premise)
	old.controlMu.Unlock()

	old.withholdMu.Lock()
	require.False(t, old.withheld.required, premise)
	require.Empty(t, old.withheld.events, premise)
	require.Equal(t, correctionHoldUnarmed, old.correctionHold.state, premise)
	require.Empty(t, old.correctionHold.events, premise)
	require.False(t, old.hasDeferredError, premise)
	require.Equal(t, deferredTerminalNone, old.deferredKind, premise)
	require.NoError(t, old.deferredRecvErr, premise)
	old.withholdMu.Unlock()

	require.Nil(t, old.pendingCancelCause.Load(), premise)
	require.False(t, old.terminalizing.Load(), premise)
	require.False(t, old.withholding.Load(), premise)
	require.False(t, old.innerSlot.Load().hasEnded(), premise)
	select {
	case <-old.forceClose:
		require.FailNow(t, premise, "old attempt forceClose is already closed")
	default:
	}
	if old.terminal != nil {
		require.False(t, old.terminal.Owner().State().IsTerminal(), premise)
	}
	require.Zero(t, old.cancelResult, premise)
	require.NoError(t, old.callerGoneDrainErr, premise)
	require.Zero(t, old.switchIdentity, premise)
	require.Zero(t, old.switchDigestKey, premise)
	require.Nil(t, old.launchPermit.Load(), premise)
	require.Nil(t, old.financial, premise)
	require.Nil(t, old.transport, premise)
	require.Nil(t, old.recordCancellationFn, premise)
	require.Nil(t, old.appendBillingLegStrict, premise)
	require.Zero(t, old.terminalFlushBudget, premise)
	require.False(t, old.producedVisible, premise)
	require.False(t, old.producedReasoning, premise)
	require.Empty(t, old.toolOutputCallIDs, premise)
	require.Zero(t, old.fastRailMask, premise)
	require.False(t, old.fastRailComputed, premise)
	require.False(t, old.fastRailDisabled, premise)
}

// installValidatedAssemblerAttempt rewires s onto a production-constructed
// attempt carrying a binding (validation-enrolled) assembler. Building the
// session through newAttemptSession mirrors executor/open-attempt wiring:
// the constructor derives attempt.toolValidation from toolFinal.validation
// (attempt_session.go), so the attempt is validated exactly when production
// co-wires an assembler. Directly poking toolFinal onto a bare attempt
// (as the older assembler tests do) leaves toolValidation nil and cannot
// prove the rail fires on a real agentic attempt.
//
// The rewire replaces the whole session, so it is only sound before the
// first Recv: it snapshots the mutable accounting tracker under
// accountingMu while holding recvMu (proving no receive is in flight) and
// requires every other piece of session state newAttemptSession would drop
// to still be zero (requireAttemptPristineForRewire).
func installValidatedAssemblerAttempt(t *testing.T, s *retryRecvStream, finalizers []toolcall.Finalizer) *toolCallAssembler {
	t.Helper()
	turn := policydecision.NewTurn(policydecision.TurnFacts{})
	s.facts.recvViews.PolicyTurn = turn
	asm := newTurnToolCallAssembler(policydecision.WithTurn(context.Background(), turn), finalizers, 64*1024, steerCatalog())
	require.NotNil(t, asm)
	require.NotNil(t, asm.validation, "fixture premise: a binding assembler carries validation state")
	old := s.attempt.require()
	require.True(t, old.recvMu.TryLock(), "installValidatedAssemblerAttempt must be called before the first Recv (a receive is in flight)")
	defer old.recvMu.Unlock()
	requireAttemptPristineForRewire(t, old)
	old.accountingMu.Lock()
	accounting := old.accounting
	old.accountingMu.Unlock()
	sess := newAttemptSession(attemptSessionInput{
		inner: old.loadInner(), streamDisposed: old.streamDisposed,
		bleg: old.bleg, cand: old.cand, authority: old.authority, aScope: old.aScope,
		traceID: old.traceID, requestID: old.requestID, structuralCause: old.structuralCause,
		promptCache: old.promptCache, boundaryScope: old.boundaryScope,
		billingCallID: old.billingCallID, submissionID: old.submissionID,
		billingStoreID: old.billingStoreID, billingCallState: old.billingCallState,
		accounting: accounting, boundary: old.boundary, controlTool: old.controlTool,
		toolFinal:             asm,
		promptCacheSource:     old.promptCacheSource,
		promptCacheController: old.promptCacheController,
		finalStreamObs:        old.finalStreamObs,
		recordAttemptLoggedFn: old.recordAttemptLoggedFn,
		emitBackendEgressFn:   old.emitBackendEgressFn,
		appendBillingLegFn:    old.appendBillingLegFn,
		now:                   old.now,
		billingEnabled:        old.billingEnabled,
		operatorRateRef:       old.operatorRateRef,
		billingWorkload:       old.billingWorkload,
		observeBillingLeg:     old.observeBillingLeg,
		appendBillingLeg:      old.appendBillingLeg,
		finalizeBilling:       old.finalizeBilling,
		finalizeBillingV2:     old.finalizeBillingV2,
		observationSink:       old.observationSink,
	})
	require.NotNil(t, sess.toolValidation, "production constructor must derive toolValidation from toolFinal")
	testInstallSlot(&s.attempt, sess)
	return asm
}

// TestFastRail_ValidatedAssemblerFiresOnTextDeltas is the regression test for
// the production-wiring gap: an assembler-enabled attempt built the way the
// executor builds it always carries toolValidation (derived from the binding
// assembler), so a rail gated on toolValidation == nil never fires on real
// agentic traffic even though the synthetic bare-attempt tests pass. Plain
// text deltas must take the rail with full parity against the slow path.
func TestFastRail_ValidatedAssemblerFiresOnTextDeltas(t *testing.T) {
	t.Parallel()
	events := []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: "a"},
		{Kind: aipapi.EventTextDelta, Delta: "b"},
		{Kind: aipapi.EventTextDelta, Delta: "c"},
		{Kind: aipapi.EventResponseFinished},
	}
	inner := func() aipapi.ManagedEventStream { return aipapi.NewFixedEventStream(events) }
	startedAt := time.Unix(1699, 0)
	configure := func(s *retryRecvStream) {
		s.attempt.require().accounting = newAttemptAccountingTracker(startedAt)
		installValidatedAssemblerAttempt(t, s, []toolcall.Finalizer{bindingContractFinalizer{enrolled: true}})
	}
	fast := runFastRailScenario(t, inner, configure)
	slow := runFastRailScenario(t, inner, func(s *retryRecvStream) {
		configure(s)
		disableFastRailOnAttempt(s)
	})

	requireFastRailParity(t, fast, slow)
	require.Equal(t, startedAt, fast.accounting.RequestStartedAt, "validated fixture must preserve the attempt accounting tracker")
	require.Equal(t, "abc", fast.text)
	require.Equal(t, uint64(2), fast.hits, "post-commitment deltas on a validated assembler attempt must take the rail")
	require.Equal(t, uint64(0), slow.hits)
}

// TestFastRail_ValidatedAssemblerObservesClientEventAtCallBoundary pins the
// attempt's slow-path accounting order on the rail's committed path. With
// validation wired (the production agentic shape) the slow path defers
// observeAccountingClientEvent to observeClientFacing and stamps affinity
// with the clock value taken at that call boundary; without validation the
// dispatch pre-step observes the client event first. An injected clock makes
// the two positions distinguishable, so dropping or reordering the validation
// branch turns the matching subtest red.
func TestFastRail_ValidatedAssemblerObservesClientEventAtCallBoundary(t *testing.T) {
	t.Parallel()
	startedAt := time.Unix(1699, 0)
	base := time.Unix(1800, 0)
	for _, tc := range []struct {
		name      string
		validated bool
		wantCall  int
	}{
		{"validated attempt uses the observeClientFacing clock boundary", true, 2},
		{"bare attempt uses the dispatch pre-step clock boundary", false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			events := []aipapi.Event{
				{Kind: aipapi.EventResponseStarted},
				{Kind: aipapi.EventMessageStarted},
				{Kind: aipapi.EventTextDelta, Delta: "a"},
				{Kind: aipapi.EventResponseFinished},
			}
			s := newCharacterizationStream(t, aipapi.NewFixedEventStream(events))
			t.Cleanup(func() { _ = s.Close() })
			if tc.validated {
				installValidatedAssemblerAttempt(t, s, []toolcall.Finalizer{bindingContractFinalizer{enrolled: true}})
			} else {
				s.attempt.require().toolFinal = newToolCallAssembler([]toolcall.Finalizer{twSteerFin()}, 64*1024, steerCatalog())
			}
			fastRailRecvNext(t, s)
			fastRailRecvNext(t, s)
			require.Equal(t, "a", fastRailRecvNext(t, s).Delta)
			attempt := s.attempt.require()
			attempt.accountingMu.Lock()
			attempt.accounting = newAttemptAccountingTracker(startedAt)
			attempt.accountingMu.Unlock()
			var calls []time.Time
			s.responsePipeline.now = func() time.Time {
				now := base.Add(time.Duration(len(calls)) * time.Second)
				calls = append(calls, now)
				return now
			}
			ok := tryFastRailTextDelta(context.Background(), receiveRequestFacts(s), attempt, s.terminal, s.recovery, s.responsePipeline, &s.attempt, aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "b"})
			require.True(t, ok)
			require.GreaterOrEqual(t, len(calls), tc.wantCall+1)
			require.Equal(t, calls[tc.wantCall], attempt.accountingSnapshot().FirstMeaningfulTokenAt, "accounting client observation must use the slow path's clock boundary")
		})
	}
}

// TestFastRail_ValidatedAssemblerInterleavedDifferential extends the
// assembler relaxation (#3048) to the production-validated shape: binding
// assembler (finalizer repair + validation enrollment) with a plain text
// delta before the tool lifecycle taking the rail, and the full tool
// lifecycle (fragments, repair rewrite, certified drain) on the slow path
// with outcomes identical to the rail-forced-off run.
func TestFastRail_ValidatedAssemblerInterleavedDifferential(t *testing.T) {
	t.Parallel()
	events := []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: "pre "},
		{Kind: aipapi.EventTextDelta, Delta: "tool:"},
		{Kind: aipapi.EventToolCallStarted, ToolCallID: "c1", ToolName: steerToolName},
		{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "c1", ToolName: steerToolName, Delta: `{"q":`},
		{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "c1", ToolName: steerToolName, Delta: `"x"`},
		{Kind: aipapi.EventToolCallFinished, ToolCallID: "c1", ToolName: steerToolName},
		{Kind: aipapi.EventTextDelta, Delta: " after"},
		{Kind: aipapi.EventResponseFinished},
	}
	inner := func() aipapi.ManagedEventStream { return aipapi.NewFixedEventStream(events) }
	var fin *fastRailRepairFin
	configure := func(s *retryRecvStream) {
		fin = &fastRailRepairFin{}
		installValidatedAssemblerAttempt(t, s, []toolcall.Finalizer{fin, bindingContractFinalizer{enrolled: true}})
	}
	fast := runFastRailScenario(t, inner, configure)
	fastFin := *fin
	slow := runFastRailScenario(t, inner, func(s *retryRecvStream) {
		configure(s)
		disableFastRailOnAttempt(s)
	})
	slowFin := *fin

	requireFastRailParity(t, fast, slow)
	require.Equal(t, "pre tool: after", fast.text)
	require.Equal(t, uint64(1), fast.hits, "only the pre-tool post-commitment delta takes the rail")
	require.Equal(t, uint64(0), slow.hits)
	require.Equal(t, 1, fastFin.calls)
	require.Equal(t, fastFin, slowFin, "finalizer outcomes diverged")
	require.Equal(t, []string{`{"q":"x"`}, fastFin.args, "finalizer must observe the malformed accumulated args")
	require.Contains(t, fast.toolArgs, "repaired")
}

// TestFastRail_AssemblerActiveCallInterleavedDifferential pins the
// pre-commitment assembler shape the interleaved test cannot reach: a tool
// call that starts (and is held in the assembler's active map) before the
// turn commits. The first text delta commits on the slow path; the next
// takes the rail while the call is still active, because assembler ingest
// for a plain text delta is state-free regardless of map contents; the
// first committed tool event latches the rail off and the held args still
// reach the finalizer intact.
func TestFastRail_AssemblerActiveCallInterleavedDifferential(t *testing.T) {
	t.Parallel()
	events := []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventToolCallStarted, ToolCallID: "c1", ToolName: steerToolName},
		{Kind: aipapi.EventTextDelta, Delta: "a "},
		{Kind: aipapi.EventTextDelta, Delta: "b"},
		{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "c1", ToolName: steerToolName, Delta: `{"q":"x"}`},
		{Kind: aipapi.EventToolCallFinished, ToolCallID: "c1", ToolName: steerToolName},
		{Kind: aipapi.EventTextDelta, Delta: " after"},
		{Kind: aipapi.EventResponseFinished},
	}
	for _, tc := range []struct {
		name    string
		install func(t *testing.T, s *retryRecvStream, fin *fastRailRepairFin)
	}{
		{"bare assembler", func(_ *testing.T, s *retryRecvStream, fin *fastRailRepairFin) {
			s.attempt.require().toolFinal = newToolCallAssembler([]toolcall.Finalizer{fin}, 64*1024, steerCatalog())
		}},
		{"validated assembler", func(t *testing.T, s *retryRecvStream, fin *fastRailRepairFin) {
			installValidatedAssemblerAttempt(t, s, []toolcall.Finalizer{fin, bindingContractFinalizer{enrolled: true}})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			inner := func() aipapi.ManagedEventStream { return aipapi.NewFixedEventStream(events) }
			var fin *fastRailRepairFin
			configure := func(s *retryRecvStream) {
				fin = &fastRailRepairFin{}
				tc.install(t, s, fin)
			}
			fast := runFastRailScenario(t, inner, configure)
			fastFin := *fin
			slow := runFastRailScenario(t, inner, func(s *retryRecvStream) {
				configure(s)
				disableFastRailOnAttempt(s)
			})
			slowFin := *fin

			requireFastRailParity(t, fast, slow)
			require.Equal(t, "a b after", fast.text)
			require.Equal(t, uint64(1), fast.hits, "the delta after commitment must take the rail even with a call held active")
			require.Equal(t, uint64(0), slow.hits)
			require.Equal(t, 1, fastFin.calls)
			require.Equal(t, fastFin, slowFin, "finalizer outcomes diverged")
			require.Equal(t, []string{`{"q":"x"}`}, fastFin.args)
		})
	}
}

// TestFastRail_ToolReactorPresentStillFiresOnText proves a wired tool
// reactor does not gate the rail: reactors only run in the transform tool
// branch (ToolEventFromEvent is false for a plain text delta), so text
// deltas take the rail while the reactor still observes tool events in the
// interleaved lifecycle.
func TestFastRail_ToolReactorPresentStillFiresOnText(t *testing.T) {
	t.Parallel()
	events := []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: "a"},
		{Kind: aipapi.EventTextDelta, Delta: "b"},
		{Kind: aipapi.EventToolCallStarted, ToolCallID: "c1", ToolName: steerToolName},
		{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "c1", ToolName: steerToolName, Delta: `{}`},
		{Kind: aipapi.EventToolCallFinished, ToolCallID: "c1", ToolName: steerToolName},
		{Kind: aipapi.EventTextDelta, Delta: "c"},
		{Kind: aipapi.EventResponseFinished},
	}
	inner := func() aipapi.ManagedEventStream { return aipapi.NewFixedEventStream(events) }
	var reactor *fastRailCountingReactor
	configure := func(s *retryRecvStream) {
		reactor = &fastRailCountingReactor{}
		s.responsePipeline.bus = hooks.New(hooks.Config{ToolReactors: []sdkhooks.ToolReactor{reactor}})
	}
	fast := runFastRailScenario(t, inner, configure)
	fastReactorCalls := reactor.calls
	slow := runFastRailScenario(t, inner, func(s *retryRecvStream) {
		configure(s)
		disableFastRailOnAttempt(s)
	})

	requireFastRailParity(t, fast, slow)
	require.Equal(t, uint64(1), fast.hits, "the post-commitment text delta before the tool lifecycle must take the rail")
	require.Equal(t, uint64(0), slow.hits)
	require.Equal(t, fastReactorCalls, reactor.calls, "reactor invocations diverged")
	require.Equal(t, 3, reactor.calls, "reactor must still observe started/args/finished")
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

	t.Run("tool reactor keeps every bit", func(t *testing.T) {
		p := newResponsePipeline()
		p.bus = hooks.New(hooks.Config{ToolReactors: []sdkhooks.ToolReactor{fastRailReactor{}}})
		require.Equal(t, uint32(fastRailAllBits), classify(t, p, &attemptSession{}, facts))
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

	t.Run("tool validation keeps every bit", func(t *testing.T) {
		attempt := &attemptSession{toolValidation: &toolValidationState{}}
		require.Equal(t, uint32(fastRailAllBits), classify(t, newResponsePipeline(), attempt, facts))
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
