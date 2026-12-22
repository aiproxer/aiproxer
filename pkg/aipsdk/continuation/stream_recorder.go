package continuation

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// StreamRecorder observes canonical events and attempts one terminal write.
// Storage failures are deliberately retained as diagnostics only; they never
// become stream errors and therefore cannot trigger retry after commitment.
type StreamRecorder struct {
	mu                sync.Mutex
	recorder          Recorder
	record            ContinuationRecord
	events            []aipapi.Event
	eventDialects     [][]aipapi.ReasoningDialect
	eventBytes        int64
	isClosed          bool
	stored            bool
	overflow          bool
	storeErr          error
	cleanup           func()
	reasoningDialects []aipapi.ReasoningDialect
}

// NewStreamRecorder creates an observer for one reserved response record.
func NewStreamRecorder(recorder Recorder, record ContinuationRecord, cleanup func()) *StreamRecorder {
	if cleanup == nil {
		panic("continuation: stream recorder cleanup callback is required")
	}
	return &StreamRecorder{
		recorder:   recorder,
		record:     CloneRecord(record),
		cleanup:    cleanup,
		eventBytes: EstimateItemsBytes(record.InputItems),
	}
}

// Observe records a defensive copy of each event and stores only after the
// canonical terminal event. Non-terminal failures and cancellation are never
// eligible for persistence.
func (r *StreamRecorder) Observe(ctx context.Context, event aipapi.Event) {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.isClosed || r.stored || r.overflow {
		r.mu.Unlock()
		return
	}
	size := recorderEventSize(event)
	overflow := size < 0 || r.eventBytes > math.MaxInt64-size
	if maxBytes := r.record.Policy.Limits.MaxRecordBytes; !overflow && maxBytes > 0 && r.eventBytes+size > maxBytes {
		overflow = true
	}
	if overflow {
		r.overflow = true
		r.stored = true
		release := r.cleanup
		r.cleanup = nil
		r.mu.Unlock()
		safeRunCleanup(release)
		return
	}

	r.events = append(r.events, event.Clone())
	r.eventDialects = append(r.eventDialects, r.reasoningDialectsForEvent(event))
	r.eventBytes += size
	if event.Kind != aipapi.EventResponseFinished && event.Kind != aipapi.EventError {
		r.mu.Unlock()
		return
	}
	record := CloneRecord(r.record)
	record.Terminal = true
	if event.Kind == aipapi.EventError {
		record.Status = RecordStatusFailed
	} else {
		record.Status = terminalStatusFromEvent(event)
	}
	record.OutputItems = outputItems(r.events, r.eventDialects)
	record.MaterializedBytes = EstimateItemsBytes(record.InputItems) + EstimateItemsBytes(record.OutputItems)
	recorder := r.recorder
	release := r.cleanup
	r.cleanup = nil
	r.stored = true
	r.mu.Unlock()
	if recorder == nil {
		safeRunCleanup(release)
		return
	}
	if err := safeRecordTerminal(ctx, recorder, record); err != nil {
		r.mu.Lock()
		r.storeErr = err
		r.mu.Unlock()
		safeRunCleanup(release)
	}
}

// terminalStatusFromEvent maps one canonical terminal event to the record
// status, using the same precedence as the OpenResponses state machine and the
// compaction detector: an explicit ResponseStatus is authoritative; otherwise
// only the output-limit finish taxonomy marks the record incomplete. Refusal
// lexemes (refusal, content_filter, SAFETY, guardrail_intervened, ...) are
// complete upstream decisions: recording them as incomplete would make the
// stores reject the record under the default policy while the wire already
// reported the turn as completed, breaking previous_response_id continuity.
func terminalStatusFromEvent(event aipapi.Event) RecordStatus {
	if status := strings.ToLower(strings.TrimSpace(event.ResponseStatus)); status != "" {
		if status == "incomplete" {
			return RecordStatusIncomplete
		}
		return RecordStatusCompleted
	}
	switch strings.ToLower(strings.TrimSpace(event.FinishReason)) {
	case "length", "max_tokens", "max_output_tokens":
		return RecordStatusIncomplete
	default:
		return RecordStatusCompleted
	}
}

func safeRecordTerminal(ctx context.Context, recorder Recorder, record ContinuationRecord) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("continuation: terminal recorder panicked: %v", recovered)
		}
	}()
	return recorder.RecordTerminal(ctx, record)
}

func safeRunCleanup(release func()) {
	if release == nil {
		return
	}
	defer func() { _ = recover() }()
	release()
}

// OwnsContinuationReservation identifies the recorder as the owner of the
// reservation cleanup callback passed at construction time.
func (r *StreamRecorder) OwnsContinuationReservation() bool { return r != nil }

// ContinuationReservationCleanupConsumed reports whether the recorder detached
// its cleanup callback.
func (r *StreamRecorder) ContinuationReservationCleanupConsumed() bool {
	if r == nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cleanup == nil
}

// SetLineage replaces the stored lineage and native requirements before the
// terminal write. It is idempotent and ignored once the recorder has stored,
// overflowed, or closed.
func (r *StreamRecorder) SetLineage(lineage Lineage, native []NativeRequirement) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.isClosed || r.stored || r.overflow {
		return
	}
	r.record.Lineage = lineage
	r.record.NativeRequirements = append([]NativeRequirement(nil), native...)
}

// SetReasoningDialects records the reasoning dialects the surfaced attempt
// can replay, used to label dialect-less streaming reasoning output.
func (r *StreamRecorder) SetReasoningDialects(dialects []aipapi.ReasoningDialect) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reasoningDialects = aipapi.NormalizeReasoningDialects(dialects)
}

func streamReasoningDialects(observed []aipapi.ReasoningDialect, native []NativeRequirement) []aipapi.ReasoningDialect {
	out := append([]aipapi.ReasoningDialect(nil), observed...)
	for _, req := range native {
		if req.Kind == "reasoning" && req.Dialect != "" {
			out = append(out, aipapi.ReasoningDialect(req.Dialect))
		}
	}
	return aipapi.NormalizeReasoningDialects(out)
}

func preferredReasoningDialect(dialects []aipapi.ReasoningDialect, opaque, signed bool) aipapi.ReasoningDialect {
	if len(dialects) == 0 {
		return ""
	}
	has := make(map[aipapi.ReasoningDialect]bool, len(dialects))
	for _, d := range dialects {
		has[d] = true
	}
	if opaque && has[aipapi.ReasoningDialectAnthropicRedactedThinkingV1] {
		return aipapi.ReasoningDialectAnthropicRedactedThinkingV1
	}
	preferred := make([]aipapi.ReasoningDialect, 0, 4)
	if signed {
		preferred = append(preferred, aipapi.ReasoningDialectAnthropicThinkingV1)
	}
	preferred = append(preferred,
		aipapi.ReasoningDialectOpenAIChatTextV1,
		aipapi.ReasoningDialectOpenAIResponsesItemV1,
		aipapi.ReasoningDialectOpenResponsesItemV1,
	)
	for _, d := range preferred {
		if has[d] {
			return d
		}
	}
	for _, d := range dialects {
		if d == aipapi.ReasoningDialectAnthropicRedactedThinkingV1 && !opaque {
			continue
		}
		if d == aipapi.ReasoningDialectAnthropicThinkingV1 && !signed {
			continue
		}
		return d
	}
	if has[aipapi.ReasoningDialectAnthropicThinkingV1] {
		return aipapi.ReasoningDialectAnthropicThinkingV1
	}
	return dialects[0]
}

// ReleaseContinuationReservation consumes the reservation cleanup callback
// without attempting to persist a terminal record.
func (r *StreamRecorder) ReleaseContinuationReservation() {
	if r == nil {
		return
	}
	r.mu.Lock()
	release := r.cleanup
	r.cleanup = nil
	r.stored = true
	r.mu.Unlock()
	safeRunCleanup(release)
}

// FinalizeIncomplete persists the events observed so far as an incomplete
// terminal record. It is idempotent.
func (r *StreamRecorder) FinalizeIncomplete(ctx context.Context) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	if r.stored || r.overflow {
		err := r.storeErr
		r.mu.Unlock()
		return err
	}
	record := CloneRecord(r.record)
	record.Terminal = true
	record.Status = RecordStatusIncomplete
	record.OutputItems = outputItems(r.events, r.eventDialects)
	record.MaterializedBytes = EstimateItemsBytes(record.InputItems) + EstimateItemsBytes(record.OutputItems)
	recorder := r.recorder
	release := r.cleanup
	r.stored = true
	r.cleanup = nil
	r.mu.Unlock()
	if recorder == nil {
		safeRunCleanup(release)
		return nil
	}
	var recordErr error
	func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				recordErr = fmt.Errorf("continuation: terminal recorder panicked: %v", recovered)
			}
		}()
		recordErr = recorder.RecordTerminal(ctx, record)
	}()
	if recordErr != nil {
		r.mu.Lock()
		r.storeErr = recordErr
		r.mu.Unlock()
		safeRunCleanup(release)
		return recordErr
	}
	return nil
}

func recorderEventSize(event aipapi.Event) int64 {
	return int64(event.PayloadBytes())
}

// Close is idempotent and does not turn a partial/cancelled stream into a
// stored continuation record.
func (r *StreamRecorder) Close() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	r.isClosed = true
	stored := r.stored
	release := r.cleanup
	if !stored {
		r.cleanup = nil
	}
	r.mu.Unlock()
	if !stored {
		safeRunCleanup(release)
	}
	return nil
}

// StorageError exposes a best-effort persistence failure for diagnostics/tests.
func (r *StreamRecorder) StorageError() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.storeErr
}

func (r *StreamRecorder) reasoningDialectsForEvent(event aipapi.Event) []aipapi.ReasoningDialect {
	switch event.Kind {
	case aipapi.EventReasoningDelta, aipapi.EventReasoningSignatureDelta,
		aipapi.EventReasoningOpaqueDelta, aipapi.EventReasoningPart:
	case aipapi.EventItem:
		if event.Item == nil || event.Item.Kind != aipapi.ItemKindReasoning {
			return nil
		}
	default:
		return nil
	}
	return streamReasoningDialects(r.reasoningDialects, r.record.NativeRequirements)
}

func resolveReasoningDialect(dialects []aipapi.ReasoningDialect, opaque, signed bool) aipapi.ReasoningDialect {
	if dialect := preferredReasoningDialect(dialects, opaque, signed); dialect != "" {
		return dialect
	}
	return aipapi.ReasoningDialectOpenResponsesItemV1
}

func cloneRecordedReasoningPart(part *aipapi.ReasoningPart, dialects []aipapi.ReasoningDialect) *aipapi.ReasoningPart {
	out := *part
	if out.Dialect == "" {
		out.Dialect = resolveReasoningDialect(dialects, len(out.Opaque) > 0, out.Signature != "")
	}
	out.Opaque = slices.Clone(part.Opaque)
	out.Summary = slices.Clone(part.Summary)
	out.Content = slices.Clone(part.Content)
	out.EncryptedContent = slices.Clone(part.EncryptedContent)
	return &out
}

func outputItems(events []aipapi.Event, eventDialects [][]aipapi.ReasoningDialect) []aipapi.Item {
	items := make([]aipapi.Item, 0, 2)
	var text strings.Builder
	var messageParts []aipapi.ContentPart
	// messageParts accumulates completed content parts (flushed text runs
	// and media references) in arrival order, so a media reference between
	// two text deltas keeps its position instead of moving after all text.
	flushTextPart := func() {
		if text.Len() == 0 {
			return
		}
		messageParts = append(messageParts, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: text.String()})
		text.Reset()
	}
	var reasoningActive bool
	var reasoningDialects []aipapi.ReasoningDialect
	var reasoningText strings.Builder
	var reasoningSig strings.Builder
	var reasoningOpaque []byte
	type toolCallAssembly struct {
		item *aipapi.ToolCallItem
		args strings.Builder
	}
	toolCalls := make(map[string]*toolCallAssembly)
	toolOrder := make([]string, 0)
	var activeToolID string

	flushText := func() {
		flushTextPart()
		if len(messageParts) == 0 {
			return
		}
		items = append(items, aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Status: aipapi.ItemStatusCompleted, Content: messageParts})
		messageParts = nil
	}
	flushReasoning := func() {
		if !reasoningActive {
			return
		}
		if reasoningText.Len() == 0 && reasoningSig.Len() == 0 && len(reasoningOpaque) == 0 {
			reasoningActive = false
			reasoningDialects = nil
			return
		}
		items = append(items, aipapi.Item{Kind: aipapi.ItemKindReasoning, Status: aipapi.ItemStatusCompleted, Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
			Dialect:   resolveReasoningDialect(reasoningDialects, len(reasoningOpaque) > 0, reasoningSig.Len() > 0),
			Text:      reasoningText.String(),
			Signature: reasoningSig.String(),
			Opaque:    append([]byte(nil), reasoningOpaque...),
		}}})
		reasoningText.Reset()
		reasoningSig.Reset()
		reasoningOpaque = nil
		reasoningDialects = nil
		reasoningActive = false
	}
	startReasoning := func(dialects []aipapi.ReasoningDialect) {
		if reasoningActive && !slices.Equal(reasoningDialects, dialects) {
			flushReasoning()
		}
		if !reasoningActive {
			reasoningActive = true
			reasoningDialects = dialects
		}
	}
	applyToolCallEvent := func(item *aipapi.ToolCallItem, event aipapi.Event) {
		if event.ToolName != "" {
			item.Name = event.ToolName
		}
		if event.CustomTool {
			item.CustomTool = true
		}
		if event.ProviderToolItemID != "" {
			item.ProviderItemID = event.ProviderToolItemID
		}
	}
	for index, event := range events {
		var recordedDialects []aipapi.ReasoningDialect
		if index < len(eventDialects) {
			recordedDialects = eventDialects[index]
		}
		switch event.Kind {
		case aipapi.EventTextDelta:
			flushReasoning()
			text.WriteString(event.Delta)
		case aipapi.EventReasoningDelta:
			flushText()
			if reasoningActive && reasoningSig.Len() > 0 {
				flushReasoning()
			}
			startReasoning(recordedDialects)
			reasoningText.WriteString(event.Delta)
		case aipapi.EventReasoningSignatureDelta:
			flushText()
			startReasoning(recordedDialects)
			reasoningSig.WriteString(event.Signature)
		case aipapi.EventReasoningOpaqueDelta:
			flushText()
			flushReasoning()
			if len(event.Opaque) > 0 {
				part := &aipapi.ReasoningPart{
					Dialect: resolveReasoningDialect(recordedDialects, true, false),
					Opaque:  append([]byte(nil), event.Opaque...),
				}
				items = append(items, aipapi.Item{Kind: aipapi.ItemKindReasoning, Status: aipapi.ItemStatusCompleted, Reasoning: &aipapi.ReasoningItem{Reasoning: part}})
			}
		case aipapi.EventReasoningPart:
			flushText()
			flushReasoning()
			if event.Reasoning != nil {
				items = append(items, aipapi.Item{Kind: aipapi.ItemKindReasoning, Status: aipapi.ItemStatusCompleted, Reasoning: &aipapi.ReasoningItem{
					Reasoning: cloneRecordedReasoningPart(event.Reasoning, recordedDialects),
				}})
			}
		case aipapi.EventItem:
			flushText()
			flushReasoning()
			if event.Item != nil {
				item := aipapi.CloneCall(aipapi.Call{Items: []aipapi.Item{*event.Item}}).Items[0]
				item.ID = ""
				if item.Kind == aipapi.ItemKindReasoning && item.Reasoning != nil && item.Reasoning.Reasoning != nil && item.Reasoning.Reasoning.Dialect == "" {
					rp := item.Reasoning.Reasoning
					rp.Dialect = resolveReasoningDialect(recordedDialects, len(rp.Opaque) > 0, rp.Signature != "")
				}
				items = append(items, item)
			}
		case aipapi.EventAssistantImageRef:
			flushReasoning()
			flushTextPart()
			messageParts = append(messageParts, aipapi.ContentPart{Kind: aipapi.ContentPartImageRef, ImageRef: event.AssistantRef, ImageMIME: event.AssistantMIME})
		case aipapi.EventAssistantFileRef:
			flushReasoning()
			flushTextPart()
			messageParts = append(messageParts, aipapi.ContentPart{Kind: aipapi.ContentPartFileRef, FileRef: event.AssistantRef, FileMIME: event.AssistantMIME, FileName: event.AssistantName})
		case aipapi.EventToolCallStarted:
			flushText()
			flushReasoning()
			id := event.ToolCallID
			if id != "" {
				activeToolID = id
				if acc, exists := toolCalls[id]; !exists {
					item := &aipapi.ToolCallItem{CallID: id, Name: event.ToolName}
					applyToolCallEvent(item, event)
					toolCalls[id] = &toolCallAssembly{item: item}
					toolOrder = append(toolOrder, id)
				} else {
					applyToolCallEvent(acc.item, event)
				}
			}
		case aipapi.EventToolCallArgsDelta:
			id := event.ToolCallID
			if id == "" {
				id = activeToolID
			}
			if id != "" {
				acc, exists := toolCalls[id]
				if !exists {
					item := &aipapi.ToolCallItem{CallID: id}
					applyToolCallEvent(item, event)
					acc = &toolCallAssembly{item: item}
					toolCalls[id] = acc
					toolOrder = append(toolOrder, id)
				} else {
					applyToolCallEvent(acc.item, event)
				}
				acc.args.WriteString(event.Delta)
			}
		case aipapi.EventToolCallFinished:
			flushText()
			flushReasoning()
			id := event.ToolCallID
			if id == "" {
				id = activeToolID
			}
			if id != "" {
				if acc, ok := toolCalls[id]; ok {
					applyToolCallEvent(acc.item, event)
					acc.item.Arguments = acc.args.String()
					items = append(items, aipapi.Item{Kind: aipapi.ItemKindToolCall, Status: aipapi.ItemStatusCompleted, ToolCall: acc.item})
					delete(toolCalls, id)
				}
			}
		}
	}
	flushText()
	flushReasoning()
	for _, id := range toolOrder {
		if acc, ok := toolCalls[id]; ok {
			acc.item.Arguments = acc.args.String()
			items = append(items, aipapi.Item{Kind: aipapi.ItemKindToolCall, Status: aipapi.ItemStatusCompleted, ToolCall: acc.item})
		}
	}
	return items
}
