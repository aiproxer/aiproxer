package openresponses

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func newSignatureStateMachine() *StateMachine {
	return NewStateMachine(EnvelopeMetadata{
		ResponseID: "resp_sig",
		CreatedAt:  time.Unix(1715620000, 0),
		Model:      "muse-ember-1.1",
	}, aipapi.GenerationOptions{})
}

func feedEvents(t *testing.T, sm *StateMachine, events []aipapi.Event) {
	t.Helper()
	for _, ev := range events {
		if _, err := sm.ProcessCanonicalEvent(ev); err != nil {
			t.Fatalf("%s: %v", ev.Kind, err)
		}
	}
}

func trajectoryReasoning(t *testing.T, sm *StateMachine) *aipapi.ReasoningPart {
	t.Helper()
	for _, item := range sm.Trajectory() {
		if item.Kind == aipapi.ItemKindReasoning && item.Reasoning != nil && item.Reasoning.Reasoning != nil {
			return item.Reasoning.Reasoning
		}
	}
	t.Fatal("no reasoning item in trajectory")
	return nil
}

// Claim: consecutive reasoning signature deltas accumulate into the
// active reasoning item's Signature (materialized in the trajectory),
// alongside the accumulated reasoning text.
// Source: anthropicmessages backend emits one EventReasoningSignatureDelta
// per upstream signature_delta; the OpenResponses frontend must present
// the joined signature on the reasoning item.
// Mutant: accumulate into a side buffer that is never materialized into
// the trajectory item -> Signature stays empty -> FAIL.
func TestStateMachine_ReasoningSignatureDeltasAccumulate(t *testing.T) {
	t.Parallel()
	sm := newSignatureStateMachine()
	feedEvents(t, sm, []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventReasoningDelta, Delta: "plan"},
		{Kind: aipapi.EventReasoningSignatureDelta, Signature: "sig-1"},
		{Kind: aipapi.EventReasoningSignatureDelta, Signature: "sig-2"},
		{Kind: aipapi.EventTextDelta, Delta: "ans"},
		{Kind: aipapi.EventResponseFinished},
	})
	part := trajectoryReasoning(t, sm)
	if part.Text != "plan" {
		t.Fatalf("reasoning text %q, want %q", part.Text, "plan")
	}
	if part.Signature != "sig-1sig-2" {
		t.Fatalf("reasoning signature %q, want %q", part.Signature, "sig-1sig-2")
	}
}

// Claim: signature delta bytes are charged to the state machine resource
// budget as they arrive (like reasoning text deltas via
// reserveEncodedDelta), and the delta that crosses the budget is
// rejected before any buffer mutation: the accumulated signature keeps
// exactly the accepted prefix. The resource limit here is set below the
// canonical signature cap so this test isolates resource charging.
// Source: DefaultLimits.MaxResourceSizeBytes bounds accumulated output
// payload; a signature stream must not retain unbounded bytes until the
// next resource snapshot.
// Mutant: drop the reserve call -> chunks accumulate until the canonical
// 8 MiB signature cap rejects the ninth, so accepted=8 not 2 -> FAIL.
// The rollback journal itself is pinned directly by
// TestStateMachine_RollbackJournalRestoresAccumulators: reserve runs
// before the buffer write, so a dropped reserve cannot be caught here
// by journal assertions.
func TestStateMachine_ReasoningSignatureDeltaOverBudgetRollsBack(t *testing.T) {
	t.Parallel()
	sm := newSignatureStateMachine()
	feedEvents(t, sm, []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventReasoningDelta, Delta: "plan"},
	})
	sm.limits.MaxResourceSizeBytes = sm.resourceBytes + (2 << 20)
	chunk := strings.Repeat("s", 1<<20)
	accepted := 0
	var budgetErr error
	for range 20 {
		if _, err := sm.ProcessCanonicalEvent(aipapi.Event{Kind: aipapi.EventReasoningSignatureDelta, Signature: chunk}); err != nil {
			budgetErr = err
			break
		}
		accepted++
	}
	if !errors.Is(budgetErr, ErrLimitExceeded) {
		t.Fatalf("expected resource limit error, got %v (accepted=%d)", budgetErr, accepted)
	}
	if accepted != 2 {
		t.Fatalf("accepted %d MiB chunks, want exactly 2 before the resource limit", accepted)
	}
	part := trajectoryReasoning(t, sm)
	if want := strings.Repeat("s", 2<<20); part.Signature != want {
		t.Fatalf("after rejection signature length %d, want accepted prefix %d", len(part.Signature), len(want))
	}
}

// Claim: accumulated signature deltas may not exceed the canonical
// per-part signature bound (8 MiB literal): two 4 MiB deltas are
// accepted, the next byte is rejected with ErrLimitExceeded, no events
// are emitted for it, and the accepted prefix is preserved. Without a
// cumulative check both chunks plus the extra byte fit the 16 MiB
// resource budget and materialize into a ReasoningPart that
// aipapi validation rejects.
// Source: pkg/aipapi validateReasoningPart caps ReasoningPart.Signature
// at MaxReasoningSignatureBytes; Anthropic FE accumulation enforces the
// same cumulative bound. The materialized trajectory part must satisfy
// the same contract.
// Mutant: remove the cumulative signature check -> the extra byte is
// accepted -> FAIL.
func TestStateMachine_ReasoningSignatureAccumulationBoundedByCanonicalLimit(t *testing.T) {
	t.Parallel()
	sm := newSignatureStateMachine()
	feedEvents(t, sm, []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventReasoningDelta, Delta: "plan"},
		{Kind: aipapi.EventReasoningSignatureDelta, Signature: strings.Repeat("s", 4<<20)},
		{Kind: aipapi.EventReasoningSignatureDelta, Signature: strings.Repeat("s", 4<<20)},
	})
	events, err := sm.ProcessCanonicalEvent(aipapi.Event{Kind: aipapi.EventReasoningSignatureDelta, Signature: "s"})
	if !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("one byte past the 8 MiB accumulated signature bound: got %v, want ErrLimitExceeded", err)
	}
	if len(events) != 0 {
		t.Fatalf("rejected delta emitted %d events, want 0", len(events))
	}
	part := trajectoryReasoning(t, sm)
	if len(part.Signature) != 8<<20 {
		t.Fatalf("accumulated signature length %d, want accepted prefix %d", len(part.Signature), 8<<20)
	}
}

// Claim: a complete reasoning part's payload bytes are charged to the
// resource budget before mutation/emission, like progressive deltas.
// A part whose text+signature alone exceed the configured resource
// budget is rejected with ErrLimitExceeded, emits no events, and
// leaves no trajectory item (transaction rollback).
// Source: Limits.MaxResourceSizeBytes bounds accumulated output
// payload; reserveItemBytes at item open charges only the empty
// skeleton, so an uncharged complete part could retain unbounded
// (per-field-capped but multi-carrier) bytes outside the budget.
// Mutant: remove the complete-part payload reserve -> the oversize
// part is accepted and emitted -> FAIL.
func TestStateMachine_ReasoningPartPayloadChargedToResourceBudget(t *testing.T) {
	t.Parallel()
	limits := DefaultLimits()
	limits.MaxResourceSizeBytes = 64 << 10
	sm := NewStateMachine(EnvelopeMetadata{ResponseID: "resp_sig_part"}, aipapi.GenerationOptions{}, limits)
	feedEvents(t, sm, []aipapi.Event{{Kind: aipapi.EventResponseStarted}})
	events, err := sm.ProcessCanonicalEvent(aipapi.Event{
		Kind: aipapi.EventReasoningPart,
		Reasoning: &aipapi.ReasoningPart{
			Dialect:   aipapi.ReasoningDialectOpenResponsesItemV1,
			Text:      strings.Repeat("t", 128<<10),
			Signature: strings.Repeat("s", 128<<10),
		},
	})
	if !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("complete part over resource budget: got %v, want ErrLimitExceeded", err)
	}
	if len(events) != 0 {
		t.Fatalf("rejected complete part emitted %d events, want 0", len(events))
	}
	if got := len(sm.Trajectory()); got != 0 {
		t.Fatalf("rejected complete part left %d trajectory items, want 0", got)
	}
}

// Claim: opaque reasoning delta bytes are charged to the resource
// budget as they arrive, like text and signature deltas; the delta
// crossing the budget is rejected before retention and the accepted
// prefix is preserved.
// Source: Limits.MaxResourceSizeBytes bounds accumulated output
// payload; the opaque carrier is retained in the trajectory part
// exactly like signature bytes were before they were charged.
// Mutant: drop the opaque reserve -> all chunks are retained -> FAIL.
func TestStateMachine_ReasoningOpaqueDeltaChargedToResourceBudget(t *testing.T) {
	t.Parallel()
	sm := newSignatureStateMachine()
	feedEvents(t, sm, []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventReasoningDelta, Delta: "plan"},
	})
	sm.limits.MaxResourceSizeBytes = sm.resourceBytes + (2 << 20)
	chunk := []byte(strings.Repeat("o", 1<<20))
	accepted := 0
	var budgetErr error
	for range 20 {
		if _, err := sm.ProcessCanonicalEvent(aipapi.Event{Kind: aipapi.EventReasoningOpaqueDelta, Opaque: chunk}); err != nil {
			budgetErr = err
			break
		}
		accepted++
	}
	if !errors.Is(budgetErr, ErrLimitExceeded) {
		t.Fatalf("expected resource limit error, got %v (accepted=%d)", budgetErr, accepted)
	}
	if accepted != 2 {
		t.Fatalf("accepted %d MiB opaque chunks, want exactly 2 before the resource limit", accepted)
	}
	part := trajectoryReasoning(t, sm)
	if len(part.Opaque) != 2<<20 {
		t.Fatalf("retained opaque length %d, want accepted prefix %d", len(part.Opaque), 2<<20)
	}
}

// Claim: ItemCount reports the trajectory length without
// materializing delta accumulators into trajectory items.
// Source: the frontend drive loop checks the item limit after every
// event; Trajectory() copies every builder's accumulated bytes per
// call, so the per-event check must use the count only.
// Mutant: implement ItemCount via Trajectory -> the trajectory
// item's Signature is materialized (non-empty) here -> FAIL.
func TestStateMachine_ItemCountDoesNotMaterializeSignature(t *testing.T) {
	t.Parallel()
	sm := newSignatureStateMachine()
	feedEvents(t, sm, []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventReasoningDelta, Delta: "plan"},
		{Kind: aipapi.EventReasoningSignatureDelta, Signature: strings.Repeat("s", 1<<20)},
	})
	if got := sm.ItemCount(); got != 1 {
		t.Fatalf("ItemCount = %d, want 1", got)
	}
	if sig := sm.trajectory[0].Reasoning.Reasoning.Signature; sig != "" {
		t.Fatalf("ItemCount materialized signature of length %d, want untouched accumulator", len(sig))
	}
	if part := trajectoryReasoning(t, sm); len(part.Signature) != 1<<20 {
		t.Fatalf("Trajectory signature length %d, want %d", len(part.Signature), 1<<20)
	}
}

// Claim: reasoning text/signature deltas accumulate only in their
// journaled builders and do not clone the trajectory item into the
// per-event rollback journal (itemCopies); an opaque delta mutates
// the retained part in place, so it must journal the item copy and
// restoreSnapshot must revert the appended opaque bytes.
// Source: handleReasoning text/signature cases journal only their
// deltaBuffer (like handleTextDelta); the opaque case appends to
// part.Opaque directly.
// Mutant: touchItem unconditionally at handleReasoning entry ->
// text/signature direct calls journal an item copy -> FAIL.
func TestStateMachine_ReasoningDeltasItemJournaling(t *testing.T) {
	t.Parallel()
	sm := newSignatureStateMachine()
	feedEvents(t, sm, []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventReasoningDelta, Delta: "plan"},
	})
	direct := func(ev aipapi.Event) *smSnapshot {
		snap := sm.takeSnapshot()
		var events []StreamEvent
		if err := sm.handleReasoning(ev, &events); err != nil {
			t.Fatalf("%s: %v", ev.Kind, err)
		}
		return snap
	}
	reset := func(snap *smSnapshot) {
		snap.reset()
		sm.txActive = false
	}
	snap := direct(aipapi.Event{Kind: aipapi.EventReasoningDelta, Delta: "more"})
	if len(snap.itemCopies) != 0 {
		t.Fatalf("reasoning text delta journaled %d item copies, want 0 (builder journal only)", len(snap.itemCopies))
	}
	reset(snap)
	snap = direct(aipapi.Event{Kind: aipapi.EventReasoningSignatureDelta, Signature: "sig"})
	if len(snap.itemCopies) != 0 {
		t.Fatalf("reasoning signature delta journaled %d item copies, want 0 (builder journal only)", len(snap.itemCopies))
	}
	reset(snap)
	snap = direct(aipapi.Event{Kind: aipapi.EventReasoningOpaqueDelta, Opaque: []byte("opaque")})
	if len(snap.itemCopies) != 1 {
		t.Fatalf("opaque delta journaled %d item copies, want 1 (in-place part mutation)", len(snap.itemCopies))
	}
	sm.restoreSnapshot(snap)
	if got := sm.trajectory[sm.activeItemIdx].Reasoning.Reasoning.Opaque; len(got) != 0 {
		t.Fatalf("restoreSnapshot after opaque delta kept %d opaque bytes, want 0", len(got))
	}
}
