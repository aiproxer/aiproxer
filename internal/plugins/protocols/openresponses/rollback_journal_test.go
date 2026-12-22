package openresponses

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestStateMachine_RollbackJournalRestoresAccumulators(t *testing.T) {
	t.Parallel()
	sm := NewStateMachine(EnvelopeMetadata{}, aipapi.GenerationOptions{})
	snap := sm.takeSnapshot()
	for _, accumulator := range []struct {
		builders map[int]*deltaBuffer
		journal  func(int, *deltaBuffer, bool)
	}{
		{sm.textBuilders, sm.journalTextBuffer},
		{sm.reasoningBuilders, sm.journalReasoningBuffer},
		{sm.signatureBuilders, sm.journalSignatureBuffer},
		{sm.toolArgBuilders, sm.journalToolArgBuffer},
	} {
		existing := &deltaBuffer{data: []byte("original")}
		accumulator.builders[0] = existing
		accumulator.journal(0, existing, true)
		existing.WriteString(" rejected")

		fresh := &deltaBuffer{}
		accumulator.journal(1, fresh, false)
		accumulator.builders[1] = fresh
		fresh.WriteString("rejected")
	}
	sm.textPartIndexes[0] = 2
	sm.journalTextPartIndex(0, 2, true)
	sm.textPartIndexes[0] = 3
	sm.journalTextPartIndex(1, 0, false)
	sm.textPartIndexes[1] = 4

	sm.restoreSnapshot(snap)

	for name, builders := range map[string]map[int]*deltaBuffer{
		"text": sm.textBuilders, "reasoning": sm.reasoningBuilders, "signature": sm.signatureBuilders, "tool arguments": sm.toolArgBuilders,
	} {
		require.Contains(t, builders, 0, name)
		require.Equal(t, "original", builders[0].String(), name)
		require.NotContains(t, builders, 1, name)
	}
	require.Equal(t, map[int]int{0: 2}, sm.textPartIndexes)
}

func TestStateMachine_RollbackJournalIsReused(t *testing.T) {
	t.Parallel()
	sm := NewStateMachine(EnvelopeMetadata{ResponseID: "resp_journal_reuse"}, aipapi.GenerationOptions{})
	for _, ev := range []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventReasoningPart, Reasoning: &aipapi.ReasoningPart{Text: "seed"}},
		{Kind: aipapi.EventReasoningDelta, Delta: "more"},
		{Kind: aipapi.EventReasoningSignatureDelta, Signature: "sig"},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: "committed"},
		{Kind: aipapi.EventToolCallStarted, ToolCallID: "call_journal", ToolName: "fn"},
		{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "call_journal", Delta: `{"x":1}`},
	} {
		_, err := sm.ProcessCanonicalEvent(ev)
		require.NoError(t, err)
	}
	journal := sm.tx
	requireClearedCheckpoints(t, journal.textBuffers)
	requireClearedCheckpoints(t, journal.reasoningBuffers)
	requireClearedCheckpoints(t, journal.signatureBuffers)
	requireClearedCheckpoints(t, journal.toolArgBuffers)
	requireClearedCheckpoints(t, journal.itemCopies)
	requireClearedCheckpoints(t, journal.toolChanges)

	finish := aipapi.Event{Kind: aipapi.EventResponseFinished}
	originalLimit := sm.limits.MaxResourceSizeBytes
	beforeSeq := sm.sequenceNum
	sm.limits.MaxResourceSizeBytes = 1
	events, err := sm.ProcessCanonicalEvent(finish)
	require.ErrorIs(t, err, ErrLimitExceeded)
	require.Empty(t, events)
	require.Same(t, journal, sm.tx)
	requireClearedCheckpoints(t, journal.itemCopies)
	requireClearedCheckpoints(t, journal.toolChanges)
	require.Equal(t, beforeSeq, sm.sequenceNum)
	require.NotEqual(t, StateTerminal, sm.state)
	// Trajectory indexes: 0 = complete reasoning part, 1 = reasoning delta
	// item (a delta after a complete part opens its own item), 2 = message,
	// 3 = tool call.
	require.Equal(t, "committed", sm.textBuilders[2].String())
	require.Equal(t, `{"x":1}`, sm.toolArgBuilders[3].String())
	require.Equal(t, 3, sm.activeToolCalls["call_journal"])

	sm.limits.MaxResourceSizeBytes = originalLimit
	events, err = sm.ProcessCanonicalEvent(finish)
	require.NoError(t, err)
	require.NotEmpty(t, events)
	require.Equal(t, "response.completed", events[len(events)-1].Type)
	require.Equal(t, StateTerminal, sm.state)
	require.Nil(t, sm.tx)
}

// TestStateMachine_SteadyTextDeltaFastPathRollback pins the journal-free
// steady-state text-delta path to snapshot semantics: a rejected delta
// (resource or event-count limit) leaves builder, counters, and sequence
// untouched, and the next accepted delta continues the sequence.
func TestStateMachine_SteadyTextDeltaFastPathRollback(t *testing.T) {
	t.Parallel()
	newSteady := func() *StateMachine {
		sm := NewStateMachine(EnvelopeMetadata{ResponseID: "resp_steady"}, aipapi.GenerationOptions{})
		_, err := sm.ProcessCanonicalEvent(aipapi.Event{Kind: aipapi.EventResponseStarted})
		require.NoError(t, err)
		_, err = sm.ProcessCanonicalEvent(aipapi.Event{Kind: aipapi.EventMessageStarted})
		require.NoError(t, err)
		_, err = sm.ProcessCanonicalEvent(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "committed"})
		require.NoError(t, err)
		return sm
	}

	// Resource-limit rejection.
	sm := newSteady()
	builder := sm.textBuilders[sm.activeItemIdx]
	require.NotNil(t, builder)
	seq, count, bytes := sm.sequenceNum, sm.eventCount, sm.resourceBytes
	origLimit := sm.limits.MaxResourceSizeBytes
	sm.limits.MaxResourceSizeBytes = sm.resourceBytes
	var scratch []StreamEvent
	events, err := sm.ProcessCanonicalEventAppend(scratch, aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "rejected"})
	require.ErrorIs(t, err, ErrLimitExceeded)
	require.Empty(t, events)
	require.Equal(t, "committed", builder.String())
	require.Equal(t, seq, sm.sequenceNum)
	require.Equal(t, count, sm.eventCount)
	require.Equal(t, bytes, sm.resourceBytes)
	require.False(t, sm.txActive)

	sm.limits.MaxResourceSizeBytes = origLimit
	events, err = sm.ProcessCanonicalEventAppend(scratch, aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "rejected"})
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.Equal(t, "response.output_text.delta", events[0].Type)
	require.Equal(t, seq, events[0].SequenceNumber)
	require.Equal(t, "rejected", events[0].Delta)
	require.Equal(t, "committedrejected", builder.String())

	// Event-count rejection.
	sm = newSteady()
	builder = sm.textBuilders[sm.activeItemIdx]
	seq, count, bytes = sm.sequenceNum, sm.eventCount, sm.resourceBytes
	sm.limits.MaxEventCount = sm.eventCount
	events, err = sm.ProcessCanonicalEventAppend(nil, aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "rejected"})
	require.ErrorIs(t, err, ErrLimitExceeded)
	require.Empty(t, events)
	require.Equal(t, "committed", builder.String())
	require.Equal(t, seq, sm.sequenceNum)
	require.Equal(t, count, sm.eventCount)
	require.Equal(t, bytes, sm.resourceBytes)
}

func requireClearedCheckpoints[T any](t *testing.T, checkpoints []T) {
	t.Helper()
	require.Empty(t, checkpoints)
	require.Positive(t, cap(checkpoints))
	for _, checkpoint := range checkpoints[:cap(checkpoints)] {
		require.Zero(t, checkpoint)
	}
}
