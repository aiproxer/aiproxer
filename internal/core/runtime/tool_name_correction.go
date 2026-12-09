package runtime

import (
	"context"
	"errors"
	"iter"
	"log/slog"
	"strings"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/terminaldecision"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/toolcall"
)

// Tool-name correction rails.
//
// A finalizer that recognized a completed call to a tool the model was never
// offered asks the assembler to steer the turn back through ActionSteer. Before
// anything is withheld, core answers one bounded question - may this attempt's
// call be corrected at all? - in the fixed order below. The rails only ever
// fail open for advisory requests. Required steering instead returns policy
// denial when admission or publication fails; its held output is never replayed.
//
// Every decision emits exactly one bounded diagnostic record. Later outcomes of
// an accepted correction (a withheld-output overflow, or a follow-up that could
// not be published) add a second record through
// [responsePipeline.logToolNameCorrection] with outcome delivered.

const (
	// toolNameCorrectionLogMessage is this feature's decision-record message.
	toolNameCorrectionLogMessage = "tool_name_correction"

	// Decline reason codes, in evaluation order: when several rails apply, the
	// first one is the recorded reason. already_withholding comes first so a
	// second accepted steer on the same attempt can never overwrite the first
	// one's name, instruction, or trigger, even when turn budget remains.
	toolNameCorrectionReasonAlreadyWithholding      = "already_withholding"
	toolNameCorrectionReasonBudgetSpent             = "budget_spent"
	toolNameCorrectionReasonVisibleOutput           = "visible_output"
	toolNameCorrectionReasonReasoningOutput         = "reasoning_output"
	toolNameCorrectionReasonHistoryRepeat           = "history_repeat"
	toolNameCorrectionReasonContinuationUnsupported = "continuation_unsupported"
	toolNameCorrectionReasonSteeringUnavailable     = "steering_unavailable"

	// Decision outcomes.
	toolNameCorrectionOutcomeCorrected = "corrected"
	toolNameCorrectionOutcomeDelivered = "delivered"

	// toolNameCorrectionReasonWithholdOverflow is the second decision record's
	// reason when an accepted correction produced more than the withhold queue
	// can hold, so the original output was delivered instead.
	toolNameCorrectionReasonWithholdOverflow = "withhold_overflow"

	// The withhold queue's bound: an accepted correction may hold at most this
	// many events and this many bytes of retained payload before it must fail
	// open and deliver the original output.
	maxWithheldEvents = 256
	maxWithheldBytes  = 1 << 20

	// toolNameCorrectionOverlayID names the dedicated steering overlay that
	// carries the hidden correction message. It is deactivated when the client
	// response ends, so a later turn never projects the message.
	toolNameCorrectionOverlayID = "tool-name-correction"

	// toolNameCorrectionProvenance is the continuation intent's provenance and
	// reason code: the follow-up is an internal correction, not a provider
	// decision.
	toolNameCorrectionProvenance = "tool_name_correction"

	// toolNameCorrectionReasonFollowupFailed is the second decision record's
	// reason when the follow-up could not be published and the original output
	// was delivered instead.
	toolNameCorrectionReasonFollowupFailed = "followup_failed"
)

// steerTriggerPowerShellHeredoc is the steer trigger the powershell-heredoc
// finalizer reports as its result ReasonCode. Core keeps the literal instead of
// importing the feature plugin. Only this trigger relaxes the ingress-history
// rail; every other rail applies to it unchanged.
const steerTriggerPowerShellHeredoc = "powershell_heredoc"

// errToolCorrectionNotPublished is the correction failure policy's bounded
// pre-publication failure: the correction overlay was deactivated and the
// request terminal was deliberately left open, so the receive loop still owns
// the original attempt's withheld output and its finish.
var errToolCorrectionNotPublished = errors.New("runtime: tool name correction not published")

// toolNameCorrectionGateForEvent returns the steer gate for one backend event,
// or nil for every event the assembler can never consult it for: only a
// completed tool call finalizes and asks about correction, so the receive hot
// path builds a gate only for EventToolCallFinished.
func (p *responsePipeline) toolNameCorrectionGateForEvent(ctx context.Context, facts recvTurnFacts, terminal *turnTerminal, attempt *attemptSession, ev aipapi.Event) func(name, triggerReason string, req toolcall.SteerRequest) bool {
	if ev.Kind != aipapi.EventToolCallFinished {
		return nil
	}
	return p.toolNameCorrectionGate(ctx, facts, terminal, attempt, ev.ToolCallID)
}

// toolNameCorrectionGate returns the synchronous steer gate for one prepared
// backend event. The gate is owned by the single receive loop: it performs no
// I/O, decides once per steered call, records one bounded diagnostic, and marks
// the attempt as withholding only when it accepts. The receive-loop coordinator
// supplies the turn terminal and the attempt; per-event preparation only
// forwards the built gate to the assembler.
//
// decidedCallID names the call this event finalizes, so the produced-output
// facts can exclude that call's own lifecycle. It is normalized here exactly
// as the tool-call assembler normalizes a call ID.
func (p *responsePipeline) toolNameCorrectionGate(ctx context.Context, facts recvTurnFacts, terminal *turnTerminal, attempt *attemptSession, decidedCallID string) func(name, triggerReason string, req toolcall.SteerRequest) bool {
	decidedCallID = strings.TrimSpace(decidedCallID)
	return func(name, triggerReason string, req toolcall.SteerRequest) bool {
		trigger := normalizeSteerTrigger(triggerReason)
		if reason := p.admitToolCorrection(ctx, facts, terminal, attempt, decidedCallID, name, trigger, req); reason != "" {
			outcome := toolNameCorrectionOutcomeDelivered
			if req.Required {
				outcome, reason = "denied", "required_steer_denied"
			} else if attempt.requiredSteer() {
				outcome = "withheld"
			}
			p.logToolNameCorrection(ctx, facts, attempt, name, trigger, outcome, reason)
			return false
		}
		terminal.acceptToolCorrection()
		attempt.markWithholding(name, trigger, req.Instruction)
		attempt.withholdMu.Lock()
		attempt.withheld.required = req.Required
		attempt.withholdMu.Unlock()
		outcome := toolNameCorrectionOutcomeCorrected
		if req.Required {
			outcome = "withheld"
		}
		p.logToolNameCorrection(ctx, facts, attempt, name, trigger, outcome, trigger)
		return true
	}
}

// normalizeSteerTrigger maps a finalizer's steer reason to the bounded trigger
// set that admission, withholding, and every decision record use. Only the
// powershell_heredoc trigger is kept as is; any other value, including empty or
// raw text, becomes unknown_tool_name, so no unbounded finalizer string reaches
// a log attribute.
func normalizeSteerTrigger(reason string) string {
	if reason == steerTriggerPowerShellHeredoc {
		return reason
	}
	return toolcall.ReasonUnknownToolName
}

// admitToolCorrection evaluates the correction rails in their documented order
// and returns the bounded decline reason, or "" when the correction is
// admitted. It never consumes budget and never marks the attempt: only
// acceptance does that, and only after every rail passed.
func (p *responsePipeline) admitToolCorrection(ctx context.Context, facts recvTurnFacts, terminal *turnTerminal, attempt *attemptSession, decidedCallID, name, trigger string, req toolcall.SteerRequest) string {
	if attempt.isWithholding() {
		return toolNameCorrectionReasonAlreadyWithholding
	}
	if terminal.toolCorrectionsAccepted() >= int64(req.TurnBudget) {
		return toolNameCorrectionReasonBudgetSpent
	}
	if attempt.producedVisibleBefore(decidedCallID) {
		return toolNameCorrectionReasonVisibleOutput
	}
	if attempt.producedReasoningOutput() && !req.AllowAfterReasoning {
		return toolNameCorrectionReasonReasoningOutput
	}
	// The ingress-history rail stops a tool name the client has already seen
	// from being replayed as a hidden correction. A powershell_heredoc call is a
	// known shell tool used again with an invalid command, which is exactly what
	// the feature exists to correct, so only that trigger skips this rail. Every
	// other rail still applies to it.
	if trigger != steerTriggerPowerShellHeredoc && facts.hasIngressToolName(name) {
		return toolNameCorrectionReasonHistoryRepeat
	}
	if terminal == nil || !terminal.supportsContinuation || terminal.isInterleavedThinker() || len(p.completionGatesFromContext(ctx)) > 0 {
		return toolNameCorrectionReasonContinuationUnsupported
	}
	if terminal.steeringWriterFactory == nil || terminal.conversationReader == nil {
		return toolNameCorrectionReasonSteeringUnavailable
	}
	return ""
}

func (f recvTurnFacts) hasIngressToolName(name string) bool {
	if f.ingressHistoryIndexed {
		_, ok := f.ingressToolNames[name]
		return ok
	}
	return toolNameInIngressHistory(f.ingressCall, name)
}

func ingressToolNames(ingress aipapi.Call) map[string]struct{} {
	var names map[string]struct{}
	for name := range ingressHistoricalToolNames(ingress) {
		if names == nil {
			names = make(map[string]struct{})
		}
		names[name] = struct{}{}
	}
	return names
}

// toolNameInIngressHistory reports whether the client's original request already
// contains a tool call with exactly this name. A repeat means the client has
// seen this call before, so delivering it unchanged is the only safe outcome.
//
// Item-authority calls carry prior calls as ItemKindToolCall items. Message-
// authority calls (chat-completions) carry them as PartJSON parts with ToolName
// on assistant messages, the shape the frontends write and
// aipapi.ProjectLegacyToOrderedItems reads back as tool calls.
func toolNameInIngressHistory(ingress aipapi.Call, name string) bool {
	if name == "" {
		return false
	}
	for prior := range ingressHistoricalToolNames(ingress) {
		if prior == name {
			return true
		}
	}
	return false
}

func ingressHistoricalToolNames(ingress aipapi.Call) iter.Seq[string] {
	return func(yield func(string) bool) {
		if ingress.HasItemAuthority() {
			for _, item := range ingress.Items {
				if item.Kind == aipapi.ItemKindToolCall && item.ToolCall != nil && item.ToolCall.Name != "" && !yield(item.ToolCall.Name) {
					return
				}
			}
			return
		}
		for _, msg := range ingress.Messages {
			if msg.Role != aipapi.RoleAssistant {
				continue
			}
			for _, p := range msg.Parts {
				if p.Kind == aipapi.PartJSON && p.ToolName != "" && !yield(p.ToolName) {
					return
				}
			}
		}
	}
}

// AttemptWithhold: an accepted correction holds the attempt's would-be client
// output in an ordered queue instead of dispatching it. The queue is bounded so
// a correction that keeps producing output can never grow without limit; past
// the bound the withhold ends by releasing everything it held, followed by the
// event that outgrew it, through the normal dispatch path (delivered /
// withhold_overflow).

// withheldQueue is one attempt's ordered hold. events are exactly the events
// that would have been dispatched, so releasing them through the assembler drain
// replays them on the normal routes; the drain's dispatch rebuilds the same
// preparation a fresh event gets, and the event value itself is unchanged.
// name is the steered call's effective name, kept only so the outcome record
// that ends the withhold can hash it; trigger is the bounded steer trigger the
// outcome record carries; instruction is the accepted steer request's
// instruction, kept only so the follow-up continuation can carry it. None of
// them is ever recorded raw.
type withheldQueue struct {
	required     bool
	name         string
	trigger      string
	instruction  string
	events       []aipapi.Event
	payloadBytes int
}

// enqueueWithheld appends one event that would otherwise have been dispatched
// to this attempt's withhold queue. It reports whether the event was held; a
// false result means the queue is at its bound, so the caller releases the queue
// plus this event through releaseWithheld.
func (a *attemptSession) enqueueWithheld(ev aipapi.Event) bool {
	if a == nil {
		return false
	}
	a.withholdMu.Lock()
	defer a.withholdMu.Unlock()
	size := ev.PayloadBytes()
	if len(a.withheld.events) >= maxWithheldEvents || a.withheld.payloadBytes > maxWithheldBytes-size {
		return false
	}
	// Clone after the bound check passes, so an overflowing event is not
	// copied: the queue retains a deep copy the producer cannot mutate.
	a.withheld.events = append(a.withheld.events, ev.Clone())
	a.withheld.payloadBytes += size
	return true
}

// releaseWithheld prepends this attempt's withheld events followed by tail to
// the front of the tool-call drain, in their original order, and clears the
// withhold state. Prepend is correct for every caller (the EOF, drain-error,
// prepared-error and follow-up-failed paths): held output is earlier than any
// assembler output still queued, and the finish tail still comes after the held
// events. The drain dispatches every released event through
// dispatchClientFacingEvent exactly once, so recording, gates, and the finish
// authority all run on the normal routes. It returns the steered name and the
// bounded trigger the withhold was accepted for, so the caller can record the
// outcome that ended it, or empty strings when nothing was withheld. Required
// output is discarded and the existing assembler error drain carries denial.
func releaseWithheld(attempt *attemptSession, tail ...aipapi.Event) (name, trigger string) {
	if attempt == nil {
		return "", ""
	}
	if attempt.requiredSteer() {
		attempt.discardWithheld()
		if assembler := attempt.toolCallAssembler(); assembler != nil {
			assembler.drain = nil
			assembler.drainErr = requiredSteerDenied()
		}
		return "", ""
	}
	attempt.withholdMu.Lock()
	events, name, trigger := attempt.withheld.events, attempt.withheld.name, attempt.withheld.trigger
	attempt.withheld = withheldQueue{}
	attempt.withholdMu.Unlock()
	if assembler := attempt.toolCallAssembler(); assembler != nil {
		assembler.prepend(append(events, tail...)...)
	}
	attempt.withholding.Store(false)
	return name, trigger
}

// divertWithheld routes one event that would otherwise be dispatched for a
// withholding attempt into that attempt's withhold queue and reports whether it
// was diverted. It is the single divert for both receive-loop sites: a fresh
// event after preparation, and an assembler-drain pop. A withholding attempt's
// backend finish never reaches this divert: runToolCorrection intercepts it at
// the event-preparation call site. When the queue is at its bound the divert
// ends the withhold by releasing the queue and this event, so the original
// output is delivered and the overflow recorded.
func (p *responsePipeline) divertWithheld(ctx context.Context, facts recvTurnFacts, attempt *attemptSession, ev aipapi.Event) bool {
	if !attempt.isWithholding() {
		return false
	}
	if attempt.enqueueWithheld(ev) {
		return true
	}
	if attempt.requiredSteer() {
		p.logToolNameCorrection(ctx, facts, attempt, "", "", "denied", "required_steer_denied")
		releaseWithheld(attempt)
		return true
	}
	name, trigger := releaseWithheld(attempt, ev)
	p.logToolNameCorrection(ctx, facts, attempt, name, trigger, toolNameCorrectionOutcomeDelivered, toolNameCorrectionReasonWithholdOverflow)
	return true
}

// runToolCorrection is the correction finish intercept. A withholding attempt's
// backend finish triggers the hidden follow-up before that finish could reach
// the client: the transaction persists the accepted instruction in the
// dedicated correction overlay and publishes B2 as the continuation of the same
// client response.
//
// On publication the withheld queue is discarded and the receive loop continues
// on B2; the overlay is deactivated when the response ends. When the follow-up
// cannot be published (a rail, an admission, or a preparation failure), the
// withheld output and the finish are pushed onto the tool-call drain in their
// original order, so the client receives exactly what it would have received
// without the feature, each event recorded once. Cancellation and deadline
// causes keep the transaction's existing claim path and its error is returned
// as today.
func runToolCorrection(ctx context.Context, t *turnTerminal, s *retryRecvStream, attempt *attemptSession, finish aipapi.Event) error {
	if s == nil || attempt == nil {
		return nil
	}
	name, instruction, trigger := attempt.withheldSteer()
	required := attempt.requiredSteer()
	intent := terminaldecision.ContinuationIntent{
		TrajectoryRef: strings.TrimSpace(attempt.bleg.BLegID),
		Instruction:   instruction,
		Provenance:    toolNameCorrectionProvenance,
		ReasonCode:    toolNameCorrectionProvenance,
	}
	published, err := continuationTransactionWithOverlay(ctx, t, s, intent, continuationPolicy{
		overlayID: toolNameCorrectionOverlayID,
		failure:   continuationFailureFailOpen,
		lineage:   continuationLineagePreserved,
	})
	if published {
		// The overlay outlives the transaction: B2 still carries the
		// correction message, and the response-end transition removes it. A
		// post-publication settlement diagnostic cannot reopen the response;
		// B2 stays published exactly as the transaction left it.
		facts := receiveRequestFacts(s)
		t.publishToolNameCorrectionOverlay(facts.aLegID, facts.traceID)
		if required {
			s.responsePipeline.logToolNameCorrection(ctx, facts, attempt, name, trigger, toolNameCorrectionOutcomeCorrected, trigger)
		}
		attempt.discardWithheld()
		return nil
	}
	if !errors.Is(err, errToolCorrectionNotPublished) {
		// Cancellation, deadline, or a transaction diagnostic already
		// finalized the request terminal through the existing claim path. A
		// canceled response delivers nothing, so the withheld queue is
		// discarded exactly as it is on any other cancellation.
		attempt.discardWithheld()
		return err
	}
	if required {
		s.responsePipeline.logToolNameCorrection(ctx, receiveRequestFacts(s), attempt, name, trigger, "denied", "required_steer_denied")
		attempt.discardWithheld()
		return requiredSteerDenied()
	}
	releaseWithheld(attempt, finish)
	s.responsePipeline.logToolNameCorrection(ctx, receiveRequestFacts(s), attempt, name, trigger, toolNameCorrectionOutcomeDelivered, toolNameCorrectionReasonFollowupFailed)
	return nil
}

// logToolNameCorrection emits this feature's one bounded decision record. The
// record carries lineage, the bounded trigger, outcome and reason, and a SHA-256
// prefix of the tool name; the raw name, arguments, and instruction text never
// reach it (requirements 5.1, 5.2).
func (p *responsePipeline) logToolNameCorrection(ctx context.Context, facts recvTurnFacts, attempt *attemptSession, name, trigger, outcome, reason string) {
	if p == nil || p.log == nil {
		return
	}
	bLegID := ""
	if attempt != nil {
		bLegID = attempt.bleg.BLegID
	}
	p.log.LogAttrs(ctx, slog.LevelInfo, toolNameCorrectionLogMessage,
		slog.String("trace_id", facts.traceID),
		slog.String("b_leg_id", bLegID),
		slog.String("tool_name_hash", HashOpaqueIDForLog(name)),
		slog.String("trigger", normalizeSteerTrigger(trigger)),
		slog.String("outcome", outcome),
		slog.String("reason", reason),
	)
}
