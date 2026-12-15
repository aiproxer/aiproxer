package runtime

import (
	"context"
	"strings"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type omitFinishOutcome int

const (
	omitFinishNotApplicable omitFinishOutcome = iota
	omitFinishMeaningfulText
	omitFinishBlank
)

// toolFinishReasons is the one definition of the canonical tool-only finish
// reasons an omitted text-only finish must drop. Successful-finish
// classification below references the same set instead of restating it.
var toolFinishReasons = map[string]bool{
	"tool_calls": true,
	"tool_use":   true,
}

func omittedToolPolicyDenied() error {
	return toolReleaseDeniedWithMessage("Tool proposals were withheld by policy.")
}

func omitFinishOtherwiseSuccessful(finish aipapi.Event) bool {
	if finish.Kind != aipapi.EventResponseFinished {
		return false
	}
	if strings.TrimSpace(finish.ErrorCode) != "" || strings.TrimSpace(finish.ErrorMessage) != "" {
		return false
	}
	if status := strings.ToLower(strings.TrimSpace(finish.ResponseStatus)); status != "" && status != "completed" {
		return false
	}
	reason := strings.ToLower(strings.TrimSpace(finish.FinishReason))
	if toolFinishReasons[reason] {
		return true
	}
	switch reason {
	case "", "stop", "end_turn", "stop_sequence", "completed":
		return true
	}
	return false
}

func normalizeOmittedTextOnlyFinish(finish *aipapi.Event) {
	if toolFinishReasons[strings.ToLower(strings.TrimSpace(finish.FinishReason))] {
		finish.FinishReason = ""
	}
}

// recordPublishableFinish keeps an otherwise successful blank omission out of
// the client transcript. Settlement still owns the denial and its accounting.
func (p *responsePipeline) recordPublishableFinish(ctx context.Context, facts recvTurnFacts, attempt *attemptSession, finish aipapi.Event, committed bool) (aipapi.Event, responseRecordingResult) {
	switch assessOmittedFinish(attempt, p, finish, nil) {
	case omitFinishBlank:
		return finish, responseRecordingResult{}
	case omitFinishMeaningfulText:
		normalizeOmittedTextOnlyFinish(&finish)
	}
	return finish, p.recordClientFacing(ctx, facts, attempt, finish, committed)
}

func assessOmittedFinish(attempt *attemptSession, p *responsePipeline, ev aipapi.Event, held *pendingCompletion) omitFinishOutcome {
	assembler := attempt.toolCallAssembler()
	if assembler == nil || len(assembler.omitted) == 0 {
		return omitFinishNotApplicable
	}
	effective := ev
	if held != nil && held.finish.Kind == aipapi.EventResponseFinished {
		effective = held.finish
	}
	if !omitFinishOtherwiseSuccessful(effective) {
		return omitFinishNotApplicable
	}
	started := make(map[string]struct{})
	// Dropped text/default-kind events contribute their compact facts; the
	// retained scan below still owns tool boundaries and seeded literals.
	meaningfulContent := p.omitMeaningfulContent()
	survivingTools := false
	scan := func(events []aipapi.Event) {
		for _, seen := range events {
			switch seen.Kind {
			case aipapi.EventTextDelta:
				if strings.TrimSpace(seen.Delta) != "" {
					meaningfulContent = true
				}
			case aipapi.EventReasoningDelta, aipapi.EventReasoningOpaqueDelta, aipapi.EventReasoningPart:
				// Reasoning alone is not meaningful surviving content, even
				// though OutputCommitted counts it for failover commitment.
			case aipapi.EventToolCallArgsDelta:
				// Only a complete tool lifecycle counts as a survivor.
			case aipapi.EventToolCallStarted:
				if id := strings.TrimSpace(seen.ToolCallID); id != "" {
					if _, omitted := assembler.omitted[id]; !omitted {
						started[seen.ToolCallID] = struct{}{}
					}
				}
			case aipapi.EventToolCallFinished:
				if _, ok := started[seen.ToolCallID]; ok {
					survivingTools = true
				}
			default:
				// Every other client-visible committed output (decision
				// results, assistant media refs, nonempty response-direction
				// extension items) counts exactly as aipapi.OutputCommitted
				// defines visibility.
				if aipapi.OutputCommitted(seen) {
					meaningfulContent = true
				}
			}
		}
	}
	scan(p.seenEventsCopy())
	if held != nil {
		scan(held.events)
	}
	switch {
	case survivingTools:
		// A surviving tool call means the finish stands unchanged, exactly
		// like a turn with no omissions.
		return omitFinishNotApplicable
	case meaningfulContent:
		return omitFinishMeaningfulText
	default:
		return omitFinishBlank
	}
}
