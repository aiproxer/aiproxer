package openresponses

import (
	"strconv"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

type StateMachineState string

const (
	StateInit     StateMachineState = "init"
	StateStarted  StateMachineState = "in_progress"
	StateTerminal StateMachineState = "terminal"
)

// StateMachine is the production semantic event normalizer and state machine for OpenResponses.
// It is context-free except explicit owned state and manages sequence numbers, trajectory accumulation,
// lifecycle validation, resource building, and event output.
type StateMachine struct {
	envelope    EnvelopeMetadata
	options     aipapi.GenerationOptions
	state       StateMachineState
	status      string
	sequenceNum int
	// responseCreatedEmitted is deferred until the first output item is
	// announced. The pinned profile requires response.output_item.added to be
	// the first wire event.
	responseCreatedEmitted bool
	eventCount             int // resourceBytes is a conservative incremental upper bound for the serialized
	// response resource. It avoids re-marshaling the full trajectory per delta.
	resourceBytes int
	limits        Limits

	trajectory           []aipapi.Item
	usage                UsageStats
	usageSelected        bool // explicit client-visible usage perspective selected
	streamErr            *aipapi.StreamError
	localTerminalMessage string

	// Track active items/parts for stream emission
	activeItemIdx     int
	activeItem        *aipapi.Item
	activeContentIdx  int
	activeContentPart *aipapi.ContentPart
	// activeReasoningPartComplete marks that the active reasoning item was
	// populated by a complete EventReasoningPart. A progressive reasoning
	// event (delta, signature delta, opaque delta) after a complete part
	// is a distinct segment and must open a new item instead of appending
	// to the completed part; consecutive complete parts already split.
	activeReasoningPartComplete bool
	// activeToolCalls keeps parallel/interleaved tool-call state keyed by the
	// canonical call ID. The trajectory index is stable for the lifetime of a
	// response, so deltas never depend on whichever item is currently active.
	activeToolCalls map[string]int

	// Delta accumulators avoid repeatedly reallocating the complete text or
	// argument string. They are materialized into trajectory items only when a
	// wire resource/item is actually needed.
	textBuilders      map[int]*deltaBuffer
	textPartIndexes   map[int]int
	reasoningBuilders map[int]*deltaBuffer
	signatureBuilders map[int]*deltaBuffer
	toolArgBuilders   map[int]*deltaBuffer

	// tx is reused between events. txActive is set only while
	// ProcessCanonicalEvent is executing; tx records the event's lazy rollback
	// checkpoints so a rejected event restores only what it touched instead of
	// cloning every accumulator on every delta.
	tx       *smSnapshot
	txActive bool
}

type toolCallChange struct {
	id      string
	value   int
	present bool
}

type itemCheckpoint struct {
	index int
	item  aipapi.Item
}

// bufferCheckpoint records one accumulator entry before the current event
// mutates it. present distinguishes "entry existed and must be restored" from
// "entry was created by this event and must be dropped".
type bufferCheckpoint struct {
	index   int
	buffer  *deltaBuffer
	length  int
	present bool
}

// indexCheckpoint records one accumulator index mapping before the current
// event mutates it.
type indexCheckpoint struct {
	index   int
	value   int
	present bool
}

type deltaBuffer struct {
	data []byte
}

func (b *deltaBuffer) WriteString(value string) {
	b.data = append(b.data, value...)
}

func (b *deltaBuffer) Write(value []byte) {
	b.data = append(b.data, value...)
}

func (b *deltaBuffer) String() string {
	return string(b.data)
}

func (b *deltaBuffer) Truncate(length int) {
	if length < 0 {
		length = 0
	}
	if length > len(b.data) {
		length = len(b.data)
	}
	b.data = b.data[:length]
}

// smSnapshot is the per-event rollback journal. It records scalar state that
// ProcessCanonicalEvent always overwrites plus only the lazy and materialized
// mutations the current event actually performs, so a delta that appends to one
// accumulator journals one entry instead of cloning every accumulator. The
// journal is reused between events: a long stream stops allocating here as soon
// as its checkpoint slices reach capacity.
type smSnapshot struct {
	state                       StateMachineState
	status                      string
	sequenceNum                 int
	eventCount                  int
	resourceBytes               int
	trajectoryLen               int
	trajectoryWasNil            bool
	itemCopies                  []itemCheckpoint
	toolChanges                 []toolCallChange
	usage                       UsageStats
	usageSelected               bool
	streamErr                   *aipapi.StreamError
	activeItemIdx               int
	activeContentIdx            int
	activeReasoningPartComplete bool
	responseCreatedEmitted      bool
	textBuffers                 []bufferCheckpoint
	textPartIndexes             []indexCheckpoint
	reasoningBuffers            []bufferCheckpoint
	signatureBuffers            []bufferCheckpoint
	toolArgBuffers              []bufferCheckpoint
}

// reset empties the journal for the next event while keeping slice capacity.
func (snap *smSnapshot) reset() {
	clear(snap.itemCopies)
	clear(snap.toolChanges)
	clear(snap.textBuffers)
	clear(snap.reasoningBuffers)
	clear(snap.signatureBuffers)
	clear(snap.toolArgBuffers)
	snap.streamErr = nil
	snap.itemCopies = snap.itemCopies[:0]
	snap.toolChanges = snap.toolChanges[:0]
	snap.textBuffers = snap.textBuffers[:0]
	snap.textPartIndexes = snap.textPartIndexes[:0]
	snap.reasoningBuffers = snap.reasoningBuffers[:0]
	snap.signatureBuffers = snap.signatureBuffers[:0]
	snap.toolArgBuffers = snap.toolArgBuffers[:0]
}

// takeSnapshot begins the rollback journal for one ProcessCanonicalEvent call.
func (sm *StateMachine) takeSnapshot() *smSnapshot {
	if sm.tx == nil {
		sm.tx = &smSnapshot{}
	}
	snap := sm.tx
	snap.state = sm.state
	snap.status = sm.status
	snap.sequenceNum = sm.sequenceNum
	snap.eventCount = sm.eventCount
	snap.resourceBytes = sm.resourceBytes
	snap.trajectoryLen = len(sm.trajectory)
	snap.trajectoryWasNil = sm.trajectory == nil
	snap.usage = sm.usage
	snap.usageSelected = sm.usageSelected
	// Keep the pre-event error value: it is nil on every streaming hot path, so
	// the copy costs nothing there and still restores a rejected event exactly.
	if sm.streamErr != nil {
		copied := *sm.streamErr
		snap.streamErr = &copied
	}
	snap.activeItemIdx = sm.activeItemIdx
	snap.activeContentIdx = sm.activeContentIdx
	snap.activeReasoningPartComplete = sm.activeReasoningPartComplete
	snap.responseCreatedEmitted = sm.responseCreatedEmitted
	sm.txActive = true
	return snap
}

// Handlers checkpoint each accumulator entry and text-part index at most once
// per event, before mutating it. present=false means the event creates the entry.
func (sm *StateMachine) journalTextBuffer(index int, buffer *deltaBuffer, present bool) {
	sm.journalBuffer(&sm.tx.textBuffers, index, buffer, present)
}

func (sm *StateMachine) journalReasoningBuffer(index int, buffer *deltaBuffer, present bool) {
	sm.journalBuffer(&sm.tx.reasoningBuffers, index, buffer, present)
}

func (sm *StateMachine) journalSignatureBuffer(index int, buffer *deltaBuffer, present bool) {
	sm.journalBuffer(&sm.tx.signatureBuffers, index, buffer, present)
}

func (sm *StateMachine) journalToolArgBuffer(index int, buffer *deltaBuffer, present bool) {
	sm.journalBuffer(&sm.tx.toolArgBuffers, index, buffer, present)
}

func (sm *StateMachine) journalBuffer(checkpoints *[]bufferCheckpoint, index int, buffer *deltaBuffer, present bool) {
	if !sm.txActive {
		return
	}
	checkpoint := bufferCheckpoint{index: index, buffer: buffer, present: present}
	if present && buffer != nil {
		checkpoint.length = len(buffer.data)
	}
	*checkpoints = append(*checkpoints, checkpoint)
}

// journalTextPartIndex records the text-part index mapping before mutation.
func (sm *StateMachine) journalTextPartIndex(index, value int, present bool) {
	if !sm.txActive {
		return
	}
	sm.tx.textPartIndexes = append(sm.tx.textPartIndexes, indexCheckpoint{index: index, value: value, present: present})
}

func (sm *StateMachine) touchItem(index int) {
	if !sm.txActive || index < 0 || index >= len(sm.trajectory) {
		return
	}
	for i := range sm.tx.itemCopies {
		if sm.tx.itemCopies[i].index == index {
			return
		}
	}
	sm.tx.itemCopies = append(sm.tx.itemCopies, itemCheckpoint{index: index, item: cloneItem(sm.trajectory[index])})
}

func (sm *StateMachine) touchToolCall(id string) {
	if !sm.txActive {
		return
	}
	for i := range sm.tx.toolChanges {
		if sm.tx.toolChanges[i].id == id {
			return
		}
	}
	value, present := sm.activeToolCalls[id]
	sm.tx.toolChanges = append(sm.tx.toolChanges, toolCallChange{id: id, value: value, present: present})
}

func (sm *StateMachine) restoreSnapshot(snap *smSnapshot) {
	sm.state = snap.state
	sm.status = snap.status
	sm.sequenceNum = snap.sequenceNum
	sm.eventCount = snap.eventCount
	sm.resourceBytes = snap.resourceBytes
	if snap.trajectoryWasNil {
		sm.trajectory = nil
	} else {
		sm.trajectory = sm.trajectory[:snap.trajectoryLen]
	}
	for _, checkpoint := range snap.itemCopies {
		if checkpoint.index < len(sm.trajectory) {
			sm.trajectory[checkpoint.index] = checkpoint.item
		}
	}
	sm.usage = snap.usage
	sm.usageSelected = snap.usageSelected
	sm.streamErr = snap.streamErr
	for _, change := range snap.toolChanges {
		if change.present {
			sm.activeToolCalls[change.id] = change.value
		} else {
			delete(sm.activeToolCalls, change.id)
		}
	}
	restoreBuffers(sm.textBuilders, snap.textBuffers)
	restoreBuffers(sm.reasoningBuilders, snap.reasoningBuffers)
	restoreBuffers(sm.signatureBuilders, snap.signatureBuffers)
	restoreBuffers(sm.toolArgBuilders, snap.toolArgBuffers)
	for _, checkpoint := range snap.textPartIndexes {
		if checkpoint.present {
			sm.textPartIndexes[checkpoint.index] = checkpoint.value
		} else {
			delete(sm.textPartIndexes, checkpoint.index)
		}
	}
	sm.activeItemIdx = snap.activeItemIdx
	sm.activeContentIdx = snap.activeContentIdx
	sm.activeReasoningPartComplete = snap.activeReasoningPartComplete
	sm.responseCreatedEmitted = snap.responseCreatedEmitted
	sm.rebindActivePointers()
}

// restoreBuffers rolls one accumulator back to its journaled entries: entries
// that existed before the event keep their earlier length, entries the event
// created are removed.
func restoreBuffers(current map[int]*deltaBuffer, checkpoints []bufferCheckpoint) {
	for _, checkpoint := range checkpoints {
		if !checkpoint.present {
			if entry, ok := current[checkpoint.index]; ok && entry == checkpoint.buffer {
				delete(current, checkpoint.index)
			}
			continue
		}
		if checkpoint.buffer != nil {
			checkpoint.buffer.Truncate(checkpoint.length)
		}
		current[checkpoint.index] = checkpoint.buffer
	}
}

func (sm *StateMachine) rebindActivePointers() {
	if sm.activeItemIdx >= 0 && sm.activeItemIdx < len(sm.trajectory) {
		sm.activeItem = &sm.trajectory[sm.activeItemIdx]
		if sm.activeContentIdx >= 0 && sm.activeContentIdx < len(sm.activeItem.Content) {
			sm.activeContentPart = &sm.activeItem.Content[sm.activeContentIdx]
		} else {
			sm.activeContentPart = nil
		}
	} else {
		sm.activeItem = nil
		sm.activeContentPart = nil
	}
}

func (sm *StateMachine) materializeItem(index int) {
	if index < 0 || index >= len(sm.trajectory) {
		return
	}
	sm.touchItem(index)
	item := &sm.trajectory[index]
	if builder := sm.textBuilders[index]; builder != nil {
		partIndex := sm.textPartIndexes[index]
		if partIndex >= 0 && partIndex < len(item.Content) {
			item.Content[partIndex].Text = builder.String()
		}
	}
	if builder := sm.reasoningBuilders[index]; builder != nil && item.Reasoning != nil && item.Reasoning.Reasoning != nil {
		item.Reasoning.Reasoning.Text = builder.String()
	}
	if builder := sm.signatureBuilders[index]; builder != nil && item.Reasoning != nil && item.Reasoning.Reasoning != nil {
		item.Reasoning.Reasoning.Signature = builder.String()
	}
	if builder := sm.toolArgBuilders[index]; builder != nil && item.ToolCall != nil {
		item.ToolCall.Arguments = builder.String()
	}
}

func (sm *StateMachine) materializeAll() {
	for index := range sm.trajectory {
		sm.materializeItem(index)
	}
}

// NewStateMachine constructs a new StateMachine for a given response envelope and generation options.
func NewStateMachine(envelope EnvelopeMetadata, options aipapi.GenerationOptions, configured ...Limits) *StateMachine {
	limits := DefaultLimits()
	if len(configured) > 0 {
		limits = configured[0]
	}
	return &StateMachine{
		envelope:          envelope,
		options:           options,
		limits:            limits,
		state:             StateInit,
		status:            "in_progress",
		sequenceNum:       0,
		activeItemIdx:     -1,
		activeToolCalls:   make(map[string]int),
		textBuilders:      make(map[int]*deltaBuffer),
		textPartIndexes:   make(map[int]int),
		reasoningBuilders: make(map[int]*deltaBuffer),
		signatureBuilders: make(map[int]*deltaBuffer),
		toolArgBuilders:   make(map[int]*deltaBuffer),
	}
}

// Status returns the current status string ("in_progress", "completed", "failed", "incomplete").
func (sm *StateMachine) Status() string {
	return sm.status
}

// State returns the current StateMachineState.
func (sm *StateMachine) State() StateMachineState {
	return sm.state
}

// SequenceNumber returns the current sequence number.
func (sm *StateMachine) SequenceNumber() int {
	return sm.sequenceNum
}

// ItemCount returns the number of accumulated trajectory items
// without materializing delta accumulators. Per-event limit checks
// (drive) use it instead of Trajectory, which copies every builder's
// accumulated bytes on each call.
func (sm *StateMachine) ItemCount() int {
	return len(sm.trajectory)
}

// Trajectory returns a deep copy of accumulated canonical items.
func (sm *StateMachine) Trajectory() []aipapi.Item {
	sm.materializeAll()
	return cloneItems(sm.trajectory)
}

// Usage returns the accumulated wire usage counters for the processed stream.
func (sm *StateMachine) Usage() UsageStats {
	if sm == nil {
		return UsageStats{}
	}
	return sm.usage
}

func (sm *StateMachine) nextSeq() int {
	seq := sm.sequenceNum
	sm.sequenceNum++
	return seq
}

// reserveEncodedDelta bounds untrusted streamed text, reasoning, tool

// arguments, and error messages without rebuilding the accumulated resource.
// The protocol limit is a byte budget for accumulated output payload; fixed JSON
// envelope/item overhead remains bounded independently by item/event limits.
func (sm *StateMachine) reserveEncodedDelta(delta string) error {
	if delta == "" {
		return nil
	}
	// Charge the JSON-encoded length of the delta without building the encoded
	// string: every streamed text, reasoning, and tool-argument delta pays this
	// on the hot path. The accounting matches encoding/json for the ASCII range
	// exactly, and the non-ASCII walk reproduces appendString's escaping for
	// invalid UTF-8, U+2028, and U+2029 while counting the remaining bytes as
	// themselves.
	return sm.reserveBytes(jsonStringEncodedLen(delta))
}

// reserveBytes charges raw payload bytes to the same resource budget.
// Raw carriers (opaque, summary, content, encrypted content) are
// already JSON bytes, so no encoded-length walk applies.
func (sm *StateMachine) reserveBytes(n int) error {
	if n <= 0 {
		return nil
	}
	return sm.setResourceBytes(sm.resourceBytes + n)
}

// jsonStringEncodedLen returns the length of the JSON string encoding of s
// without its two surrounding quotes, matching encoding/json's escaping for
// control bytes, the double quote, the backslash, invalid UTF-8, U+2028, and
// U+2029.
func jsonStringEncodedLen(s string) int {
	size := len(s)
	for i := 0; i < len(s); {
		if b := s[i]; b < utf8.RuneSelf {
			switch {
			case b == '\\' || b == '"':
				size++ // escaped as a two-byte sequence
			case b == '<' || b == '>' || b == '&':
				size += 5 // Marshal escapes these as \u003c, \u003e, \u0026
			case b < 0x20:
				switch b {
				case '\b', '\f', '\n', '\r', '\t':
					size++ // short escape
				default:
					size += 5 // \u00XX
				}
			}
			i++
			continue
		}
		n := min(len(s)-i, utf8.UTFMax)
		c, runeSize := utf8.DecodeRuneInString(s[i : i+n])
		switch {
		case c == utf8.RuneError && runeSize == 1:
			size += 5 // invalid byte becomes \ufffd
		case c == '\u2028' || c == '\u2029':
			size += 3 // three UTF-8 bytes always become a six-byte \uXXXX escape
		}
		i += runeSize
	}
	return size
}

func (sm *StateMachine) reserveItemBytes(item aipapi.Item) error {
	wire, err := EncodeItem(item)
	if err != nil {
		return err
	}
	encoded, err := jsoncodec.Marshal(wire)
	if err != nil {
		return err
	}
	// Charge the initial item representation plus conservative array punctuation.
	return sm.setResourceBytes(sm.resourceBytes + len(encoded) + 2)
}

func (sm *StateMachine) setResourceBytes(actual int) error {
	if sm.limits.MaxResourceSizeBytes > 0 && actual > sm.limits.MaxResourceSizeBytes {
		return &LimitExceededError{
			Param:   "resource_size",
			Limit:   sm.limits.MaxResourceSizeBytes,
			Actual:  actual,
			Message: "accumulated output bytes exceed resource limit",
			Err:     ErrLimitExceeded,
		}
	}
	sm.resourceBytes = actual
	return nil
}

func (sm *StateMachine) validateResourceBudget() error {
	return sm.setResourceBytes(sm.resourceBytes)
}

// startMessageItem opens a new assistant message item with one empty text
// content part and emits the output_item.added/content_part.added events. It
// must be called only after any active item has been closed.
func (sm *StateMachine) appendResponseCreated(events *[]StreamEvent) error {
	if sm.responseCreatedEmitted {
		return nil
	}
	wireRes, resourceData, err := sm.snapshotResource("in_progress")
	if err != nil {
		return err
	}
	sm.resourceBytes = len(resourceData)
	if err := sm.validateResourceBudget(); err != nil {
		return err
	}
	*events = append(*events, StreamEvent{
		Type:           "response.created",
		SequenceNumber: sm.nextSeq(),
		Response:       wireRes,
	})
	sm.responseCreatedEmitted = true
	return nil
}

func (sm *StateMachine) startMessageItem(events *[]StreamEvent) error {
	msgItem := aipapi.Item{
		ID:     "msg_" + strconv.Itoa(len(sm.trajectory)),
		Kind:   aipapi.ItemKindMessage,
		Role:   aipapi.RoleAssistant,
		Status: aipapi.ItemStatusInProgress,
	}
	sm.trajectory = append(sm.trajectory, msgItem)
	if err := ValidateItemCount(len(sm.trajectory), sm.limits); err != nil {
		return err
	}
	sm.activeItemIdx = len(sm.trajectory) - 1
	sm.activeItem = &sm.trajectory[sm.activeItemIdx]
	sm.activeReasoningPartComplete = false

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

	// Start content part
	cPart := aipapi.ContentPart{Kind: aipapi.ContentPartText}
	sm.activeItem.Content = append(sm.activeItem.Content, cPart)
	sm.activeContentIdx = len(sm.activeItem.Content) - 1
	sm.activeContentPart = &sm.activeItem.Content[sm.activeContentIdx]
	if err := sm.reserveItemBytes(*sm.activeItem); err != nil {
		return err
	}

	wPart := encodeContentPart(*sm.activeContentPart, aipapi.RoleAssistant)
	*events = append(*events, StreamEvent{
		Type:           "response.content_part.added",
		SequenceNumber: sm.nextSeq(),
		ItemID:         sm.activeItem.ID,
		OutputIndex:    sm.activeItemIdx, OutputIndexSet: true,
		ContentIndex: sm.activeContentIdx, ContentIndexSet: true,
		Part: &wPart,
	})
	return nil
}

func (sm *StateMachine) closeActiveContentPart(events *[]StreamEvent) error {
	if sm.activeContentPart == nil || sm.activeItem == nil {
		return nil
	}

	sm.materializeItem(sm.activeItemIdx)
	sm.activeItem = &sm.trajectory[sm.activeItemIdx]
	sm.activeContentPart = &sm.activeItem.Content[sm.activeContentIdx]
	wPart := encodeContentPart(*sm.activeContentPart, sm.activeItem.Role)
	if sm.activeContentPart.Kind == aipapi.ContentPartText {
		*events = append(*events, StreamEvent{
			Type:           "response.output_text.done",
			SequenceNumber: sm.nextSeq(),
			ItemID:         sm.activeItem.ID,
			OutputIndex:    sm.activeItemIdx, OutputIndexSet: true,
			ContentIndex: sm.activeContentIdx, ContentIndexSet: true,
			Text: sm.activeContentPart.Text,
		})
	}

	*events = append(*events, StreamEvent{
		Type:           "response.content_part.done",
		SequenceNumber: sm.nextSeq(),
		ItemID:         sm.activeItem.ID,
		OutputIndex:    sm.activeItemIdx, OutputIndexSet: true,
		ContentIndex: sm.activeContentIdx, ContentIndexSet: true,
		Part: &wPart,
	})

	sm.activeContentPart = nil
	sm.activeContentIdx = -1
	return nil
}

func (sm *StateMachine) closeActiveItem(events *[]StreamEvent) error {
	if sm.activeItem == nil {
		return nil
	}
	if sm.activeItem.Kind == aipapi.ItemKindToolCall {
		// Tool calls are explicitly bounded by EventToolCallFinished.
		sm.activeItem = nil
		sm.activeItemIdx = -1
		sm.activeReasoningPartComplete = false
		return nil
	}

	sm.touchItem(sm.activeItemIdx)
	sm.materializeItem(sm.activeItemIdx)
	sm.activeItem = &sm.trajectory[sm.activeItemIdx]
	// Only an open item completes here; a terminal provider status such as
	// incomplete is history and must not be rewritten.
	if sm.activeItem.Status == "" || sm.activeItem.Status == aipapi.ItemStatusInProgress {
		sm.activeItem.Status = aipapi.ItemStatusCompleted
		if sm.activeItem.Reasoning != nil && sm.activeItem.Reasoning.Reasoning != nil {
			rp := sm.activeItem.Reasoning.Reasoning
			if rp.Status == "" || rp.Status == aipapi.ItemStatusInProgress {
				rp.Status = aipapi.ItemStatusCompleted
			}
		}
	}
	if sm.activeItem.Kind == aipapi.ItemKindReasoning && sm.activeItem.Reasoning != nil && sm.activeItem.Reasoning.Reasoning != nil {
		*events = append(*events, StreamEvent{
			Type:           "response.reasoning.done",
			SequenceNumber: sm.nextSeq(),
			ItemID:         sm.activeItem.ID,
			OutputIndex:    sm.activeItemIdx, OutputIndexSet: true,
			ContentIndex: 0, ContentIndexSet: true,
			Text: sm.activeItem.Reasoning.Reasoning.Text,
		})
	}

	wItem, err := EncodeItem(*sm.activeItem)
	if err != nil {
		return err
	}
	*events = append(*events, StreamEvent{
		Type:           "response.output_item.done",
		SequenceNumber: sm.nextSeq(),
		OutputIndex:    sm.activeItemIdx, OutputIndexSet: true,
		Item: &wItem,
	})

	sm.activeItem = nil
	sm.activeItemIdx = -1
	sm.activeReasoningPartComplete = false
	return nil
}

// closeToolCallAt closes one tool call by trajectory index. It always emits
// arguments.done before output_item.done, including when closure is implicit.
func (sm *StateMachine) closeToolCallAt(idx int, events *[]StreamEvent) error {
	if idx < 0 || idx >= len(sm.trajectory) || sm.trajectory[idx].ToolCall == nil {
		return &SequenceError{Code: "tool_finished_without_item", Sequence: sm.sequenceNum, Message: "tool call trajectory entry is unavailable", Err: ErrMismatchedID}
	}
	sm.touchItem(idx)
	sm.materializeItem(idx)
	item := &sm.trajectory[idx]
	item.Status = aipapi.ItemStatusCompleted

	callID := item.ToolCall.CallID
	wItem, err := EncodeItem(*item)
	if err != nil {
		return err
	}
	*events = append(*events,
		StreamEvent{Type: "response.function_call_arguments.done", SequenceNumber: sm.nextSeq(), ItemID: item.ID, OutputIndex: idx, OutputIndexSet: true, CallID: callID, Arguments: string(item.ToolCall.Arguments)},
		StreamEvent{Type: "response.output_item.done", SequenceNumber: sm.nextSeq(), OutputIndex: idx, OutputIndexSet: true, Item: &wItem})
	sm.touchToolCall(callID)
	delete(sm.activeToolCalls, callID)

	if sm.activeItemIdx == idx {
		sm.activeItem = nil
		sm.activeItemIdx = -1
		sm.activeReasoningPartComplete = false
	}
	return nil
}

func (sm *StateMachine) activeToolCallIndexes() []int {
	indexes := make([]int, 0, len(sm.activeToolCalls))
	for _, idx := range sm.activeToolCalls {
		indexes = append(indexes, idx)
	}
	// Trajectory order makes implicit closure deterministic.
	for i := 1; i < len(indexes); i++ {
		for j := i; j > 0 && indexes[j] < indexes[j-1]; j-- {
			indexes[j], indexes[j-1] = indexes[j-1], indexes[j]
		}
	}
	return indexes
}

func (sm *StateMachine) snapshotResource(status string) (*WireResponseResource, []byte, error) {
	sm.materializeAll()
	env := sm.envelope
	env.Status = status
	return buildResponseResource(env, sm.trajectory, sm.usage, sm.options, sm.streamErr, sm.localTerminalMessage)
}

// AccumulateResource returns the accumulated WireResponseResource and JSON bytes.
func (sm *StateMachine) AccumulateResource() (*WireResponseResource, []byte, error) {
	return sm.snapshotResource(sm.status)
}

// ConservativeLegacyNormalize maps a slice of aipapi.Event into a slice of StreamEvents
// using conservative normalization rules (no invented phase, replay, compaction, or extensions).
func ConservativeLegacyNormalize(envelope EnvelopeMetadata, options aipapi.GenerationOptions, events []aipapi.Event) ([]StreamEvent, *WireResponseResource, error) {
	sm := NewStateMachine(envelope, options)
	var streamEvents []StreamEvent

	for _, ev := range events {
		se, err := sm.ProcessCanonicalEvent(ev)
		if err != nil {
			return nil, nil, err
		}
		streamEvents = append(streamEvents, se...)
	}

	res, _, err := sm.AccumulateResource()
	if err != nil {
		return nil, nil, err
	}

	return streamEvents, res, nil
}

//go:fix inline
func intPtr(i int) *int {
	return new(i)
}

func cloneItems(items []aipapi.Item) []aipapi.Item {
	if items == nil {
		return nil
	}
	res := make([]aipapi.Item, len(items))
	for i, item := range items {
		res[i] = cloneItem(item)
	}
	return res
}

func cloneItem(item aipapi.Item) aipapi.Item {
	cp := item
	if item.Content != nil {
		cp.Content = make([]aipapi.ContentPart, len(item.Content))
		copy(cp.Content, item.Content)
	}
	if item.ToolCall != nil {
		tc := *item.ToolCall
		cp.ToolCall = &tc
	}
	if item.ToolResult != nil {
		tr := *item.ToolResult
		if item.ToolResult.Parts != nil {
			tr.Parts = make([]aipapi.ContentPart, len(item.ToolResult.Parts))
			copy(tr.Parts, item.ToolResult.Parts)
		}
		cp.ToolResult = &tr
	}
	if item.Reasoning != nil {
		r := *item.Reasoning
		if item.Reasoning.Reasoning != nil {
			rp := *item.Reasoning.Reasoning
			if item.Reasoning.Reasoning.Opaque != nil {
				rp.Opaque = append([]byte(nil), item.Reasoning.Reasoning.Opaque...)
			}
			if item.Reasoning.Reasoning.Summary != nil {
				rp.Summary = append([]byte(nil), item.Reasoning.Reasoning.Summary...)
			}
			if item.Reasoning.Reasoning.Content != nil {
				rp.Content = append([]byte(nil), item.Reasoning.Reasoning.Content...)
			}
			if item.Reasoning.Reasoning.EncryptedContent != nil {
				rp.EncryptedContent = append([]byte(nil), item.Reasoning.Reasoning.EncryptedContent...)
			}
			r.Reasoning = &rp
		}
		cp.Reasoning = &r
	}
	if item.Compaction != nil {
		c := *item.Compaction
		if item.Compaction.Opaque != nil {
			c.Opaque = make([]byte, len(item.Compaction.Opaque))
			copy(c.Opaque, item.Compaction.Opaque)
		}
		cp.Compaction = &c
	}
	if item.Extension != nil {
		ext := *item.Extension
		if item.Extension.Data != nil {
			ext.Data = make([]byte, len(item.Extension.Data))
			copy(ext.Data, item.Extension.Data)
		}
		cp.Extension = &ext
	}
	if item.Reference != nil {
		ref := *item.Reference
		cp.Reference = &ref
	}
	return cp
}
