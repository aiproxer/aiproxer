package openresponses

import (
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// ProcessCanonicalEvent processes one canonical aipapi.Event, validates sequence/lifecycle rules,
// updates accumulated state, and returns zero or more OpenResponses StreamEvents.
func (sm *StateMachine) ProcessCanonicalEvent(ev aipapi.Event) ([]StreamEvent, error) {
	return sm.ProcessCanonicalEventAppend(nil, ev)
}

// ProcessCanonicalEventAppend is ProcessCanonicalEvent writing into dst[:0]
// instead of a fresh slice. The caller retains ownership of the returned
// slice's backing array: it must consume the events synchronously before
// the next call reuses dst, and must not retain the slice across calls.
// On error the returned slice has length zero and state is rolled back.
func (sm *StateMachine) ProcessCanonicalEventAppend(dst []StreamEvent, ev aipapi.Event) (events []StreamEvent, err error) {
	// Release pointers retained from the previous burst: dst[:0] below
	// would otherwise keep them alive in the backing tail until reuse.
	clear(dst)
	if events, handled, err := sm.processSteadyTextDelta(dst, ev); handled {
		return events, err
	}
	snap := sm.takeSnapshot()
	defer func() {
		if err != nil {
			// Every error return below is `return nil, err`, which assigns
			// the named events result to nil before this defer runs, so
			// clearing events here would be a no-op. Clear the caller's
			// backing array through dst, whose header those returns do
			// not touch, so no failed-transaction events are retained.
			clear(dst[:cap(dst)])
			events = dst[:0]
			sm.restoreSnapshot(snap)
		}
		sm.txActive = false
		if sm.state == StateTerminal {
			// The response is settled: drop the journal so its checkpoint
			// capacity does not outlive the turn.
			sm.tx = nil
		} else {
			snap.reset()
		}
	}()
	events = dst[:0]

	if sm.state == StateTerminal {
		return nil, &SequenceError{
			Code:     "output_after_terminal",
			Event:    string(ev.Kind),
			Sequence: sm.sequenceNum,
			Message:  "event received after terminal state",
			Err:      ErrOutputAfterTerminal,
		}
	}

	if sm.state == StateInit && ev.Kind != aipapi.EventResponseStarted {
		return nil, &SequenceError{
			Code:     "missing_start",
			Event:    string(ev.Kind),
			Sequence: sm.sequenceNum,
			Message:  "response not started before event",
			Err:      ErrInvalidLifecycleState,
		}
	}

	if err := ValidateEventCount(sm.eventCount+1, sm.limits); err != nil {
		return nil, err
	}
	sm.eventCount++

	switch ev.Kind {
	case aipapi.EventResponseStarted:
		if err := sm.handleResponseStarted(ev, &events); err != nil {
			return nil, err
		}
	case aipapi.EventMessageStarted:
		if err := sm.handleMessageStarted(ev, &events); err != nil {
			return nil, err
		}
	case aipapi.EventTextDelta:
		if err := sm.handleTextDelta(ev, &events); err != nil {
			return nil, err
		}
	case aipapi.EventReasoningDelta, aipapi.EventReasoningSignatureDelta, aipapi.EventReasoningOpaqueDelta, aipapi.EventReasoningPart:
		if err := sm.handleReasoning(ev, &events); err != nil {
			return nil, err
		}
	case aipapi.EventToolCallStarted:
		if err := sm.handleToolCallStarted(ev, &events); err != nil {
			return nil, err
		}
	case aipapi.EventToolCallArgsDelta:
		if err := sm.handleToolCallArgsDelta(ev, &events); err != nil {
			return nil, err
		}
	case aipapi.EventToolCallFinished:
		if err := sm.handleToolCallFinished(ev, &events); err != nil {
			return nil, err
		}
	case aipapi.EventItem:
		if err := sm.handleCarriedItem(ev, &events); err != nil {
			return nil, err
		}
	case aipapi.EventUsageDelta:
		if err := sm.handleUsageDelta(ev, &events); err != nil {
			return nil, err
		}
	case aipapi.EventError:
		if err := sm.handleError(ev, &events); err != nil {
			return nil, err
		}
	case aipapi.EventResponseFinished:
		if err := sm.handleResponseFinished(ev, &events); err != nil {
			return nil, err
		}
	default:
		if err := sm.handleUnknown(ev, &events); err != nil {
			return nil, err
		}
	}

	// Metadata and lifecycle transitions can change serialized size without
	// being represented by a streamed string delta. Validate those bounded
	// checkpoints exactly; hot text/reasoning/tool delta paths remain
	// incremental and do not re-marshal the full trajectory.
	switch ev.Kind {
	case aipapi.EventUsageDelta, aipapi.EventItem, aipapi.EventError, aipapi.EventResponseFinished:
		_, data, snapshotErr := sm.snapshotResource(sm.status)
		if snapshotErr != nil {
			return nil, snapshotErr
		}
		if limitErr := ValidateResourceBytes(data, sm.limits); limitErr != nil {
			return nil, limitErr
		}
		sm.resourceBytes = len(data)
	}
	return events, nil
}

// processSteadyTextDelta is the journal-free fast path for a text delta
// arriving while a message item with an existing text accumulator is
// already open — the steady state of a streaming response. It engages
// only when handleTextDelta provably cannot reach its only post-check
// mutations (message synthesis, accumulator creation, part-index
// journaling): the active item is a message with an open content part
// and a present builder. The remaining failure sources sit before any
// mutation — ValidateEventCount is pure and setResourceBytes errors
// before assigning — so on error the only rollback needed is the
// eventCount increment, matching snapshot restoration exactly, and
// the caller's backing array is cleared exactly as the error defer in
// ProcessCanonicalEventAppend does. Anything outside the proven
// envelope returns handled=false and the caller takes the full
// journaled path untouched.
func (sm *StateMachine) processSteadyTextDelta(dst []StreamEvent, ev aipapi.Event) (events []StreamEvent, handled bool, err error) {
	if ev.Kind != aipapi.EventTextDelta || sm.txActive || sm.state == StateInit || sm.state == StateTerminal {
		return dst, false, nil
	}
	if sm.activeItem == nil || sm.activeItem.Kind != aipapi.ItemKindMessage || sm.activeContentPart == nil {
		return dst, false, nil
	}
	builder := sm.textBuilders[sm.activeItemIdx]
	if builder == nil {
		return dst, false, nil
	}
	if err := ValidateEventCount(sm.eventCount+1, sm.limits); err != nil {
		clear(dst[:cap(dst)])
		return dst[:0], true, err
	}
	sm.eventCount++
	if err := sm.reserveEncodedDelta(ev.Delta); err != nil {
		sm.eventCount--
		clear(dst[:cap(dst)])
		return dst[:0], true, err
	}
	builder.WriteString(ev.Delta)
	outputIndex, contentIndex := outputContentIndexPtrs(sm.activeItemIdx, sm.activeContentIdx)
	events = append(dst[:0], StreamEvent{
		Type:           "response.output_text.delta",
		SequenceNumber: sm.nextSeq(),
		ItemID:         sm.activeItem.ID,
		OutputIndex:    outputIndex,
		ContentIndex:   contentIndex,
		Delta:          ev.Delta,
	})
	return events, true, nil
}

// synthesizeMessageAfterReasoning inserts a message/text boundary when a
// legacy backend emits text deltas after reasoning without EventMessageStarted.
// It does not invent phase, replay, compaction, structured-output, or extension
// semantics.
func (sm *StateMachine) synthesizeMessageAfterReasoning(events *[]StreamEvent) error {
	if sm.activeItem == nil || sm.activeItem.Kind != aipapi.ItemKindReasoning {
		return &SequenceError{
			Code:     "text_delta_without_message",
			Event:    "text.delta",
			Sequence: sm.sequenceNum,
			Message:  "received text delta without active message item",
			Err:      ErrSequenceViolation,
		}
	}
	if err := sm.closeActiveContentPart(events); err != nil {
		return err
	}
	if err := sm.closeActiveItem(events); err != nil {
		return err
	}
	return sm.startMessageItem(events)
}
