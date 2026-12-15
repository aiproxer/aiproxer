package runtime

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/securesession/app"
	"github.com/aiproxer/aiproxer/internal/core/stream"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

type responseRecordingOutcome uint8

const (
	responseRecordingSkipped responseRecordingOutcome = iota
	responseRecordingRecorded
	responseRecordingBestEffortFailure
	responseRecordingMandatoryPreOutputFailure
	responseRecordingMandatoryPostCommitFailure
)

// responseRecordingResult is deliberately separate from commitment and
// terminal state. The caller decides whether a mandatory failure can recover;
// the response owner only reports the recorder's typed result.
type responseRecordingResult struct {
	outcome responseRecordingOutcome
	err     error
}

func (r responseRecordingResult) failed() bool {
	return r.outcome == responseRecordingBestEffortFailure ||
		r.outcome == responseRecordingMandatoryPreOutputFailure ||
		r.outcome == responseRecordingMandatoryPostCommitFailure
}

func (r responseRecordingResult) mandatory() bool {
	return r.outcome == responseRecordingMandatoryPreOutputFailure ||
		r.outcome == responseRecordingMandatoryPostCommitFailure
}

// recordClientFacing records one post-hook canonical event before it is
// emitted to the client. Commitment is supplied as a snapshot by the caller;
// this owner never mutates terminal authority or stores a second commitment
// flag.
func (p *responsePipeline) recordClientFacing(
	ctx context.Context,
	facts recvTurnFacts,
	attempt *attemptSession,
	ev aipapi.Event,
	committed bool,
) responseRecordingResult {
	return p.recordClientFacingEvidence(ctx, facts.responseEvidence(), attempt, ev, committed)
}

func (p *responsePipeline) recordClientFacingTerminal(ctx context.Context, request requestTerminalFacts, attempt *attemptSession, ev aipapi.Event, committed bool) responseRecordingResult {
	return p.recordClientFacingEvidence(ctx, request.responseEvidence(), attempt, ev, committed)
}

func (p *responsePipeline) recordClientFacingEvidence(ctx context.Context, evidence responseRequestEvidence, attempt *attemptSession, ev aipapi.Event, committed bool) responseRecordingResult {
	return p.recordClientFacingEvidenceStaged(ctx, evidence, attempt, ev, committed, nil)
}

// recordClientFacingStaged is recordClientFacing for a staged batch whose
// events are recorded in order before any of them is released to the client
// accumulator (pending-completion preflight). staged carries the batch
// events preceding ev so the boundary snapshot can include their deltas.
func (p *responsePipeline) recordClientFacingStaged(ctx context.Context, facts recvTurnFacts, attempt *attemptSession, ev aipapi.Event, committed bool, staged []aipapi.Event) responseRecordingResult {
	return p.recordClientFacingEvidenceStaged(ctx, facts.responseEvidence(), attempt, ev, committed, staged)
}

func (p *responsePipeline) recordClientFacingEvidenceStaged(ctx context.Context, evidence responseRequestEvidence, attempt *attemptSession, ev aipapi.Event, committed bool, staged []aipapi.Event) responseRecordingResult {
	if p == nil || p.secureSessionRecorder == nil || !evidence.secureTurnOK {
		return responseRecordingResult{outcome: responseRecordingSkipped}
	}
	if ev.Kind == aipapi.EventWarning && ev.WarningCode == stream.KeepaliveEventCode {
		return responseRecordingResult{outcome: responseRecordingSkipped}
	}
	if p.secureStreamRecording == app.StreamRecordingBoundary && app.IsCoalescedDeltaKind(string(ev.Kind)) {
		// Boundary mode: the delta's bytes ride the accumulated snapshot on
		// the next boundary row instead. No context walk, payload rendering,
		// or store operation happens here, and the previous recording
		// outcome stands (nothing mandatory was skipped).
		return responseRecordingResult{outcome: responseRecordingSkipped}
	}
	in := buildStreamEventRecordInputEvidence(evidence, attempt, p.nowTime(), ev)
	if p.secureStreamRecording == app.StreamRecordingBoundary {
		in.AccumulatedText, in.AccumulatedReasoning, in.AccumulatedToolArgs = p.boundaryAccumulatedContent(staged)
	}
	err := p.secureSessionRecorder.RecordPostHookStreamEvent(ctx, in)
	if err != nil {
		committed = committed || aipapi.OutputCommitted(ev)
		if p.secureSessionMetrics != nil {
			p.secureSessionMetrics.ObserveRecorderStreamEventFailed(committed, p.secureRecordingMandatory)
		}
		if p.secureRecordingMandatory {
			outcome := responseRecordingMandatoryPreOutputFailure
			if committed {
				outcome = responseRecordingMandatoryPostCommitFailure
			}
			p.setRecordingOutcome(outcome)
			return responseRecordingResult{outcome: outcome, err: err}
		}
		p.setRecordingOutcome(responseRecordingBestEffortFailure)
		return responseRecordingResult{outcome: responseRecordingBestEffortFailure, err: err}
	}
	p.setRecordingOutcome(responseRecordingRecorded)
	return responseRecordingResult{outcome: responseRecordingRecorded}
}

func buildStreamEventRecordInput(facts recvTurnFacts, attempt *attemptSession, now time.Time, ev aipapi.Event) app.StreamEventRecordInput {
	return buildStreamEventRecordInputEvidence(responseRequestEvidence{traceID: facts.traceID, secureTurn: facts.secureTurn, secureTurnOK: facts.secureTurnOK}, attempt, now, ev)
}

func buildStreamEventRecordInputEvidence(evidence responseRequestEvidence, attempt *attemptSession, now time.Time, ev aipapi.Event) app.StreamEventRecordInput {
	st := evidence.secureTurn
	in := app.StreamEventRecordInput{
		Now:       now,
		TraceID:   strings.TrimSpace(evidence.traceID),
		SessionID: st.SessionID,
		TurnID:    st.TurnID,
		BLegID:    strings.TrimSpace(attempt.bleg.BLegID),
		BackendID: strings.TrimSpace(attempt.cand.Primary.Backend),
		Policy:    st.Policy,
		EventKind: string(ev.Kind),
	}
	in.EventPayloadJSON = streamEventWireJSON(ev)
	if ev.Kind == aipapi.EventUsageDelta || ev.Kind == aipapi.EventResponseFinished {
		in.IsUsageEvent = true
	}
	if ev.Kind == aipapi.EventUsageDelta {
		in.InputTokens = int64(ev.InputTokens)
		in.OutputTokens = int64(ev.OutputTokens)
		in.CacheReadTokens = int64(ev.CacheReadTokens)
		in.CacheWriteTokens = int64(ev.CacheWriteTokens)
		in.NonCachedInputTokens = int64(max(ev.InputTokens-ev.CacheReadTokens-ev.CacheWriteTokens, 0))
		in.ReasoningTokens = int64(ev.ReasoningTokens)
		in.NonReasoningOutputTokens = int64(max(ev.OutputTokens-ev.ReasoningTokens, 0))
		in.TotalTokens = int64(ev.TotalTokens)
		in.CostNanoUnits = ev.CostNanoUnits
		in.Currency = strings.TrimSpace(ev.Currency)
		in.CostSource = strings.TrimSpace(ev.CostSource)
		in.RawUsageJSON = boundRawUsageJSON(strings.TrimSpace(ev.RawUsageJSON))
		if in.InputTokens == 0 && in.OutputTokens == 0 && in.TotalTokens == 0 {
			in.BillingUnavailable = true
		}
	}
	if ev.Kind == aipapi.EventResponseFinished {
		acct := attempt.accountingSnapshotForFinishRecord(now)
		in.RequestStartedAt = acct.RequestStartedAt
		in.FirstRemoteEventAt = acct.FirstRemoteEventAt
		in.FirstMeaningfulTokenAt = acct.FirstMeaningfulTokenAt
		in.RemoteCompletedAt = acct.RemoteCompletedAt
		in.ProxyCompletedAt = acct.ProxyCompletedAt
		in.TTFTMillis = acct.TTFTMillis
		in.RemoteDurationMillis = acct.RemoteDurationMillis
		in.CompletionDurationMillis = acct.CompletionDurationMillis
		in.CompletionTPSMilli = acct.CompletionTPSMilli
	}
	if pc := providerCorrelationJSON(ev); pc != "" {
		in.ProviderCorrelationJSON = pc
	}
	return in
}

// boundaryAccumulatedContent snapshots the released content builders for a
// boundary-mode record. Events are recorded before they are released to the
// accumulator, so the snapshot carries every prior delta and never the
// boundary event itself (boundary kinds carry no content delta). staged
// carries already-recorded batch events that precede ev but have not been
// released yet (pending-completion preflight); their deltas are folded in
// release order after the accumulator snapshot.
//
// With no staged events the snapshot strings alias the accumulator builders,
// which are append-only between resets (a reset replaces the builders), and
// the recorder renders them into the stored row synchronously before
// returning, so no handed-out string can observe later growth.
func (p *responsePipeline) boundaryAccumulatedContent(staged []aipapi.Event) (text, reasoning, toolArgs string) {
	text, reasoning, toolArgs = p.boundaryContentSnapshot()
	if len(staged) == 0 {
		return text, reasoning, toolArgs
	}
	var textB, reasoningB, toolArgsB strings.Builder
	textB.Grow(len(text))
	textB.WriteString(text)
	reasoningB.Grow(len(reasoning))
	reasoningB.WriteString(reasoning)
	toolArgsB.Grow(len(toolArgs))
	toolArgsB.WriteString(toolArgs)
	for _, ev := range staged {
		switch ev.Kind {
		case aipapi.EventTextDelta:
			textB.WriteString(ev.Delta)
		case aipapi.EventReasoningDelta:
			reasoningB.WriteString(ev.Delta)
		case aipapi.EventToolCallArgsDelta:
			toolArgsB.WriteString(ev.Delta)
		}
	}
	return textB.String(), reasoningB.String(), toolArgsB.String()
}

const maxRawUsageJSONBytes = 16 << 10

func boundRawUsageJSON(s string) string {
	if len(s) <= maxRawUsageJSONBytes {
		return s
	}
	return s[:maxRawUsageJSONBytes] + `...{"truncated":true}`
}

// streamEventWireJSON renders the secure-session wire snapshot of ev.
// It is byte-identical to encoding/json marshaling the equivalent map:
// keys in sorted order, string values through the standard encoder.
func streamEventWireJSON(ev aipapi.Event) string {
	buf := make([]byte, 0, 128)
	buf = append(buf, '{')
	sep := ""
	strField := func(key, val string) {
		buf = append(buf, sep...)
		sep = ","
		buf = append(buf, '"')
		buf = append(buf, key...)
		buf = append(buf, `":`...)
		buf = jsoncodec.AppendJSONString(buf, val)
	}
	if ev.Delta != "" {
		if len(ev.Delta) > 4096 {
			buf = append(buf, sep...)
			sep = ","
			buf = append(buf, `"delta_digest":{"len":`...)
			buf = strconv.AppendInt(buf, int64(len(ev.Delta)), 10)
			buf = append(buf, '}')
		} else {
			strField("delta", ev.Delta)
		}
	}
	if ev.ErrorCode != "" {
		strField("error_code", ev.ErrorCode)
	}
	if ev.FinishReason != "" {
		strField("finish_reason", ev.FinishReason)
	}
	strField("kind", string(ev.Kind))
	buf = append(buf, sep...)
	buf = append(buf, `"message_index":`...)
	buf = strconv.AppendInt(buf, int64(ev.MessageIndex), 10)
	if ev.ToolCallID != "" {
		strField("tool_call_id", ev.ToolCallID)
	}
	if ev.ToolName != "" {
		strField("tool_name", ev.ToolName)
	}
	if ev.WarningCode != "" {
		strField("warning_code", ev.WarningCode)
	}
	buf = append(buf, '}')
	return string(buf)
}

// providerCorrelationJSON extracts non-authoritative provider correlation hints from canonical events.
func providerCorrelationJSON(ev aipapi.Event) string {
	// Wire snapshot only; never treat as session authority (see secure-session design 1.10–1.11).
	if ev.Kind != aipapi.EventResponseStarted {
		return ""
	}
	if strings.TrimSpace(ev.Delta) == "" {
		return ""
	}
	b, err := jsoncodec.Marshal(map[string]any{"response_started_hint": strings.TrimSpace(ev.Delta)})
	if err != nil {
		return ""
	}
	return string(b)
}
