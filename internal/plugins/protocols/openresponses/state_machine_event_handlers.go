package openresponses

import (
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func (sm *StateMachine) handleResponseStarted(ev aipapi.Event, events *[]StreamEvent) error {
	if sm.state != StateInit {
		return &SequenceError{
			Code:     "duplicate_start",
			Event:    string(ev.Kind),
			Sequence: sm.sequenceNum,
			Message:  "response already started",
			Err:      ErrInvalidLifecycleState,
		}
	}
	sm.state = StateStarted
	// Reserve the initial response envelope now, even though its wire event
	// is deferred until an output item can be announced.
	_, resourceData, snapshotErr := sm.snapshotResource("in_progress")
	if snapshotErr != nil {
		return snapshotErr
	}
	sm.resourceBytes = len(resourceData)
	if err := sm.validateResourceBudget(); err != nil {
		return err
	}
	// The response.created event is deliberately deferred until an output
	// item has been announced. This makes output_item.added the first event
	// while retaining the created lifecycle event for compatibility.

	return nil
}

func (sm *StateMachine) handleMessageStarted(ev aipapi.Event, events *[]StreamEvent) error {
	if err := sm.closeActiveContentPart(events); err != nil {
		return err
	}
	if err := sm.closeActiveItem(events); err != nil {
		return err
	}
	if err := sm.startMessageItem(events); err != nil {
		return err
	}

	return nil
}

func (sm *StateMachine) handleTextDelta(ev aipapi.Event, events *[]StreamEvent) error {
	if sm.activeItem == nil || sm.activeItem.Kind != aipapi.ItemKindMessage || sm.activeContentPart == nil {
		if err := sm.synthesizeMessageAfterReasoning(events); err != nil {
			return err
		}
	}

	if err := sm.reserveEncodedDelta(ev.Delta); err != nil {
		return err
	}
	builder := sm.textBuilders[sm.activeItemIdx]
	builderPresent := builder != nil
	if builder == nil {
		builder = &deltaBuffer{}
		builder.WriteString(sm.activeContentPart.Text)
		sm.textBuilders[sm.activeItemIdx] = builder
		savedIndex, existed := sm.textPartIndexes[sm.activeItemIdx]
		sm.journalTextPartIndex(sm.activeItemIdx, savedIndex, existed)
		sm.textPartIndexes[sm.activeItemIdx] = sm.activeContentIdx
	}
	sm.journalTextBuffer(sm.activeItemIdx, builder, builderPresent)
	builder.WriteString(ev.Delta)
	*events = append(*events, StreamEvent{
		Type:           "response.output_text.delta",
		SequenceNumber: sm.nextSeq(),
		ItemID:         sm.activeItem.ID,
		OutputIndex:    sm.activeItemIdx, OutputIndexSet: true,
		ContentIndex: sm.activeContentIdx, ContentIndexSet: true,
		Delta: ev.Delta,
	})

	return nil
}

func (sm *StateMachine) trajectoryHasItemID(id string) bool {
	for _, item := range sm.trajectory {
		if item.ID == id {
			return true
		}
	}
	return false
}

func (sm *StateMachine) handleReasoning(ev aipapi.Event, events *[]StreamEvent) error {
	// EventReasoningPart carries one complete historical reasoning part, so
	// it always opens its own item. A progressive reasoning event after a
	// complete part likewise opens a new item (activeReasoningPartComplete).
	// Delta-origin items accumulate within one streamed block: a signature
	// terminates a thinking block, and a complete redacted_thinking
	// envelope is a standalone block. Non-envelope opaque deltas keep
	// appending (compat completed-part translation, fragmented streams).
	opensNewBlock := ev.Kind == aipapi.EventReasoningPart || sm.activeReasoningPartComplete
	// Cache the envelope verdict: the split and terminate checks must
	// agree, and each payload is classified only once.
	redactedEnvelope, redactedEnvelopeChecked := false, false
	if !opensNewBlock && sm.activeItem != nil && sm.activeItem.Kind == aipapi.ItemKindReasoning && sm.activeItem.Reasoning != nil && sm.activeItem.Reasoning.Reasoning != nil {
		part := sm.activeItem.Reasoning.Reasoning
		switch ev.Kind {
		case aipapi.EventReasoningDelta:
			opensNewBlock = part.Signature != "" || (sm.signatureBuilders[sm.activeItemIdx] != nil && len(sm.signatureBuilders[sm.activeItemIdx].data) > 0)
		case aipapi.EventReasoningOpaqueDelta:
			// An envelope splits only when the active item carries payload.
			textPending := part.Text != "" || (sm.reasoningBuilders[sm.activeItemIdx] != nil && len(sm.reasoningBuilders[sm.activeItemIdx].data) > 0)
			sigPending := part.Signature != "" || (sm.signatureBuilders[sm.activeItemIdx] != nil && len(sm.signatureBuilders[sm.activeItemIdx].data) > 0)
			if textPending || sigPending || len(part.Opaque) > 0 {
				redactedEnvelope = isRedactedThinkingEnvelope(ev.Opaque)
				redactedEnvelopeChecked = true
				opensNewBlock = redactedEnvelope
			}
		}
	}
	if sm.activeItem == nil || sm.activeItem.Kind != aipapi.ItemKindReasoning || opensNewBlock {
		if err := sm.closeActiveContentPart(events); err != nil {
			return err
		}
		if err := sm.closeActiveItem(events); err != nil {
			return err
		}

		// Adopt the upstream reasoning identity when the opening event
		// carries one (Responses stream assembly); minted IDs are only
		// for events with no upstream identity. Wire item ID and part
		// ID must agree or replay bridging fails on ID mismatch.
		rsID := "rs_" + strconv.Itoa(len(sm.trajectory))
		if ev.Kind == aipapi.EventReasoningPart && ev.Reasoning != nil {
			if upstreamID := strings.TrimSpace(ev.Reasoning.ID); upstreamID != "" && !sm.trajectoryHasItemID(upstreamID) {
				rsID = upstreamID
			}
		}
		for sm.trajectoryHasItemID(rsID) {
			rsID += "_"
		}
		// Like the message and tool-call handlers, output_item.added always
		// opens in_progress; a terminal upstream status is applied by the
		// part payload below and preserved at close, never announced on
		// the empty added item.
		rsStatus := aipapi.ItemStatusInProgress
		rsItem := aipapi.Item{
			ID:     rsID,
			Kind:   aipapi.ItemKindReasoning,
			Status: rsStatus,
			Reasoning: &aipapi.ReasoningItem{
				Reasoning: &aipapi.ReasoningPart{
					ID:      rsID,
					Dialect: aipapi.ReasoningDialectOpenResponsesItemV1,
					Status:  rsStatus,
					Text:    "",
				},
			},
		}
		sm.trajectory = append(sm.trajectory, rsItem)
		if err := ValidateItemCount(len(sm.trajectory), sm.limits); err != nil {
			return err
		}
		sm.activeItemIdx = len(sm.trajectory) - 1
		sm.activeItem = &sm.trajectory[sm.activeItemIdx]
		sm.activeReasoningPartComplete = false
		if err := sm.reserveItemBytes(*sm.activeItem); err != nil {
			return err
		}

		wItem, err := EncodeItem(*sm.activeItem)
		if err != nil {
			return err
		}

		*events = append(*events, StreamEvent{
			Type:           "response.output_item.added",
			SequenceNumber: sm.nextSeq(),
			OutputIndex:    sm.activeItemIdx, OutputIndexSet: true,
			Item: &wItem,
		})
		if err := sm.appendResponseCreated(events); err != nil {
			return err
		}
	}

	if sm.activeItem.Reasoning == nil || sm.activeItem.Reasoning.Reasoning == nil {
		return &SequenceError{Code: "reasoning_item_missing", Event: string(ev.Kind), Sequence: sm.sequenceNum, Message: "reasoning item payload is unavailable", Err: ErrInvalidLifecycleState}
	}
	// Rebind to the live trajectory item: the item-open block above may
	// have appended (and reallocated) the trajectory. Per-case journaling
	// below stays narrow: text/signature deltas journal only their
	// builders, a complete part always opens a fresh item that rollback
	// truncates, and only the opaque delta mutates the retained part in
	// place, so only it journals an item copy (touchItem in its case).
	sm.activeItem = &sm.trajectory[sm.activeItemIdx]
	part := sm.activeItem.Reasoning.Reasoning
	switch ev.Kind {
	case aipapi.EventReasoningPart:
		if ev.Reasoning == nil {
			return &SequenceError{Code: "reasoning_part_missing", Event: string(ev.Kind), Sequence: sm.sequenceNum, Message: "reasoning part payload is unavailable", Err: ErrInvalidLifecycleState}
		}
		// Responses-dialect parts dual-carry canonical exact fields next
		// to the opaque envelope; the envelope must not ride onto the
		// OpenResponses wire (delta events or nested opaque fields).
		// Share the drop rule with the request encoder. Computed before
		// mutation so the payload reserve below charges only retained
		// carriers: reserveItemBytes at item open charged only the empty
		// skeleton, so without this the complete payload bypassed the
		// resource budget entirely (progressive deltas are charged).
		skipOpaque := dropsDualCarriedResponsesOpaque(ev.Reasoning)
		if err := sm.reserveEncodedDelta(ev.Reasoning.Text); err != nil {
			return err
		}
		if err := sm.reserveEncodedDelta(ev.Reasoning.Signature); err != nil {
			return err
		}
		if err := sm.reserveBytes(len(ev.Reasoning.Summary)); err != nil {
			return err
		}
		if err := sm.reserveBytes(len(ev.Reasoning.Content)); err != nil {
			return err
		}
		if err := sm.reserveBytes(len(ev.Reasoning.EncryptedContent)); err != nil {
			return err
		}
		if !skipOpaque {
			if err := sm.reserveBytes(len(ev.Reasoning.Opaque)); err != nil {
				return err
			}
		}
		part.Dialect = ev.Reasoning.Dialect
		if ev.Reasoning.Status != "" {
			part.Status = ev.Reasoning.Status
			sm.activeItem.Status = ev.Reasoning.Status
		}
		// The resolved item ID (trimmed, collision-safe) is the identity
		// carried on the wire and on the part; never reintroduce the raw
		// upstream spelling.
		part.ID = sm.activeItem.ID
		part.Text = ev.Reasoning.Text
		part.Signature = ev.Reasoning.Signature
		if skipOpaque {
			part.Opaque = part.Opaque[:0]
			// The trajectory part now carries exact fields without the
			// Responses envelope: label it with the dialect those fields
			// claim on the wire (matching DecodeItem) so replay bridging
			// sees the representation the payload actually has.
			part.Dialect = aipapi.ReasoningDialectOpenResponsesItemV1
		} else {
			part.Opaque = append(part.Opaque[:0], ev.Reasoning.Opaque...)
		}
		part.Summary = append(part.Summary[:0], ev.Reasoning.Summary...)
		part.SummaryPresent = ev.Reasoning.SummaryPresent
		part.Content = append(part.Content[:0], ev.Reasoning.Content...)
		part.ContentPresent = ev.Reasoning.ContentPresent
		part.EncryptedContent = append(part.EncryptedContent[:0], ev.Reasoning.EncryptedContent...)
		part.EncryptedContentPresent = ev.Reasoning.EncryptedContentPresent
		sm.activeReasoningPartComplete = true
		if part.Text != "" {
			*events = append(*events, StreamEvent{Type: "response.reasoning.delta", SequenceNumber: sm.nextSeq(), ItemID: sm.activeItem.ID, OutputIndex: sm.activeItemIdx, OutputIndexSet: true, ContentIndex: 0, ContentIndexSet: true, Delta: part.Text})
		}
		if part.Signature != "" {
			*events = append(*events, StreamEvent{Type: "response.reasoning.signature.delta", SequenceNumber: sm.nextSeq(), ItemID: sm.activeItem.ID, OutputIndex: sm.activeItemIdx, OutputIndexSet: true, ContentIndex: 0, ContentIndexSet: true, Signature: part.Signature})
		}
		if len(part.Opaque) > 0 && !skipOpaque {
			*events = append(*events, StreamEvent{Type: "response.reasoning.opaque.delta", SequenceNumber: sm.nextSeq(), ItemID: sm.activeItem.ID, OutputIndex: sm.activeItemIdx, OutputIndexSet: true, ContentIndex: 0, ContentIndexSet: true, Opaque: append([]byte(nil), part.Opaque...)})
		}
	case aipapi.EventReasoningDelta:
		if err := sm.reserveEncodedDelta(ev.Delta); err != nil {
			return err
		}
		builder := sm.reasoningBuilders[sm.activeItemIdx]
		builderPresent := builder != nil
		if builder == nil {
			builder = &deltaBuffer{}
			builder.WriteString(part.Text)
			sm.reasoningBuilders[sm.activeItemIdx] = builder
		}
		sm.journalReasoningBuffer(sm.activeItemIdx, builder, builderPresent)
		builder.WriteString(ev.Delta)
		*events = append(*events, StreamEvent{
			Type:           "response.reasoning.delta",
			SequenceNumber: sm.nextSeq(),
			ItemID:         sm.activeItem.ID,
			OutputIndex:    sm.activeItemIdx, OutputIndexSet: true,
			ContentIndex: 0, ContentIndexSet: true,
			Delta: ev.Delta,
		})
	case aipapi.EventReasoningSignatureDelta:
		// Charge the signature to the resource budget and accumulate it
		// in a builder like reasoning text: += on part.Signature copies
		// the whole prefix per delta and never charged the budget. The
		// accumulated length is also bounded by the canonical per-part
		// signature cap, which the 16 MiB resource budget alone does not
		// imply: materializing an over-cap part would produce a
		// ReasoningPart that aipapi validation rejects on replay.
		accumulated := len(part.Signature)
		if builder := sm.signatureBuilders[sm.activeItemIdx]; builder != nil {
			accumulated = len(builder.data)
		}
		if len(ev.Signature) > aipapi.MaxReasoningSignatureBytes-accumulated {
			return &LimitExceededError{
				Param:   "reasoning_signature_size",
				Limit:   aipapi.MaxReasoningSignatureBytes,
				Actual:  accumulated + len(ev.Signature),
				Message: "accumulated reasoning signature exceeds canonical limit",
				Err:     ErrLimitExceeded,
			}
		}
		if err := sm.reserveEncodedDelta(ev.Signature); err != nil {
			return err
		}
		builder := sm.signatureBuilders[sm.activeItemIdx]
		builderPresent := builder != nil
		if builder == nil {
			builder = &deltaBuffer{}
			builder.WriteString(part.Signature)
			sm.signatureBuilders[sm.activeItemIdx] = builder
		}
		sm.journalSignatureBuffer(sm.activeItemIdx, builder, builderPresent)
		builder.WriteString(ev.Signature)
		*events = append(*events, StreamEvent{
			Type:           "response.reasoning.signature.delta",
			SequenceNumber: sm.nextSeq(),
			ItemID:         sm.activeItem.ID,
			OutputIndex:    sm.activeItemIdx, OutputIndexSet: true,
			ContentIndex: 0, ContentIndexSet: true,
			Signature: ev.Signature,
		})
	case aipapi.EventReasoningOpaqueDelta:
		// Charge opaque bytes to the resource budget like every other
		// reasoning carrier before retaining them.
		if err := sm.reserveBytes(len(ev.Opaque)); err != nil {
			return err
		}
		// The append below mutates the retained trajectory part in place
		// (unlike the builder-journaled text/signature deltas), so the
		// item copy must be journaled for rollback.
		sm.touchItem(sm.activeItemIdx)
		part.Opaque = append(part.Opaque, ev.Opaque...)
		*events = append(*events, StreamEvent{
			Type:           "response.reasoning.opaque.delta",
			SequenceNumber: sm.nextSeq(),
			ItemID:         sm.activeItem.ID,
			OutputIndex:    sm.activeItemIdx, OutputIndexSet: true,
			ContentIndex: 0, ContentIndexSet: true,
			Opaque: append([]byte(nil), ev.Opaque...),
		})
		if redactedEnvelope || (!redactedEnvelopeChecked && isRedactedThinkingEnvelope(ev.Opaque)) {
			// A complete redacted envelope terminates its item.
			sm.activeReasoningPartComplete = true
		}
	}

	return nil
}

func (sm *StateMachine) handleToolCallStarted(ev aipapi.Event, events *[]StreamEvent) error {
	// A new parallel tool call may begin while another tool call remains
	// open. Close ordinary text/reasoning items, but keep existing tool
	// calls indexed so their later deltas can be interleaved safely.
	if sm.activeItem != nil && sm.activeItem.Kind != aipapi.ItemKindToolCall {
		if err := sm.closeActiveContentPart(events); err != nil {
			return err
		}
		if err := sm.closeActiveItem(events); err != nil {
			return err
		}
	}

	callID := ev.ToolCallID
	if callID == "" {
		callID = "call_" + strconv.Itoa(len(sm.trajectory))
	}

	tcItem := aipapi.Item{
		ID:     "fc_" + strconv.Itoa(len(sm.trajectory)),
		Kind:   aipapi.ItemKindToolCall,
		Status: aipapi.ItemStatusInProgress,
		ToolCall: &aipapi.ToolCallItem{
			CallID:    callID,
			Name:      ev.ToolName,
			Arguments: "",
		},
	}
	sm.trajectory = append(sm.trajectory, tcItem)
	if err := ValidateItemCount(len(sm.trajectory), sm.limits); err != nil {
		return err
	}
	sm.activeItemIdx = len(sm.trajectory) - 1
	sm.activeItem = &sm.trajectory[sm.activeItemIdx]
	sm.activeReasoningPartComplete = false
	if err := sm.reserveItemBytes(*sm.activeItem); err != nil {
		return err
	}
	if sm.activeToolCalls == nil {
		sm.activeToolCalls = make(map[string]int)
	}
	if _, exists := sm.activeToolCalls[callID]; exists {
		return &SequenceError{Code: "duplicate_tool_call", Event: string(ev.Kind), ID: callID, Sequence: sm.sequenceNum, Message: "tool call ID already active", Err: ErrMismatchedID}
	}
	sm.touchToolCall(callID)
	sm.activeToolCalls[callID] = sm.activeItemIdx

	wItem, err := EncodeItem(*sm.activeItem)
	if err != nil {
		return err
	}

	*events = append(*events, StreamEvent{
		Type:           "response.output_item.added",
		SequenceNumber: sm.nextSeq(),
		OutputIndex:    sm.activeItemIdx, OutputIndexSet: true,
		Item: &wItem,
	})
	if err := sm.appendResponseCreated(events); err != nil {
		return err
	}

	return nil
}

func (sm *StateMachine) handleToolCallArgsDelta(ev aipapi.Event, events *[]StreamEvent) error {
	callID := ev.ToolCallID
	if callID == "" && sm.activeItem != nil && sm.activeItem.Kind == aipapi.ItemKindToolCall {
		callID = sm.activeItem.ToolCall.CallID
	}
	idx, ok := sm.activeToolCalls[callID]
	if !ok || idx < 0 || idx >= len(sm.trajectory) || sm.trajectory[idx].ToolCall == nil {
		return &SequenceError{Code: "tool_args_without_item", Event: string(ev.Kind), ID: callID, Sequence: sm.sequenceNum, Message: "tool call args delta without active tool call item", Err: ErrMismatchedID}
	}
	if !utf8.ValidString(ev.Delta) {
		return &SequenceError{Code: "invalid_tool_arguments_utf8", Event: string(ev.Kind), ID: callID, Sequence: sm.sequenceNum, Message: "tool argument delta is not valid UTF-8"}
	}
	if err := sm.reserveEncodedDelta(ev.Delta); err != nil {
		return err
	}
	item := &sm.trajectory[idx]
	builder := sm.toolArgBuilders[idx]
	builderPresent := builder != nil
	if builder == nil {
		builder = &deltaBuffer{}
		builder.WriteString(item.ToolCall.Arguments)
		sm.toolArgBuilders[idx] = builder
	}
	sm.journalToolArgBuffer(idx, builder, builderPresent)
	builder.WriteString(ev.Delta)
	*events = append(*events, StreamEvent{Type: "response.function_call_arguments.delta", SequenceNumber: sm.nextSeq(), ItemID: item.ID, OutputIndex: idx, OutputIndexSet: true, CallID: item.ToolCall.CallID, Delta: ev.Delta})

	return nil
}

func (sm *StateMachine) handleToolCallFinished(ev aipapi.Event, events *[]StreamEvent) error {
	callID := ev.ToolCallID
	if callID == "" && sm.activeItem != nil && sm.activeItem.Kind == aipapi.ItemKindToolCall {
		callID = sm.activeItem.ToolCall.CallID
	}
	idx, ok := sm.activeToolCalls[callID]
	if !ok || idx < 0 || idx >= len(sm.trajectory) || sm.trajectory[idx].ToolCall == nil {
		return &SequenceError{Code: "tool_finished_without_item", Event: string(ev.Kind), ID: callID, Sequence: sm.sequenceNum, Message: "tool call finished without active tool call item", Err: ErrMismatchedID}
	}
	if err := sm.closeToolCallAt(idx, events); err != nil {
		return err
	}

	return nil
}

func (sm *StateMachine) handleCarriedItem(ev aipapi.Event, events *[]StreamEvent) error {
	// A standalone canonical item carrier (provider compaction item in a
	// compacted ordered window). It is not content-class output and never
	// synthesizes message/reasoning/tool semantics; legacy normalizers never
	// produce it. Close any active item and append the carried item in
	// trajectory order, marking an empty status completed.
	if ev.Item == nil {
		return &SequenceError{
			Code:     "item_event_without_item",
			Event:    string(ev.Kind),
			Sequence: sm.sequenceNum,
			Message:  "item event carried no canonical item",
			Err:      ErrInvalidLifecycleState,
		}
	}
	if err := sm.closeActiveContentPart(events); err != nil {
		return err
	}
	if err := sm.closeActiveItem(events); err != nil {
		return err
	}
	carried := cloneItem(*ev.Item)
	if carried.Status == "" {
		carried.Status = aipapi.ItemStatusCompleted
	}
	if carried.Kind == aipapi.ItemKindReasoning && carried.Reasoning != nil && carried.Reasoning.Reasoning != nil && carried.Reasoning.Reasoning.Status == "" {
		carried.Reasoning.Reasoning.Status = carried.Status
	}
	sm.trajectory = append(sm.trajectory, carried)
	if err := ValidateItemCount(len(sm.trajectory), sm.limits); err != nil {
		return err
	}
	sm.activeItemIdx = len(sm.trajectory) - 1
	sm.activeItem = &sm.trajectory[sm.activeItemIdx]
	if err := sm.reserveItemBytes(*sm.activeItem); err != nil {
		return err
	}

	wItem, err := EncodeItem(*sm.activeItem)
	if err != nil {
		return err
	}
	*events = append(*events, StreamEvent{
		Type:           "response.output_item.added",
		SequenceNumber: sm.nextSeq(),
		OutputIndex:    sm.activeItemIdx, OutputIndexSet: true,
		Item: &wItem,
	})
	if err := sm.appendResponseCreated(events); err != nil {
		return err
	}
	// Standalone items are complete when carried; emit the done marker.
	if err := sm.closeActiveItem(events); err != nil {
		return err
	}

	return nil
}

func (sm *StateMachine) handleUsageDelta(ev aipapi.Event, events *[]StreamEvent) error {
	// Canonical usage events are deltas. Fold them exactly as
	// aipapi.Collected.AccumulateUsage folds one turn: an explicit
	// client-visible perspective (the executor's reconstructed token
	// accounting) replaces the provider-reported fallback counters once and
	// later fallback deltas are ignored, while split-plane provider deltas
	// (Anthropic reports input at message_start and output at message_delta)
	// accumulate. TestStateMachine_UsageFoldingMatchesCollected pins the
	// equivalence. The wire total covers the accumulated inclusive input plus
	// output, mirroring the Responses frontend.
	entries, explicit := usageEntries(ev)
	if !explicit && sm.usageSelected {
		return nil
	}
	if explicit && !sm.usageSelected {
		sm.usage = UsageStats{}
		sm.usageSelected = true
	}
	for _, entry := range entries {
		sm.foldUsage(entry)
	}
	if sm.usage.InputTokens+sm.usage.OutputTokens > 0 {
		sm.usage.TotalTokens = sm.usage.InputTokens + sm.usage.OutputTokens
	}
	return nil
}

// usageEntries mirrors aipapi.Collected.AccumulateUsage and its
// clientVisibleUsageEntries helper (pkg/aipapi/events.go), including the
// fallback: every client-visible usage scope selects the explicit
// perspective, a scope-less event whose own accounting plane is
// client-visible does too, and every other shape folds the event's shell
// totals (a scoped payload with no client-visible entry included). Change the
// two together; TestStateMachine_UsageFoldingMatchesCollected is the
// differential check.
func usageEntries(ev aipapi.Event) ([]aipapi.ScopedUsageDelta, bool) {
	if len(ev.UsageScopes) > 0 {
		entries := make([]aipapi.ScopedUsageDelta, 0, len(ev.UsageScopes))
		for _, scope := range ev.UsageScopes {
			if scope.Accounting.Plane == aipapi.UsagePlaneClientVisible {
				entries = append(entries, scope)
			}
		}
		if len(entries) > 0 {
			return entries, true
		}
		return []aipapi.ScopedUsageDelta{shellUsage(ev)}, false
	}
	if ev.Accounting.Plane == aipapi.UsagePlaneClientVisible {
		return []aipapi.ScopedUsageDelta{shellUsage(ev)}, true
	}
	return []aipapi.ScopedUsageDelta{shellUsage(ev)}, false
}

// shellUsage returns the event's own legacy totals as one usage entry,
// mirroring aipapi's shellUsageEntry.
func shellUsage(ev aipapi.Event) aipapi.ScopedUsageDelta {
	return aipapi.ScopedUsageDelta{
		InputTokens:      ev.InputTokens,
		OutputTokens:     ev.OutputTokens,
		CacheReadTokens:  ev.CacheReadTokens,
		CacheWriteTokens: ev.CacheWriteTokens,
		ReasoningTokens:  ev.ReasoningTokens,
		TotalTokens:      ev.TotalTokens,
		UsagePresence:    ev.UsagePresence,
		Accounting:       ev.Accounting,
	}
}

// foldUsage adds one usage entry, honoring its own cache inclusion metadata
// exactly as aipapi.Collected does, and keeps the wire-shaped counters.
func (sm *StateMachine) foldUsage(entry aipapi.ScopedUsageDelta) {
	inclusiveInput := entry.InputTokens
	if entry.Accounting.InputTokensExcludeCacheRead {
		inclusiveInput += entry.CacheReadTokens
	}
	if entry.Accounting.InputTokensExcludeCacheWrite {
		inclusiveInput += entry.CacheWriteTokens
	}
	sm.usage.InputTokens += inclusiveInput
	sm.usage.OutputTokens += entry.OutputTokens
	sm.usage.CachedTokens += entry.CacheReadTokens
	sm.usage.ReasoningTokens += entry.ReasoningTokens
	if entry.TotalTokens != 0 {
		sm.usage.TotalTokens = entry.TotalTokens
	}
}

func (sm *StateMachine) handleError(ev aipapi.Event, events *[]StreamEvent) error {
	if !sm.responseCreatedEmitted {
		if err := sm.startMessageItem(events); err != nil {
			return err
		}
	}
	if err := sm.reserveEncodedDelta(ev.ErrorMessage); err != nil {
		return err
	}
	if err := sm.closeActiveContentPart(events); err != nil {
		return err
	}
	if err := sm.closeActiveItem(events); err != nil {
		return err
	}
	for _, idx := range sm.activeToolCallIndexes() {
		if err := sm.closeToolCallAt(idx, events); err != nil {
			return err
		}
	}

	sm.status = "failed"
	sm.streamErr = &aipapi.StreamError{
		Code:    ev.ErrorCode,
		Message: ev.ErrorMessage,
	}
	sm.state = StateTerminal

	wireRes, _, err := sm.snapshotResource("failed")
	if err != nil {
		return err
	}

	*events = append(*events, StreamEvent{
		Type:           "response.failed",
		SequenceNumber: sm.nextSeq(),
		Response:       wireRes,
	})

	return nil
}

func (sm *StateMachine) handleResponseFinished(ev aipapi.Event, events *[]StreamEvent) error {
	if !sm.responseCreatedEmitted {
		if err := sm.startMessageItem(events); err != nil {
			return err
		}
	}
	if err := sm.closeActiveContentPart(events); err != nil {
		return err
	}
	if err := sm.closeActiveItem(events); err != nil {
		return err
	}
	for _, idx := range sm.activeToolCallIndexes() {
		if err := sm.closeToolCallAt(idx, events); err != nil {
			return err
		}
	}

	finalStatus := "completed"
	switch {
	case ev.ResponseStatus == "incomplete":
		// Explicit upstream incomplete semantics win regardless of the
		// finish reason so non-length reasons (content_filter,
		// interruption, unknown, ...) are never rewritten to completed.
		finalStatus = "incomplete"
	case ev.ResponseStatus == "completed":
		// Explicit upstream completed semantics win too; a completed
		// response may legitimately carry finish_reason content_filter.
		finalStatus = "completed"
	case ev.FinishReason == "length" || ev.FinishReason == "max_tokens":
		// Legacy providers do not carry explicit response status; keep the
		// token-limit inference for their terminal event.
		finalStatus = "incomplete"
	}
	if ev.FinishReason == "content_filter" {
		// A refusal surfaces its lexeme in incomplete_details on every
		// transport while the status contract above stays untouched: it is
		// a complete decision, never length taxonomy, never clean-stop.
		sm.envelope.IncompleteReason = "content_filter"
	}
	sm.status = finalStatus
	sm.state = StateTerminal

	wireRes, _, err := sm.snapshotResource(finalStatus)
	if err != nil {
		return err
	}

	eventType := "response.completed"
	if finalStatus == "incomplete" {
		eventType = "response.incomplete"
	}

	*events = append(*events, StreamEvent{
		Type:           eventType,
		SequenceNumber: sm.nextSeq(),
		Response:       wireRes,
	})

	return nil
}

func (sm *StateMachine) handleUnknown(ev aipapi.Event, events *[]StreamEvent) error {
	if strings.Contains(string(ev.Kind), ":") {
		*events = append(*events, StreamEvent{
			Type:           string(ev.Kind),
			SequenceNumber: sm.nextSeq(),
		})
	} else {
		return &SequenceError{
			Code:     "unknown_event_type",
			Event:    string(ev.Kind),
			Sequence: sm.sequenceNum,
			Message:  "unknown unprefixed event type",
			Err:      ErrUnknownDiscriminator,
		}
	}
	return nil
}
