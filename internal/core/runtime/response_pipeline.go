package runtime

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	secureapp "github.com/aiproxer/aiproxer/internal/core/securesession/app"
	coreterm "github.com/aiproxer/aiproxer/internal/core/terminal"
	accountingstream "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/streamusage"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/compaction"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/completion"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// responsePipeline owns mutable evidence and client-event state for one logical
// response. Recv is the only writer during normal streaming; eventsMu gives
// terminal/Close a short, coherent snapshot boundary. It has no terminal or
// commitment authority.
type responsePipeline struct {
	eventsMu sync.Mutex

	// Concrete response-side dependencies are captured at composition time. No
	// request operation needs the broad Executor service surface.
	bus                      *hooks.Bus
	log                      *slog.Logger
	now                      func() time.Time
	runtimeSnapshot          *extensions.RequestRuntimeSnapshot
	extensionMetrics         extensions.StageMetrics
	policyDiagnostics        bool
	policyEvidenceEmitter    func(*extensions.RequestRuntimeSnapshot) *extensions.EvidenceEmitter
	streamUsage              *accountingstream.Reconstructor
	secureSessionRecorder    secureapp.GateRecording
	secureSessionMetrics     SecureSessionMetrics
	secureRecordingMandatory bool
	// secureStreamRecording is the turn-immutable stream-evidence
	// granularity copied from the executor at pipeline construction.
	secureStreamRecording  secureapp.StreamRecordingMode
	backends               map[string]execbackend.Backend
	compaction             compactionResponseState
	observerPanicReports   *ObserverPanicReports
	compactionServices     compaction.Services
	promptCacheMaintenance PromptCacheMaintenance
	completionBufferLimits completion.BufferLimits

	customer *customerEvidenceAccumulator
	// seenEvents retains only the evidence events a terminal or settlement
	// consumer reads back: usage deltas (in order), tool boundaries, items,
	// and lifecycle frames. Everything else about released events is kept
	// as compact facts in retained (counts and omit-terminal flags).
	seenEvents  []aipapi.Event
	retained    retainedEventState
	visibleText strings.Builder

	toolRelease toolReleaseState
	gateBuf     []queuedReleaseEvent
	gateDrain   []queuedReleaseEvent
	gateLive    bool

	recoverDrain []aipapi.Event

	// hookEvent is the addressable copy of the in-flight client event that the
	// response-part hook seam may rewrite. Recv is the pipeline's single writer
	// during streaming, so the event is retained once per response instead of
	// being moved to the heap for every delivered event.
	hookEvent aipapi.Event

	// pending owns this turn's private pending-completion publication state as one
	// cohesive value: the prepared bounded candidate, the once-only accepted
	// publication claim, the refreshed customer usage, and the already-observed
	// events that still have to reach the client in canonical order. It is held
	// until the accepted normal request-terminal winner publishes it, and dropped
	// whole by every other path. The zero value is already correct, so a directly
	// constructed pipeline needs no allocation ceremony and every seam is total.
	pending pendingPublicationState

	// toolClass and committedTools live for the logical response. The active
	// attempt's assembler/finalizer remains on attemptSession and is replaced
	// with every B-leg.
	toolClass      toolEventClassificationState
	committedTools []aipapi.ToolEvent

	// compactionOpenMeta is request-side response correlation carried into the
	// final release seam. It is response evidence, not terminal authority.
	compactionOpenMeta compaction.PreservationMeta

	// recordingOutcome is the last typed secure-recording result. It lets the
	// caller apply replacement/terminal policy without a second hard-stop flag.
	recordingOutcome responseRecordingOutcome

	// continuationLifecyclePending marks the next B-leg as a continuation of
	// the already-started logical response. Its provider lifecycle markers must
	// not be published a second time to the client-facing stream.
	continuationLifecyclePending bool

	lastAuthorityUsage aipapi.Event
	lastCustomerUsage  aipapi.Event
	keepwarmArmOnce    sync.Once

	// recvProjection is the last frozen-facts receive projection and the parent
	// context it was derived from. Written only by Recv, which is
	// single-goroutine by contract.
	recvProjection recvProjection

	// recvGatesCurrent marks that recvProjection was refreshed by the
	// in-flight Recv call, so its cached completion gates describe this
	// call's context chain. Recv clears it on entry; projectedRecvContext
	// sets it. Written only by Recv, single-goroutine by contract.
	recvGatesCurrent bool

	// fastRailHits counts committed text deltas delivered by the fast rail
	// (executor_recv_fastrail.go). Written by Recv, read by tests/diagnostics.
	fastRailHits atomic.Uint64

	terminalSnapshot func() (committed, accountingFinalized bool)
	customerUsageFn  func(context.Context, string, []aipapi.Event) aipapi.Event

	continuationObserver   routing.ContinuationSurfaceObserver
	continuationSuppressed bool
}

// recvProjection is the last context projection Recv built from the frozen
// request facts, together with the parent context it was derived from. It owns
// its own update so the memo stays one cohesive value on the pipeline.
type recvProjection struct {
	parent context.Context
	ctx    context.Context
	// gates is the completion-gates resolution of ctx, computed once when
	// the projection is built. Every context Recv derives from the
	// projection for this stream (decision-evidence wrappers included)
	// resolves the snapshot value identically, because none of the layers
	// between parent, projection, and wrapper writes the snapshot key.
	gates    []completion.Gate
	gatesSet bool
	// decCtx is the decision-evidence wrapping of ctx for one terminal,
	// computed once with the projection (see recvContextWithDecisionEvidence).
	decCtx      context.Context
	decTerminal *turnTerminal
	decSet      bool
}

// lookup returns the projection already built for parent, if any.
func (m *recvProjection) lookup(parent context.Context) (context.Context, bool) {
	if sameContextValue(m.parent, parent) {
		return m.ctx, true
	}
	return nil, false
}

// remember records the projection derived from parent.
func (m *recvProjection) remember(parent, projected context.Context) {
	m.parent, m.ctx = parent, projected
	m.gates, m.gatesSet = nil, false
	m.decCtx, m.decTerminal, m.decSet = nil, nil, false
}

// projectedRecvContext returns the frozen-facts projection of parent, reusing the
// projection built for the previous receive when the caller passes the same
// parent context again.
//
// A projection is a pure function of the frozen request facts plus the parent it
// is derived from: every fact-owned key is overwritten with the frozen value, and
// every other key still resolves through the parent chain at read time. Facts are
// frozen for the logical response, so one projection serves every delivered event
// of that parent instead of re-cloning the request view maps and rebuilding the
// value chain per event. Cancellation still propagates, because the reused
// projection is derived from that same parent.
func (p *responsePipeline) projectedRecvContext(parent context.Context, facts recvTurnFacts) context.Context {
	if p == nil {
		return parent
	}
	if projected, ok := p.recvProjection.lookup(parent); ok {
		p.recvGatesCurrent = true
		return projected
	}
	projected := facts.projectContext(parent, p.log)
	p.recvProjection.remember(parent, projected)
	p.recvProjection.gates = p.completionGatesFromContext(projected)
	p.recvProjection.gatesSet = true
	p.recvGatesCurrent = true
	return projected
}

// recvContextWithDecisionEvidence returns the projected receive context with
// the decision-evidence seam installed, reusing the wrapper built with the
// projection for this parent and terminal. The evidence depends only on the
// pipeline's immutable runtime snapshot and the terminal pointer (its
// committed source reads the live atomic), never on the per-Recv facts, so
// one wrapper serves every Recv of the same parent context instead of paying
// three context.WithValue layers plus the evidence allocation per call.
// Written only by Recv, single-goroutine by contract, like the projection.
func (p *responsePipeline) recvContextWithDecisionEvidence(parent context.Context, facts recvTurnFacts, terminal *turnTerminal) context.Context {
	if p == nil {
		return parent
	}
	if _, ok := p.recvProjection.lookup(parent); ok && p.recvProjection.decSet && p.recvProjection.decTerminal == terminal {
		p.recvGatesCurrent = true
		return p.recvProjection.decCtx
	}
	projected := p.projectedRecvContext(parent, facts)
	dec := p.withDecisionEvidence(projected, terminal)
	p.recvProjection.decCtx = dec
	p.recvProjection.decTerminal = terminal
	p.recvProjection.decSet = true
	return dec
}

// sameContextValue reports whether two contexts are the same value. Comparing
// interfaces panics when the dynamic type is not comparable, so a parent whose
// type is not comparable reports a miss and is projected again rather than
// risking that panic on the receive path.
func sameContextValue(a, b context.Context) bool {
	if a == nil || b == nil {
		return false
	}
	ta := reflect.TypeOf(a)
	return ta == reflect.TypeOf(b) && ta.Comparable() && a == b
}

func newResponsePipeline(openMeta ...compaction.PreservationMeta) *responsePipeline {
	p := &responsePipeline{customer: newCustomerEvidenceAccumulator()}
	if len(openMeta) > 0 {
		p.compactionOpenMeta = openMeta[0]
	}
	return p
}

func newResponsePipelineForExecutor(executor *Executor, openMeta ...compaction.PreservationMeta) *responsePipeline {
	return newResponsePipelineWithCompaction(executor, newCompactionResponseState(executor), openMeta...)
}

// newResponsePipelineWithCompaction builds a pipeline from an explicit
// compaction selection: the frozen per-turn binding for a normal turn, the
// executor-level consumers for a legacy caller, or the inheriting selection
// for an interleaved continuation.
func newResponsePipelineWithCompaction(executor *Executor, state compactionResponseState, openMeta ...compaction.PreservationMeta) *responsePipeline {
	p := newResponsePipeline(openMeta...)
	if executor == nil {
		return p
	}
	p.log = executor.Log
	p.bus = executor.Bus
	p.now = executor.now
	p.runtimeSnapshot = executor.RuntimeSnapshot
	p.extensionMetrics = executor.ExtensionMetrics
	p.policyDiagnostics = executor.PolicyDiagnosticsEnabled
	p.policyEvidenceEmitter = executor.policyEvidenceEmitter
	p.streamUsage = executor.StreamUsage
	p.secureSessionRecorder = executor.SecureSessionRecorder
	p.secureSessionMetrics = executor.SecureSessionMetrics
	p.secureRecordingMandatory = executor.SecureSessionRecordingMandatory
	p.secureStreamRecording = executor.SecureSessionStreamRecording
	p.backends = executor.Backends
	p.compaction = state
	p.observerPanicReports = executor.ObserverPanicReports
	if executor.RuntimeSnapshot != nil {
		p.compactionServices.State = executor.RuntimeSnapshot.State()
	}
	p.compactionServices.BackgroundAux = executor.BackgroundAux
	p.promptCacheMaintenance = executor.PromptCacheMaintenance
	p.completionBufferLimits = executor.CompletionBufferLimits
	return p
}

// compactionResponseState is the cohesive per-response compaction selection.
// An inactive response (no detector) skips compaction work entirely; the zero
// value is exactly that, so a directly constructed pipeline needs no ceremony.
type compactionResponseState struct {
	detector   CompactionDetector
	preservers []compaction.Preserver
	observers  []compaction.Observer
}

func newCompactionResponseState(executor *Executor) compactionResponseState {
	if executor == nil {
		return compactionResponseState{}
	}
	st := compactionResponseState{detector: executor.CompactionDetector}
	if executor.RuntimeSnapshot != nil {
		st.preservers = executor.RuntimeSnapshot.CompactionPreservers()
		st.observers = executor.RuntimeSnapshot.CompactionObservers()
	}
	return st
}

// compactionResponseStateForBinding narrows a per-turn binding to the response
// selection. A nil or inactive binding yields the inactive zero state, so an
// unadmitted turn copies no consumer slices at all.
func compactionResponseStateForBinding(b *compactionTurnBinding) compactionResponseState {
	if b == nil {
		return compactionResponseState{}
	}
	return compactionResponseState{detector: b.detector, preservers: b.preservers, observers: b.observers}
}

// compactionActive reports whether this response has a frozen active binding.
func (p *responsePipeline) compactionActive() bool {
	return p != nil && p.compaction.detector != nil
}

func completionBufferLimitsFor(p *responsePipeline) completion.BufferLimits {
	if p == nil {
		return completion.BufferLimits{}
	}
	return p.completionBufferLimits
}

func (p *responsePipeline) ensure() {
	if p == nil {
		return
	}
	if p.customer == nil {
		p.customer = newCustomerEvidenceAccumulator()
	}
}

// bound reports whether the production stream hooks have been installed. The
// assembly paths bind them immediately after constructing the stream; the
// guarded fallback is only for focused tests that build retryRecvStream
// literals directly.
func (p *responsePipeline) bound() bool {
	if p == nil {
		return false
	}
	p.eventsMu.Lock()
	defer p.eventsMu.Unlock()
	return p.terminalSnapshot != nil
}

func (p *responsePipeline) bindTerminalSnapshot(snapshot func() (bool, bool)) {
	if p == nil || snapshot == nil {
		return
	}
	p.eventsMu.Lock()
	p.terminalSnapshot = snapshot
	p.eventsMu.Unlock()
}

func (p *responsePipeline) bindCustomerUsage(fn func(context.Context, string, []aipapi.Event) aipapi.Event) {
	if p == nil {
		return
	}
	p.eventsMu.Lock()
	p.customerUsageFn = fn
	p.eventsMu.Unlock()
}

func (p *responsePipeline) rememberInternalUsage(ev aipapi.Event) {
	if p == nil {
		return
	}
	p.eventsMu.Lock()
	p.seenEvents = append(p.seenEvents, ev)
	p.eventsMu.Unlock()
}

func (p *responsePipeline) rememberClientEvent(ev aipapi.Event) {
	if p == nil {
		return
	}
	p.eventsMu.Lock()
	p.ensure()
	if ev.Kind == aipapi.EventResponseFinished {
		for _, seen := range p.seenEvents {
			if seen.Kind == aipapi.EventResponseFinished {
				p.eventsMu.Unlock()
				return
			}
		}
	}
	if p.customer != nil {
		p.customer.ObserveReleased(ev)
	} else if ev.Kind == aipapi.EventTextDelta {
		p.visibleText.WriteString(ev.Delta)
	}
	if tool, ok := aipapi.ToolEventFromEvent(ev); ok {
		p.committedTools = append(p.committedTools, tool)
	}
	p.retained.noteOmit(ev)
	if ev.Kind == aipapi.EventToolCallArgsDelta && p.retained.absorbArgs(ev) {
		p.eventsMu.Unlock()
		return
	}
	if retained, ok := p.retainedEventLocked(ev); ok {
		if ev.Kind == aipapi.EventToolCallArgsDelta {
			p.retained.finalize(p.seenEvents)
		}
		p.seenEvents = append(p.seenEvents, retained)
		if ev.Kind == aipapi.EventToolCallArgsDelta {
			p.retained.openArgs(ev, len(p.seenEvents)-1)
		}
	} else {
		p.retained.dropped++
	}
	p.eventsMu.Unlock()
}

// retainedEventLocked reports the event worth retaining in seenEvents, or
// false when the event is fully represented by compact facts: text and
// reasoning deltas feed the customer accumulator and the omit facts, and
// every other dropped kind is counted but never read back in order. Usage
// deltas, tool boundaries, items, and lifecycle frames are retained whole
// because their consumers read identity, names, payloads, or ordering.
// Consecutive args deltas for one call coalesce to one marker carrying the
// concatenated fragment bytes: the pending-action collector upserts the same
// fact per fragment and output counters sum the same bytes, so one marker per
// consecutive run is equivalent for both, while a new call or any tool-name
// change (including empty after named) starts its own marker.
func (p *responsePipeline) retainedEventLocked(ev aipapi.Event) (aipapi.Event, bool) {
	switch ev.Kind {
	case aipapi.EventUsageDelta, aipapi.EventToolCallStarted, aipapi.EventToolCallFinished,
		aipapi.EventItem, aipapi.EventResponseStarted, aipapi.EventMessageStarted,
		aipapi.EventResponseFinished:
		return ev, true
	case aipapi.EventToolCallArgsDelta:
		marker := ev
		marker.Delta = ""
		return marker, true
	}
	return aipapi.Event{}, false
}

// retainedEventState is the compact fact bundle for released events that are
// not retained in seenEvents: the dropped-event count behind the accumulator
// snapshot total, the omit-terminal meaningful-content flags, and the open
// tool-args run whose fragments accumulate into one retained marker.
type retainedEventState struct {
	dropped         int
	meaningfulText  bool
	meaningfulOther bool
	argsRun         strings.Builder
	argsRunOpen     bool
	argsRunCallID   string
	argsRunName     string
	argsRunMarker   int
}

func (s *retainedEventState) reset() {
	*s = retainedEventState{}
}

// noteOmit records the compact facts assessOmittedFinish needs from events
// that are not retained: non-whitespace text, and default-kind events
// aipapi.OutputCommitted counts as visible. Reasoning and tool-args kinds
// never count there, and tool boundaries are read from the retained events
// in order.
func (s *retainedEventState) noteOmit(ev aipapi.Event) {
	switch ev.Kind {
	case aipapi.EventTextDelta:
		if strings.TrimSpace(ev.Delta) != "" {
			s.meaningfulText = true
		}
	case aipapi.EventReasoningDelta, aipapi.EventReasoningOpaqueDelta, aipapi.EventReasoningPart,
		aipapi.EventToolCallArgsDelta, aipapi.EventToolCallStarted, aipapi.EventToolCallFinished:
	default:
		if aipapi.OutputCommitted(ev) {
			s.meaningfulOther = true
		}
	}
}

// absorbArgs folds one args fragment into the open run when it continues the
// same call with exactly the same tool name. Exact equality, not an
// empty-name wildcard, keeps per-fragment pending-collector resolution
// uniform within a run: every fragment in a run shares one raw name, so a
// conflicting-name fragment cannot absorb a following empty-name fragment
// that would resolve through the trusted name index on its own. Any name
// change (empty-after-named or named-after-empty) breaks the run.
func (s *retainedEventState) absorbArgs(ev aipapi.Event) bool {
	if !s.argsRunOpen || s.argsRunCallID != ev.ToolCallID || ev.ToolName != s.argsRunName {
		return false
	}
	s.argsRun.WriteString(ev.Delta)
	s.dropped++
	return true
}

// openArgs starts a run for the marker event just appended at marker.
func (s *retainedEventState) openArgs(ev aipapi.Event, marker int) {
	s.argsRun.WriteString(ev.Delta)
	s.argsRunOpen = true
	s.argsRunCallID = ev.ToolCallID
	s.argsRunName = ev.ToolName
	s.argsRunMarker = marker
}

// finalize stamps the concatenated fragment bytes onto the open args marker
// in seen and closes the run. Snapshot seams call it so retained args events
// always carry their full bytes when observed.
func (s *retainedEventState) finalize(seen []aipapi.Event) {
	if !s.argsRunOpen {
		return
	}
	if s.argsRunMarker >= 0 && s.argsRunMarker < len(seen) {
		seen[s.argsRunMarker].Delta = s.argsRun.String()
	}
	s.argsRun = strings.Builder{}
	s.argsRunOpen = false
	s.argsRunCallID = ""
	s.argsRunName = ""
	s.argsRunMarker = -1
}

// meaningfulContent reports whether any released event carries meaningful
// omitted-finish content: the compact flags for dropped kinds, plus a scan of
// the retained events for literals seeded directly into seenEvents.
func (s *retainedEventState) meaningfulContent(seen []aipapi.Event) bool {
	if s.meaningfulText || s.meaningfulOther {
		return true
	}
	for _, ev := range seen {
		switch ev.Kind {
		case aipapi.EventTextDelta:
			if strings.TrimSpace(ev.Delta) != "" {
				return true
			}
		case aipapi.EventReasoningDelta, aipapi.EventReasoningOpaqueDelta, aipapi.EventReasoningPart,
			aipapi.EventToolCallArgsDelta, aipapi.EventToolCallStarted, aipapi.EventToolCallFinished:
		default:
			if aipapi.OutputCommitted(ev) {
				return true
			}
		}
	}
	return false
}

// omitMeaningfulContent reports the retained meaningful-content facts under
// the pipeline lock.
func (p *responsePipeline) omitMeaningfulContent() bool {
	if p == nil {
		return false
	}
	p.eventsMu.Lock()
	defer p.eventsMu.Unlock()
	return p.retained.meaningfulContent(p.seenEvents)
}

func (p *responsePipeline) usageEventsSnapshot() []aipapi.Event {
	if p == nil {
		return nil
	}
	p.eventsMu.Lock()
	defer p.eventsMu.Unlock()
	return tokenAccountingUsageEvents(append([]aipapi.Event(nil), p.seenEvents...))
}

// seenEventsCopy returns a snapshot of the retained evidence events: usage
// deltas, tool boundaries, items, and lifecycle frames in released order.
// Dropped text/reasoning deltas are represented by the customer accumulator
// and the compact omit facts instead of retained events.
func (p *responsePipeline) seenEventsCopy() []aipapi.Event {
	if p == nil {
		return nil
	}
	p.eventsMu.Lock()
	defer p.eventsMu.Unlock()
	p.retained.finalize(p.seenEvents)
	return append([]aipapi.Event(nil), p.seenEvents...)
}

func (p *responsePipeline) clearClientAccumulators() {
	if p == nil {
		return
	}
	p.eventsMu.Lock()
	defer p.eventsMu.Unlock()
	p.ensure()
	p.seenEvents = nil
	p.retained.reset()
	p.visibleText.Reset()
	if p.customer != nil {
		p.customer.resetContent()
	}
}

// clearToolClassification drops correlation for an attempt transition or
// terminal cleanup. The logical committed-tool evidence remains available for
// the successful-turn keep-warm handoff.
func (p *responsePipeline) clearToolClassification() {
	if p == nil {
		return
	}
	p.toolClass.clear()
}

func clearAttemptToolState(p *responsePipeline, attempt *attemptSession) {
	if attempt != nil {
		attempt.discardSidebandState()
	}
	if p != nil {
		p.clearToolClassification()
	}
}

// clearAttemptState is the attempt-retirement cleanup chokepoint. It extends the
// existing ordinary tool cleanup with the private pending-completion publication,
// so Close, cancellation, attempt loss, and replacement dispose the prepared
// candidate, the staged batch, and the undelivered drain together.
//
// It is deliberately NOT reached from the winning attempt's ordinary normal
// cleanup: a legitimately winning pending snapshot survives until its accepted
// callback, its activation, or its own retirement path disposes it.
func (p *responsePipeline) clearAttemptState(attempt *attemptSession) {
	clearAttemptToolState(p, attempt)
	p.discardPendingCompletion()
}

func (p *responsePipeline) enrichToolEvent(te *aipapi.ToolEvent) {
	if p != nil {
		p.toolClass.enrich(te)
	}
}

func (p *responsePipeline) forgetToolClassification(id string) {
	if p != nil {
		p.toolClass.forget(id)
	}
}

func (p *responsePipeline) observeToolFinalName(id string, ev aipapi.Event) {
	if p != nil {
		p.toolClass.observeFinalName(id, ev)
	}
}

func (p *responsePipeline) rememberEffectiveTool(id string, ev aipapi.ToolEvent) {
	if p != nil {
		p.toolClass.rememberEffective(id, ev)
	}
}

func (p *responsePipeline) committedToolEventsSnapshot() []aipapi.ToolEvent {
	if p == nil {
		return nil
	}
	p.eventsMu.Lock()
	defer p.eventsMu.Unlock()
	return append([]aipapi.ToolEvent(nil), p.committedTools...)
}

func (p *responsePipeline) recordingBlocksReplacement() bool {
	if p == nil {
		return false
	}
	p.eventsMu.Lock()
	defer p.eventsMu.Unlock()
	return p.recordingOutcome == responseRecordingMandatoryPostCommitFailure
}

func (p *responsePipeline) setRecordingOutcome(outcome responseRecordingOutcome) {
	if p == nil {
		return
	}
	p.eventsMu.Lock()
	p.recordingOutcome = outcome
	p.eventsMu.Unlock()
}

func (p *responsePipeline) markContinuationLifecyclePending() {
	if p == nil {
		return
	}
	p.eventsMu.Lock()
	p.continuationLifecyclePending = true
	// Snapshot the attempt boundary now: the newly published attempt has
	// released nothing yet, so the current cumulative text is exactly the prior
	// attempts' share. Every continuation re-snapshots, so the boundary always
	// names the start of the current attempt. A nil customer is a no-op; the
	// boundary stays unset and the projection falls back to the cumulative
	// text.
	p.customer.markAttemptBoundary()
	p.eventsMu.Unlock()
}

func (p *responsePipeline) consumeContinuationLifecycleMarker(ev aipapi.Event) bool {
	if p == nil {
		return false
	}
	p.eventsMu.Lock()
	defer p.eventsMu.Unlock()
	if !p.continuationLifecyclePending {
		return false
	}
	if ev.Kind == aipapi.EventResponseStarted || ev.Kind == aipapi.EventMessageStarted {
		return true
	}
	p.continuationLifecyclePending = false
	return false
}

// continuationLifecyclePendingNow reports whether the next started event
// would be consumed as a continuation lifecycle marker (see
// consumeContinuationLifecycleMarker) without consuming it. The recv
// readiness peek needs this: a buffered started event is not a
// deliverable-event guarantee while the marker is pending, because Recv
// would eat it and loop back to a blocking inner read.
func (p *responsePipeline) continuationLifecyclePendingNow() bool {
	if p == nil {
		return false
	}
	p.eventsMu.Lock()
	defer p.eventsMu.Unlock()
	return p.continuationLifecyclePending
}

// resetForReplacement clears evidence whose lifetime is one B-leg. Gate and
// recovery queues intentionally remain untouched; their ordering spans the
// logical response even when the backend attempt changes.
func (p *responsePipeline) resetForReplacement() {
	if p == nil {
		return
	}
	// A replacement retires the current attempt, so its private candidate, staged
	// batch, and drain are disposed before the new B-leg is prepared.
	p.discardPendingCompletion()
	p.eventsMu.Lock()
	p.ensure()
	p.seenEvents = nil
	p.retained.reset()
	p.visibleText.Reset()
	p.lastAuthorityUsage = aipapi.Event{}
	p.lastCustomerUsage = aipapi.Event{}
	if p.customer != nil {
		p.customer.resetContent()
	}
	p.eventsMu.Unlock()
}

// boundaryContentSnapshot returns the released content builders' current
// contents for a boundary-mode secure-session record. Lock order matches
// rememberClientEvent: eventsMu before the accumulator mutex.
func (p *responsePipeline) boundaryContentSnapshot() (text, reasoning, toolArgs string) {
	if p == nil {
		return "", "", ""
	}
	p.eventsMu.Lock()
	defer p.eventsMu.Unlock()
	p.ensure()
	if p.customer != nil {
		text, reasoning, toolArgs, _ = p.customer.Snapshot()
		return text, reasoning, toolArgs
	}
	return p.visibleText.String(), "", ""
}

func (p *responsePipeline) releasedOutputText() string {
	if p == nil {
		return ""
	}
	p.eventsMu.Lock()
	defer p.eventsMu.Unlock()
	p.ensure()
	if p.customer != nil {
		text, _, _, _ := p.customer.Snapshot()
		return text
	}
	return p.visibleText.String()
}

// attemptLocalOutputText reports the assistant text released since the latest
// continuation boundary, for progress detection only. Delivery, accounting,
// and history keep reading the cumulative accumulators.
//
// The customer buffer is append-only between a boundary snapshot and the next
// reset, so the boundary is always a prefix of the current text. A boundary
// that is not a prefix can only mean the buffer was replaced without a reset,
// in which case the cumulative text is returned unchanged.
func (p *responsePipeline) attemptLocalOutputText() string {
	if p == nil {
		return ""
	}
	p.eventsMu.Lock()
	defer p.eventsMu.Unlock()
	p.ensure()
	if p.customer != nil {
		return p.customer.attemptText()
	}
	return p.visibleText.String()
}

// resolveCustomerUsage prefers a reconstruction from released customer
// content, then the last synthesized customer event, and finally a
// provider-stripped shell. Provider/operator evidence is never imported into
// the customer plane except for that empty shell.
func (p *responsePipeline) resolveCustomerUsage(ctx context.Context, usageEv aipapi.Event) aipapi.Event {
	if p == nil {
		return customerPlaneUsageEvent(usageEv)
	}
	p.eventsMu.Lock()
	reconstructor := p.customerUsageFn
	last := p.lastCustomerUsage
	p.eventsMu.Unlock()
	if reconstructor != nil {
		if ev := reconstructor(ctx, p.releasedOutputText(), p.contentEvents()); ev.Kind != "" {
			return ev
		}
	}
	if reconstructor == nil && p.streamUsage != nil {
		if result, err := p.streamUsage.Reconstruct(ctx, accountingstream.Input{OutputText: p.releasedOutputText(), Events: p.contentEvents()}); err == nil && len(result.Events) > 0 {
			return customerPlaneUsageEvent(mergeUsageEventsForClient(result.Events, true))
		}
	}
	if last.Kind != "" {
		return last
	}
	out := customerPlaneUsageEvent(usageEv)
	if out.Kind == "" && usageEv.Kind != "" {
		return aipapi.Event{Kind: aipapi.EventUsageDelta}
	}
	return out
}

func (p *responsePipeline) resolveCustomerUsageForTerminal(ctx context.Context, usageEv aipapi.Event, request requestTerminalFacts) aipapi.Event {
	if p == nil {
		return customerPlaneUsageEvent(usageEv)
	}
	p.eventsMu.Lock()
	reconstructor := p.customerUsageFn
	p.eventsMu.Unlock()
	if reconstructor != nil {
		return p.resolveCustomerUsage(ctx, usageEv)
	}
	if p.streamUsage != nil {
		result, err := p.streamUsage.Reconstruct(ctx, accountingstream.Input{
			Call: aipapi.CloneCall(request.call), OutputText: p.releasedOutputText(), Events: p.contentEvents(),
		})
		if err != nil && p.log != nil {
			p.log.DebugContext(ctx, "customer stream usage reconstruction", "error", err)
		}
		if len(result.Events) > 0 {
			return applyFrontendIngressInput(request.metering, customerPlaneUsageEvent(mergeUsageEventsForClient(result.Events, true)))
		}
	}
	return p.resolveCustomerUsage(ctx, usageEv)
}

func (p *responsePipeline) contentEvents() []aipapi.Event {
	if p == nil || p.customer == nil {
		return nil
	}
	return p.customer.contentEvents()
}

func (p *responsePipeline) markCustomerSettled() bool {
	if p == nil {
		return true
	}
	p.eventsMu.Lock()
	p.ensure()
	customer := p.customer
	p.eventsMu.Unlock()
	return customer.MarkSettled()
}

func (p *responsePipeline) unmarkCustomerSettled() {
	if p == nil {
		return
	}
	p.eventsMu.Lock()
	p.ensure()
	customer := p.customer
	p.eventsMu.Unlock()
	customer.unmarkSettled()
}

func (p *responsePipeline) setLastAuthorityUsage(ev aipapi.Event) {
	if p == nil {
		return
	}
	p.eventsMu.Lock()
	p.lastAuthorityUsage = ev
	p.eventsMu.Unlock()
}

func (p *responsePipeline) lastAuthorityUsageSnapshot() aipapi.Event {
	if p == nil {
		return aipapi.Event{}
	}
	p.eventsMu.Lock()
	defer p.eventsMu.Unlock()
	return p.lastAuthorityUsage
}

func (p *responsePipeline) setLastCustomerUsage(ev aipapi.Event) {
	if p == nil {
		return
	}
	p.eventsMu.Lock()
	p.lastCustomerUsage = ev
	p.eventsMu.Unlock()
}

func (p *responsePipeline) lastCustomerUsageSnapshot() aipapi.Event {
	if p == nil {
		return aipapi.Event{}
	}
	p.eventsMu.Lock()
	defer p.eventsMu.Unlock()
	return p.lastCustomerUsage
}

func (p *responsePipeline) operatorUsageForFinalize() aipapi.Event {
	if p == nil {
		return emptyOperatorUsageShell()
	}
	if usage := p.lastAuthorityUsageSnapshot(); usage.Kind != "" {
		return usage
	}
	return operatorUsageOrShell(p.seenEventsCopy())
}

func (p *responsePipeline) usageEvidenceOrEmpty() aipapi.Event {
	if p == nil {
		return emptyOperatorUsageShell()
	}
	if usage := authorityUsageEvent(tokenAccountingUsageEvents(p.seenEventsCopy())); usage.Kind != "" {
		return usage
	}
	if usage := p.lastAuthorityUsageSnapshot(); usage.Kind != "" {
		return usage
	}
	return emptyOperatorUsageShell()
}

func (p *responsePipeline) billingEvidenceFallback() aipapi.Event {
	if p == nil {
		return emptyOperatorUsageShell()
	}
	if usage := p.lastAuthorityUsageSnapshot(); usage.Kind != "" {
		return usage
	}
	return lastUsageDeltaOrShell(p.seenEventsCopy())
}

type responseGateInput struct {
	meta             completion.Meta
	services         completion.Services
	stageLog         *slog.Logger
	committed        bool
	limits           completion.BufferLimits
	releasePreflight func(aipapi.Event, *toolReleaseFragment) error
}

// completionGatedEmit owns gate buffers and drain state. It returns a gate
// replacement marker to the caller; response/terminal side effects remain at
// the caller boundary and are not owned by this pipeline.
func (p *responsePipeline) completionGatedEmit(
	ctx context.Context,
	gates []completion.Gate,
	ev aipapi.Event,
	in responseGateInput,
) (aipapi.Event, bool, error) {
	if p == nil {
		return aipapi.Event{}, false, errors.New("runtime: nil response pipeline")
	}
	p.eventsMu.Lock()
	p.ensure()
	if p.gateLive {
		p.eventsMu.Unlock()
		return ev, false, nil
	}
	limits := in.limits
	if limits.MaxEvents <= 0 {
		limits = completion.DefaultBufferLimits()
	}
	if len(p.gateBuf) == 0 {
		maxEv := limits.MaxEvents
		if maxEv <= 0 {
			maxEv = completion.DefaultBufferLimits().MaxEvents
		}
		const prealloc = 64
		p.gateBuf = make([]queuedReleaseEvent, 0, min(prealloc, maxEv))
	}
	p.gateBuf = append(p.gateBuf, queuedReleaseEvent{event: ev, receipt: p.toolRelease.current})
	if extensions.CompletionGateBufferExceeded(limits, len(p.gateBuf)) {
		p.gateLive = true
		p.gateDrain = slices.Clone(p.gateBuf)
		p.gateBuf = nil
		if len(p.gateDrain) == 0 {
			p.eventsMu.Unlock()
			return aipapi.Event{}, false, errors.New("runtime: completion gate overflow with empty buffer")
		}
		first := popReleaseEvent(&p.gateDrain)
		p.toolRelease.current = first.receipt
		p.eventsMu.Unlock()
		return first.event, false, nil
	}
	if ev.Kind != aipapi.EventResponseFinished {
		p.eventsMu.Unlock()
		return aipapi.Event{}, false, errGateContinueInner
	}
	buffered, receipts := snapshotReleaseEvents(p.gateBuf)
	p.eventsMu.Unlock()

	gateResult, err := p.runCompletionGateChain(ctx, gates, buffered, in)
	committedForPanic := in.committed || gateBufHasCommittedOutput(buffered)
	if err != nil {
		p.eventsMu.Lock()
		p.gateBuf = nil
		var pe *safety.PanicError
		if errors.As(err, &pe) {
			p.gateDrain = nil
			p.gateLive = false
		}
		p.eventsMu.Unlock()
		if errors.As(err, &pe) {
			return aipapi.Event{}, false, mapStreamPanic(pe, committedForPanic)
		}
		return aipapi.Event{}, false, err
	}
	out := gateResult.Events
	if len(out) == 0 {
		p.eventsMu.Lock()
		p.gateBuf = nil
		p.eventsMu.Unlock()
		return aipapi.Event{}, false, errCompletionGateEmptyStream
	}
	if gateResult.EffectiveReplacement {
		receipts = nil
	}
	if in.releasePreflight != nil {
		for i, event := range out {
			if err := in.releasePreflight(event, receiptAt(receipts, i)); err != nil {
				p.releaseCompletionGateBuffers(true)
				return aipapi.Event{}, false, err
			}
		}
	}
	p.eventsMu.Lock()
	p.gateBuf = nil
	p.gateDrain = queueReleaseEvents(out, receipts)
	first := popReleaseEvent(&p.gateDrain)
	p.toolRelease.current = first.receipt
	p.eventsMu.Unlock()
	return first.event, gateResult.Replaced, nil
}

// errCompletionGateEmptyStream is the bounded failure for a completion-gate
// chain that produced no canonical stream at all.
var errCompletionGateEmptyStream = errors.New("runtime: completion gate produced empty stream")

// runCompletionGateChain is the single existing completion-gate evaluation. Both
// the ordinary buffered release and the private pending-publication preparation
// run the same chain through this one function, so a response is never gated
// twice and no second gate engine exists.
func (p *responsePipeline) runCompletionGateChain(
	ctx context.Context,
	gates []completion.Gate,
	buffered []aipapi.Event,
	in responseGateInput,
) (extensions.CompletionGateChainResult, error) {
	if len(gates) == 0 {
		return extensions.CompletionGateChainResult{Events: slices.Clone(buffered)}, nil
	}
	return safety.CallValue(safety.BoundaryStream, "completion_gate_chain", func() (extensions.CompletionGateChainResult, error) {
		return extensions.ApplyCompletionGateChain(ctx, gates, in.meta, buffered, in.committed, in.services, in.stageLog)
	})
}

// gateBufferSnapshot returns a coherent copy of the already-transformed
// completion-gate buffer and whether that buffer already failed open to live
// passthrough. It never appends, so preparing a private candidate cannot overflow
// the existing bounds or expose it early.
func (p *responsePipeline) gateBufferSnapshot() ([]aipapi.Event, []*toolReleaseFragment, bool) {
	if p == nil {
		return nil, nil, false
	}
	p.eventsMu.Lock()
	defer p.eventsMu.Unlock()
	events, receipts := snapshotReleaseEvents(p.gateBuf)
	return events, receipts, p.gateLive
}

func (p *responsePipeline) popGateDrainHead() (aipapi.Event, bool) {
	if p == nil {
		return aipapi.Event{}, false
	}
	p.eventsMu.Lock()
	defer p.eventsMu.Unlock()
	if len(p.gateDrain) == 0 {
		return aipapi.Event{}, false
	}
	head := popReleaseEvent(&p.gateDrain)
	p.toolRelease.current = head.receipt
	return head.event, true
}

type accumulatorSnapWire struct {
	Events int    `json:"e"`
	Text   string `json:"t,omitempty"`
	Final  bool   `json:"f"`
}

func (p *responsePipeline) accumulatorSnapshot(flags ...bool) coreterm.AccumulatorSnapshot {
	if p == nil {
		return coreterm.NewAccumulatorSnapshot(nil, false)
	}
	committed := false
	finalized := false
	if len(flags) > 0 {
		committed = flags[0]
	}
	if len(flags) > 1 {
		finalized = flags[1]
	}
	if len(flags) == 0 {
		p.eventsMu.Lock()
		terminalSnapshot := p.terminalSnapshot
		p.eventsMu.Unlock()
		if terminalSnapshot != nil {
			// Read the terminal owner's flags before entering the response snapshot
			// boundary. No response lock may be held across an owner callback.
			committed, finalized = terminalSnapshot()
		}
	}
	p.eventsMu.Lock()
	defer p.eventsMu.Unlock()
	p.ensure()
	w := accumulatorSnapWire{Events: len(p.seenEvents) + p.retained.dropped}
	w.Final = finalized
	if p.customer != nil {
		w.Text, _, _, _ = p.customer.Snapshot()
	} else {
		w.Text = p.visibleText.String()
	}
	raw, _ := jsoncodec.Marshal(w)
	return coreterm.NewAccumulatorSnapshot(raw, committed)
}

func (p *responsePipeline) setGateDrainWithReceipts(events []aipapi.Event, receipts []*toolReleaseFragment) {
	p.eventsMu.Lock()
	defer p.eventsMu.Unlock()
	p.setGateDrainLocked(events, receipts)
}

func (p *responsePipeline) setGateDrain(events []aipapi.Event) {
	if p == nil {
		return
	}
	p.eventsMu.Lock()
	defer p.eventsMu.Unlock()
	p.setGateDrainLocked(events, nil)
}

// setGateDrainLocked is the one owner of the gate-drain value. The caller must
// hold [responsePipeline.eventsMu].
func (p *responsePipeline) setGateDrainLocked(events []aipapi.Event, receipts []*toolReleaseFragment) {
	p.gateDrain = queueReleaseEvents(events, receipts)
}

func (p *responsePipeline) popGateDrain() (aipapi.Event, bool) {
	return p.popGateDrainHead()
}

// abandonIncompleteGateBuffer drops an incomplete buffered completion at EOF. It
// is one half of releaseCompletionGateBuffers: a private pending publication owns
// the whole evaluated sequence instead, so it releases both the buffer and the
// drain unconditionally.
func (p *responsePipeline) abandonIncompleteGateBuffer() {
	p.releaseCompletionGateBuffers(false)
}

// releaseCompletionGateBuffers is the one owner of the completion-gate buffer and
// drain release. all releases an incomplete or completed buffer as well, which is
// what a prepared private candidate needs because it owns the evaluated sequence
// itself.
func (p *responsePipeline) releaseCompletionGateBuffers(all bool) {
	if p == nil {
		return
	}
	p.eventsMu.Lock()
	defer p.eventsMu.Unlock()
	finished := len(p.gateBuf) > 0 && p.gateBuf[len(p.gateBuf)-1].event.Kind == aipapi.EventResponseFinished
	if all || (!p.gateLive && !finished) {
		p.gateBuf = nil
	}
	if all {
		p.setGateDrainLocked(nil, nil)
	}
}

func (p *responsePipeline) setRecoveryDrain(events []aipapi.Event) {
	if p == nil {
		return
	}
	p.eventsMu.Lock()
	p.recoverDrain = slices.Clone(events)
	p.eventsMu.Unlock()
}

func (p *responsePipeline) prependRecoveryDrain(events ...aipapi.Event) {
	if p == nil || len(events) == 0 {
		return
	}
	p.eventsMu.Lock()
	p.recoverDrain = append(slices.Clone(events), p.recoverDrain...)
	p.eventsMu.Unlock()
}

func (p *responsePipeline) appendRecoveryDrain(events ...aipapi.Event) {
	if p == nil || len(events) == 0 {
		return
	}
	p.eventsMu.Lock()
	p.recoverDrain = append(p.recoverDrain, events...)
	p.eventsMu.Unlock()
}

func (p *responsePipeline) popRecoveryDrain() (aipapi.Event, bool) {
	if p == nil {
		return aipapi.Event{}, false
	}
	p.eventsMu.Lock()
	defer p.eventsMu.Unlock()
	if len(p.recoverDrain) == 0 {
		return aipapi.Event{}, false
	}
	ev := p.recoverDrain[0]
	p.recoverDrain = p.recoverDrain[1:]
	return ev, true
}

// fastRailQueuesEmpty reports, under the pipeline lock, that no pending
// completion is prepared, staged, activated, or actively draining and no
// gate or recovery queue holds an undelivered event. pending.active is
// read directly here under the same eventsMu hold as the other pending
// fields (activation moves staged into active atomically under this lock),
// so an activation refactor cannot leave an undelivered queue invisible.
// This is the per-event half of the fast rail's publication-fence
// equivalence argument (executor_recv_fastrail.go).
func (p *responsePipeline) fastRailQueuesEmpty() bool {
	if p == nil {
		return false
	}
	p.eventsMu.Lock()
	defer p.eventsMu.Unlock()
	return p.pending.prepared == nil && !p.pending.activated && len(p.pending.staged) == 0 &&
		len(p.pending.active) == 0 &&
		len(p.gateBuf) == 0 && len(p.gateDrain) == 0 && len(p.recoverDrain) == 0
}
