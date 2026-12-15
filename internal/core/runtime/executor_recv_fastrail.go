package runtime

// Committed-text-delta fast rail (refs #3129).
//
// Once output is committed, retries and failovers are legally forbidden, so
// the receive loop's per-event fencing, buffering, and correction machinery
// has provably converged to no-ops for a plain text delta. The fast rail
// delivers such a delta by replicating, in the slow path's order, only the
// stages that still have observable effects for it, and gating off (taking
// the unchanged slow path) whenever any other stage could fire.
//
// Eligibility is a bitmask computed ONCE per attempt at attempt open
// (readyAttempt.Prepare, after final-stream observation opens) from the
// actual pipeline wiring, with a lazy fallback on the receive loop for
// sessions that never passed through Prepare. Any doubt leaves the bit
// clear and the attempt never takes the rail. The mask is latched off
// permanently on the first committed non-text event or receive error: that
// event re-engages slow stages (tool assembly, gates, correction holds)
// whose state would have to be re-proven quiescent before fast delivery
// could resume, and plain-text purity is the only stream shape the rail
// exists for. Non-text events before commitment do not latch: the rail is
// only ever evaluated in the committed state, so a lifecycle prefix can
// never poison it.
//
// Disposition of every slow-path stage a backend EventTextDelta traverses,
// in order (prepareRecvEvent -> transformClientEvent -> dispatch ->
// observeClientFacing). REPLICATED means the fast rail performs the same
// call in the same relative order; GATED means a wiring bit or per-event
// condition that must hold for the rail, each of which makes the stage a
// no-op; NO-OP means the stage itself early-returns for a text delta:
//
//   - Recv preamble drains (pending publication, correction hold, tool
//     certified drain, gate drain, recovery drain, deferred terminal work):
//     the rail sits AFTER this iteration's preamble, so reaching it proves
//     every queue was empty for this receive. Per-event recheck of the
//     pending/gate/recovery queues is kept anyway (fastRailQueuesEmpty).
//   - consumeContinuationLifecycleMarker: already executed by the slow loop
//     immediately before the rail's position; its flag-clearing effect for
//     a text delta therefore happens exactly once either way.
//   - observeAccountingBackendEvent: REPLICATED (sets firstRemoteEventAt).
//   - observeLocalProviderEvent (metering boundary accumulator): REPLICATED.
//   - observeProducedOutput: REPLICATED (sets producedVisible; the
//     correction rails and empty-visible-turn signal read it exactly once
//     per event, here as in prepare).
//   - usage-delta dedupe / observeAccountingUsage / noteCallerGoneLiveEvidence
//     / emitUsage: NO-OP, each early-returns unless kind is UsageDelta.
//   - emitTraffic (BTP and PTC legs): GATED by the traffic-noop bit
//     alone (the snapshot is assigned once at pipeline construction, so
//     the bundle's noop-ness cannot change mid-stream).
//   - divertControlCall: GATED by the no-control-capture bit (capture is
//     derived once at session construction and never replaced, so the
//     attempt-open bit cannot go stale). Response-part hooks are
//     deliberately NOT rechecked per event: the bus slices are immutable
//     after hooks.New (internal/core/hooks/bus.go) and the runtime
//     snapshot is frozen for its lifetime
//     (internal/core/extensions/snapshot.go), so the attempt-open bit
//     cannot go stale.
//   - tool assembler ingest (finalizers, steer gate): GATED by the
//     assembler-owned per-event recheck
//     (toolCallAssembler.blocksTextDeltaFastRail). For a plain text
//     delta ingest is provably state-free: validateBindingEvent skips
//     non-protected events, the kind switch's default returns unheld
//     before any assembler map is read or written, and the steer gate is
//     provably nil (toolNameCorrectionGateForEvent only builds one for
//     EventToolCallFinished). Two assembler states still divert a text
//     delta on the slow path and stay gated: a failed enrollment (initErr)
//     is enabled and fails EVERY event before the kind switch, so the
//     per-event recheck refuses; and pending certified
//     drain work (drain events, their receipts, or a standing drain error)
//     is delivered or surfaced by the preamble before the next backend
//     read, so the per-event recheck refuses while any is pending. The
//     active/passThrough/completed/omitted/refusing maps are not read by
//     the text-delta branch and are unchanged by skipping it; the first
//     committed tool event still latches the rail off and runs the slow
//     path, which owns all later tool lifecycle and drain ordering.
//   - tool policies / reactors (transform tool branch): unreachable for a
//     text delta (ToolEventFromEvent is false; its only call sites are
//     inside that branch), so a wired reactor does not gate the rail.
//   - RunResponsePartHooks: GATED by the no-response-part-hooks bit. Hooks
//     run on every event and may rewrite or reject it; the hook seam's
//     scratch-owned event is never touched by the rail (nothing is
//     retained by pointer into scratch on either path).
//   - completion gates: GATED per event by an empty gate resolution for
//     this call's context (the same resolution transformClientEvent would
//     compute), plus the snapshot-gates bit at attempt open. With gates the
//     slow path BUFFERS text deltas instead of releasing them.
//   - correction holds / withholding (empty-visible-turn + tool-name
//     correction rails): GATED per event while the hold is armed or still
//     owns frames (!correctionHoldOpen) and while withholding; either would
//     retain the frame for a later correction decision instead of
//     dispatching it. armCorrectionHoldForAttempt already ran for this
//     iteration, and it never arms once committed. The released/overflowed
//     AND drained state is the one deliberate exception: correctionHoldOpen
//     is false there, yet routeCorrectionHeldFrame would still append the
//     frame and pop it at the next iteration's top within the same Recv
//     call. That hop is a pure pass-through -- no backend read, client
//     return, or stage execution intervenes, produced-output facts are
//     replicated by the rail exactly as prepare recorded them on the slow
//     path, and ordering is identical -- so bypassing it is
//     sequence-equivalent (pinned by
//     TestFastRail_CorrectionHoldReleasedDrainedPassThrough). Gating on
//     the released state instead would disable the rail for every attempt
//     that ever armed a hold, since release happens on first visible
//     output and the state never resets.
//   - dispatch pre-step observeAccountingClientEvent + recoverPolicy
//     observation: REPLICATED in whichever order the attempt's
//     toolValidation selects. Validation presence is not a gate: a
//     binding assembler always co-wires the validation state
//     (newAttemptSession derives it from toolFinal), so gating on it
//     would disable the rail on every real agentic attempt. With
//     validation the slow path defers accounting-client/recovery to
//     observeClientFacing's release tail (after local-customer
//     observation, traffic-final and checkToolRelease, all no-ops for
//     this event) and stamps affinity with the now value taken at the
//     observeClientFacing call boundary; the rail mirrors that order
//     and that clock assignment. Without validation the slow path runs
//     them at the dispatch pre-step, before local-customer observation.
//   - observeLocalCustomerEvent: REPLICATED.
//   - final-stream observation stages (both): GATED by the no-slots bit at
//     attempt open plus a per-event HasActiveSlots recheck, mirroring the
//     stages' own early-return condition. An active observer could reject
//     the event fail-closed; the rail never guesses its verdict.
//   - secure-session recorder: GATED per event by BOTH authorities, plus
//     the attempt-open bit mirroring them. The slow path's skip authority
//     is the PIPELINE mode (secureStreamRecording == Boundary makes
//     recordClientFacingEvidence skip the per-delta call for coalesced
//     deltas, standing outcome and clock untouched); only under a
//     per-delta pipeline mode does it call the recorder, reset the
//     recording outcome, and spend a clock tick building evidence. So the
//     rail requires (a) pipeline mode == Boundary whenever a recorder is
//     present on a secure turn, AND (b) the recorder's own declaration
//     RequiresPerDeltaStreamEvents() == false. Split wiring (boundary
//     recorder + pipeline mode unset) therefore takes the slow path: the
//     recorder's self-declaration alone never suffices (P2-1). Boundary-
//     mode recorders (#3128) implement the declaration; production
//     composition feeds one streamMode variable to both the recorder
//     option and the executor field, so both authorities agree there.
//     Coordination with #3128: either landing order merges, because the
//     requirement is read from the recorder at evaluation time, never
//     cached from config.
//   - compaction preservation/notification: GATED by the no-compaction
//     bit alone (the detector is frozen at pipeline construction); a
//     detector could rewrite the released event.
//   - checkToolRelease: NO-OP via the !protectedToolEvent gate (rail
//     events are never protected), whether or not validation is wired;
//     receipts only exist for protected tool events, which latch the
//     rail off and take the slow path.
//   - rememberClientEvent: REPLICATED (customer accumulator append,
//     meaningful-content fact, dropped-event count; locking preserved so
//     concurrent terminal snapshots stay race-free).
//   - commitAffinityIfOutput: REPLICATED (once-only inside).
//   - markOutputCommittedForAttempt: REPLICATED (already committed; the
//     store and attempt/TTFT notifications are idempotent).
//   - Deferred Recv latch (operator-termination overwrite,
//     noteReleasedClientFrame, baseline release): UNCHANGED. The rail
//     returns through the same defer as the slow path.
//
// Publication fence: the rail runs only in the state where the slow path's
// fence and pending machinery are provably no-ops for this receive — the
// loop-top pending drain already converged this iteration, no candidate is
// staged or activated (per-event check), the publication window is open,
// the attempt is the slot's current attempt, and receive is still the
// single Recv goroutine (retryRecvStream contract), so nothing can stage a
// candidate between the check and the return. Errors and every non-text
// kind take the slow path byte-for-byte.

import (
	"context"
	"errors"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	secureapp "github.com/aiproxer/aiproxer/internal/core/securesession/app"
	coretraffic "github.com/aiproxer/aiproxer/internal/core/traffic"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// Fast-rail eligibility bits, computed once per attempt from actual wiring.
// Every bit must be set for the rail; any doubt leaves its bit clear.
const (
	fastRailTrafficNoop uint32 = 1 << iota
	fastRailNoResponsePartHooks
	fastRailNoCompaction
	fastRailNoControlCapture
	fastRailNoFinalStreamObs
	fastRailRecorderBoundaryOK
	fastRailNoSnapshotGates
)

const fastRailAllBits = fastRailTrafficNoop | fastRailNoResponsePartHooks |
	fastRailNoCompaction | fastRailNoControlCapture |
	fastRailNoFinalStreamObs | fastRailRecorderBoundaryOK |
	fastRailNoSnapshotGates

// perDeltaStreamRecorder is the optional capability a boundary-granularity
// recorder (#3128) implements to declare that text deltas need no per-delta
// recording call. Absence of the capability means per-delta recording is
// required — the conservative default while #3128 plumbing is absent.
type perDeltaStreamRecorder interface {
	RequiresPerDeltaStreamEvents() bool
}

// recorderRequiresPerDeltaStreamEvents reports whether the wired secure
// recorder consumes one RecordPostHookStreamEvent call per text delta.
func (p *responsePipeline) recorderRequiresPerDeltaStreamEvents() bool {
	if p == nil || p.secureSessionRecorder == nil {
		return false
	}
	if rec, ok := p.secureSessionRecorder.(perDeltaStreamRecorder); ok {
		return rec.RequiresPerDeltaStreamEvents()
	}
	return true
}

// recorderBlocksFastRail reports whether the slow path would perform a
// per-delta recording call for this turn that the rail must not skip. Both
// authorities must clear: the pipeline mode is the slow path's own skip
// authority (Boundary skips coalesced deltas), and the recorder must also
// declare it needs no per-delta events. Split wiring (boundary recorder +
// pipeline mode unset) blocks here even though the recorder declares
// boundary, because the slow path would still call it, reset the recording
// outcome, and spend a clock tick (P2-1).
func (p *responsePipeline) recorderBlocksFastRail(facts recvTurnFacts) bool {
	if p == nil || p.secureSessionRecorder == nil || !facts.secureTurnOK {
		return false
	}
	return p.secureStreamRecording != secureapp.StreamRecordingBoundary || p.recorderRequiresPerDeltaStreamEvents()
}

// computeFastRailEligibility snapshots the attempt-open wiring into the
// attempt's eligibility mask. It is total: nil pipeline or attempt leaves
// the mask zero (never eligible). Called from readyAttempt.Prepare before
// publication, or lazily by the receive loop's first evaluation.
func (a *attemptSession) computeFastRailEligibility(p *responsePipeline, facts recvTurnFacts) {
	if a == nil {
		return
	}
	var mask uint32
	if p != nil {
		if p.runtimeSnapshot == nil || coretraffic.PortBundleFromSnapshot(p.runtimeSnapshot).EmitIsNoop() {
			mask |= fastRailTrafficNoop
		}
		_, _, responseParts, _ := p.bus.HookChainLengths()
		if responseParts == 0 {
			mask |= fastRailNoResponsePartHooks
		}
		// Tool reactors are not a bit: they run only in the transform tool
		// branch, which a plain text delta never reaches (header).
		if !p.compactionActive() {
			mask |= fastRailNoCompaction
		}
		if a.controlCapture == nil {
			mask |= fastRailNoControlCapture
		}
		// The tool assembler and tool validation are not open bits: a
		// healthy assembler ingests a plain text delta state-free, tool
		// validation selects the accounting-client order the rail
		// replicates (see header), and the assembler's per-event
		// blocksTextDeltaFastRail owns failed enrollment and pending drain
		// work.
		if a.finalStreamObs == nil || !a.finalStreamObs.HasSlots() {
			mask |= fastRailNoFinalStreamObs
		}
		if p.secureSessionRecorder == nil || !facts.secureTurnOK ||
			(p.secureStreamRecording == secureapp.StreamRecordingBoundary && !p.recorderRequiresPerDeltaStreamEvents()) {
			mask |= fastRailRecorderBoundaryOK
		}
		if p.runtimeSnapshot == nil || len(p.runtimeSnapshot.CompletionGates()) == 0 {
			mask |= fastRailNoSnapshotGates
		}
	}
	a.fastRailMask = mask
	a.fastRailComputed = true
}

// fastRailEligibleMask reports whether the attempt-open mask is fully set
// and the rail has not been latched off, computing the mask on first use.
func (a *attemptSession) fastRailEligibleMask(p *responsePipeline, facts recvTurnFacts) bool {
	if a == nil {
		return false
	}
	if !a.fastRailComputed {
		a.computeFastRailEligibility(p, facts)
	}
	return a.fastRailMask == fastRailAllBits && !a.fastRailDisabled
}

// disableFastRail latches the rail off permanently for this attempt.
func (a *attemptSession) disableFastRail() {
	if a != nil {
		a.fastRailDisabled = true
	}
}

// fastRailPerEventRechecksClear reports whether every per-event condition
// that would divert a committed text delta from the fast rail is clear:
// no withholding or correction hold, no assembler failed enrollment or
// pending certified drain work, no completion gates for this context, a
// recorder that does not block the rail, no active final-stream observers,
// and every drain queue empty. It is the single definition shared by
// tryFastRailTextDelta (which has the delta in hand) and
// retryRecvStream.EventReady (which must prove the following Recv would not
// divert through a buffering stage), so the two can never drift apart.
// Wiring-only gates (traffic noop, compaction, control capture,
// response-part hooks, snapshot gates) stay attempt-open mask bits because
// those authorities are frozen at pipeline/session construction (see the
// file header).
func fastRailPerEventRechecksClear(ctx context.Context, facts recvTurnFacts, attempt *attemptSession, p *responsePipeline) bool {
	if attempt.isWithholding() || attempt.correctionHoldOpen() {
		return false
	}
	// An enabled assembler ingests a plain text delta state-free, but a
	// failed enrollment fails every event before the kind switch and
	// pending certified drain work is preamble-delivered before the next
	// backend read; either forces the slow path for this delta. The
	// predicate lives on the assembler, which owns the ingest control
	// flow it mirrors.
	if attempt.toolCallAssembler().blocksTextDeltaFastRail() {
		return false
	}
	if len(p.completionGatesForTransform(ctx)) > 0 {
		return false
	}
	if p.recorderBlocksFastRail(facts) {
		return false
	}
	if attempt.finalStreamObs != nil && attempt.finalStreamObs.HasActiveSlots() {
		return false
	}
	if !p.fastRailQueuesEmpty() {
		return false
	}
	return true
}

// tryFastRailTextDelta delivers one backend text delta through the fast
// rail when every eligibility condition holds, replicating the observable
// slow-path effects in order (see the file header). It reports false to
// take the unchanged slow path; a false return has no side effects.
//
// It is a free function, not a retryRecvStream method: the facade carries
// only event-stream control methods (turn/recv ownership ratchet in
// internal/archtest), so the pipeline and stream attempt slot it needs are
// passed explicitly.
func tryFastRailTextDelta(ctx context.Context, facts recvTurnFacts, attempt *attemptSession, terminal *turnTerminal, recovery *recoveryController, pipeline *responsePipeline, streamAttempt *attemptSlot, ev aipapi.Event) bool {
	p := pipeline
	if p == nil || attempt == nil || terminal == nil {
		return false
	}
	if ev.Kind != aipapi.EventTextDelta || protectedToolEvent(ev) {
		return false
	}
	if !terminal.committed() || terminal.finished() {
		return false
	}
	if ctx == nil || ctx.Err() != nil {
		return false
	}
	if errors.Is(terminal.executionErr(attempt), leglifecycle.ErrOperatorTerminated) {
		return false
	}
	if streamAttempt.publicationIsClosed() || streamAttempt.snapshot() != attempt {
		return false
	}
	if !attempt.fastRailEligibleMask(p, facts) {
		return false
	}
	if !fastRailPerEventRechecksClear(ctx, facts, attempt, p) {
		return false
	}

	// Replicated slow-path effects, in the slow path's relative order. The
	// nowTime calls mirror the slow path's four call points so injected
	// clocks observe the same sequence: backend observation, then (in
	// the validated branch) the observeClientFacing call-boundary stamp,
	// accounting-client and recovery observation, with affinity stamped
	// by the call-boundary value; without validation, accounting-client
	// and recovery run at the dispatch pre-step and affinity takes the
	// fourth call (see header).
	p.toolRelease.current = nil
	attempt.observeAccountingBackendEvent(p.nowTime(), ev)
	attempt.observeLocalProviderEvent(ev)
	attempt.observeProducedOutput(ev)
	if attempt.toolValidation != nil {
		commitNow := p.nowTime()
		attempt.observeLocalCustomerEvent(ev)
		attempt.observeAccountingClientEvent(p.nowTime(), ev)
		if recovery != nil && recovery.recoverPolicy != nil {
			recovery.recoverPolicy.ObserveClientEvent(ev, p.nowTime())
		}
		p.rememberClientEvent(ev)
		p.commitAffinityIfOutput(ctx, recovery, facts.traceID, attempt, commitNow, ev)
	} else {
		attempt.observeAccountingClientEvent(p.nowTime(), ev)
		if recovery != nil && recovery.recoverPolicy != nil {
			recovery.recoverPolicy.ObserveClientEvent(ev, p.nowTime())
		}
		attempt.observeLocalCustomerEvent(ev)
		p.rememberClientEvent(ev)
		p.commitAffinityIfOutput(ctx, recovery, facts.traceID, attempt, p.nowTime(), ev)
	}
	terminal.markOutputCommittedForAttempt(ev, attempt, recovery)
	p.fastRailHits.Add(1)
	return true
}
