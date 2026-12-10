package runtime

import (
	"context"
	"errors"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/feature"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/terminaldecision"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/toolcall"
)

type omitTerminalFixture struct {
	stream  *retryRecvStream
	attempt *attemptSession
}

func newOmitTerminalFixture(t *testing.T, omit bool) *omitTerminalFixture {
	t.Helper()
	executor, _, aLegID := newAuthorityRuntimeTestExecutor(t, nil)
	stream := emptyTurnWiringStream(t, executor, aLegID)
	attempt := stream.attempt.snapshot()
	a, _, ctx := newOmitBindingAssembler(t, omitBindingFin{decide: func(call toolcall.CompletedCall) (toolcall.Result, error) {
		if omit && call.ToolCallID == "call-denied" {
			return toolcall.Result{Action: toolcall.ActionOmit, Decision: omitEvidence()}, nil
		}
		return toolcall.Result{Action: toolcall.ActionPass}, nil
	}})
	ingestOmitEvent(ctx, t, a, aipapi.Event{Kind: aipapi.EventToolCallStarted, ToolCallID: "call-denied", ToolName: "read"})
	ingestOmitEvent(ctx, t, a, aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "call-denied", Delta: `{}`})
	ingestOmitEvent(ctx, t, a, aipapi.Event{Kind: aipapi.EventToolCallFinished, ToolCallID: "call-denied"})
	if omit {
		if _, ok := a.omitted["call-denied"]; !ok {
			t.Fatal("fixture assembler did not record the omission")
		}
	}
	attempt.toolFinal = a
	return &omitTerminalFixture{stream: stream, attempt: attempt}
}

func (f *omitTerminalFixture) release(events ...aipapi.Event) {
	for _, ev := range events {
		f.stream.responsePipeline.rememberClientEvent(ev)
	}
}

func (f *omitTerminalFixture) finalize(ev aipapi.Event, hooks ...finishAuthorityInput) (aipapi.Event, bool, error) {
	return f.stream.terminal.finalizeResponseFinishedAuthority(context.Background(), ev,
		f.stream.facts.terminalFacts(), f.attempt, f.stream.responsePipeline, hooks...)
}

func omitTerminalToolLifecycle(id string) []aipapi.Event {
	return []aipapi.Event{
		{Kind: aipapi.EventToolCallStarted, ToolCallID: id, ToolName: "read"},
		{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: id, Delta: `{"path":"x"}`},
		{Kind: aipapi.EventToolCallFinished, ToolCallID: id},
	}
}

func assertOmitTerminalPolicyDenied(t *testing.T, f *omitTerminalFixture, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("finalize returned nil error, want policy denial for blank omitted turn")
	}
	if !errors.Is(err, aipapi.ErrPolicyDenied) || !aipapi.IsPolicyDenied(err) {
		t.Fatalf("finalize error = %v, want typed policy denial", err)
	}
	pde := aipapi.PolicyDecisionErrorFrom(err)
	if pde == nil {
		t.Fatalf("finalize error = %v, want PolicyDecisionError", err)
	}
	if pde.Stage != feature.StageIDToolEventReaction || pde.ProviderID != "tool-validation" {
		t.Fatalf("policy denial stage/provider = %q/%q, want tool-event-reaction/tool-validation", pde.Stage, pde.ProviderID)
	}
	if pde.ClientMessage != "Tool proposals were withheld by policy." {
		t.Fatalf("policy denial message = %q, want static withheld message", pde.ClientMessage)
	}
	// The blank-omission settlement runs through the surfaced-failure
	// terminal, so accounting is finalized before the policy denial is
	// returned; the finalized accounting claim is the pin.
	if !f.stream.terminal.accountingFinalized() {
		t.Fatal("blank omitted turn did not finalize accounting before the policy denial")
	}
}

func TestOmitTerminal_MixedSurvivingToolAndTextCompletes(t *testing.T) {
	t.Parallel()
	f := newOmitTerminalFixture(t, true)
	events := omitTerminalToolLifecycle("call-kept")
	events = append(events, aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "checking"})
	f.release(events...)
	if _, _, err := f.finalize(aipapi.Event{Kind: aipapi.EventResponseFinished}); err != nil {
		t.Fatalf("mixed surviving tool+text finish: %v", err)
	}
}

func TestOmitTerminal_AllOmittedWithMeaningfulTextCompletes(t *testing.T) {
	t.Parallel()
	f := newOmitTerminalFixture(t, true)
	f.release(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "  here is the answer  "})
	if _, _, err := f.finalize(aipapi.Event{Kind: aipapi.EventResponseFinished, FinishReason: "tool_calls"}); err != nil {
		t.Fatalf("text-only finish after omission: %v", err)
	}
}

func TestOmitTerminal_TextOnlyHeldFinishIsNormalized(t *testing.T) {
	t.Parallel()
	f := newOmitTerminalFixture(t, true)
	heldFinish := aipapi.Event{Kind: aipapi.EventResponseFinished, FinishReason: "tool_calls"}
	held := &pendingCompletion{
		origin: f.attempt,
		events: []aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: "held answer"}},
		finish: heldFinish,
	}
	f.stream.responsePipeline.setPendingPrepared(held)
	hooks := finishAuthorityInput{expectedPrepared: held, expectedOrigin: f.attempt}
	if _, _, err := f.finalize(heldFinish, hooks); err != nil {
		t.Fatalf("held text-only finish after omission: %v", err)
	}
	if held.finish.FinishReason != "" {
		t.Fatalf("held stale tool-only finish reason = %q, want normalized empty", held.finish.FinishReason)
	}
}

func TestOmitTerminal_AllOmittedWhitespaceOnlyIsPolicyDenied(t *testing.T) {
	t.Parallel()
	f := newOmitTerminalFixture(t, true)
	f.release(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: " \n\t "})
	_, _, err := f.finalize(aipapi.Event{Kind: aipapi.EventResponseFinished})
	assertOmitTerminalPolicyDenied(t, f, err)
}

func TestOmitTerminal_AllOmittedReasoningOnlyIsPolicyDenied(t *testing.T) {
	t.Parallel()
	f := newOmitTerminalFixture(t, true)
	f.release(aipapi.Event{Kind: aipapi.EventReasoningDelta, Delta: "thinking out loud"})
	_, _, err := f.finalize(aipapi.Event{Kind: aipapi.EventResponseFinished})
	assertOmitTerminalPolicyDenied(t, f, err)
}

// Non-text client-visible survivors (image/file refs, response-direction
// extension items) are meaningful output for the blank-vs-text-only
// classification, exactly as aipapi.OutputCommitted defines visibility.
// Reasoning deliberately does not count (see
// TestOmitTerminal_AllOmittedReasoningOnlyIsPolicyDenied).
func TestOmitTerminal_AllOmittedNonTextVisibleSurvivorCompletes(t *testing.T) {
	survivors := map[string]aipapi.Event{
		"image ref":       {Kind: aipapi.EventAssistantImageRef, AssistantRef: "data:image/png;base64,AA", AssistantMIME: "image/png"},
		"file ref":        {Kind: aipapi.EventAssistantFileRef, AssistantRef: "file-123", AssistantMIME: "application/pdf"},
		"extension item":  {Kind: aipapi.EventItem, Item: &aipapi.Item{Kind: aipapi.ItemKindExtension, Extension: &aipapi.OpaqueExtension{Namespace: "vendor", Type: "custom.part", Direction: "response", Data: []byte(`{}`)}}},
		"decision result": {Kind: aipapi.EventDecisionResult},
	}
	for name, survivor := range survivors {
		t.Run(name, func(t *testing.T) {
			f := newOmitTerminalFixture(t, true)
			f.release(survivor)
			if _, _, err := f.finalize(aipapi.Event{Kind: aipapi.EventResponseFinished, FinishReason: "tool_calls"}); err != nil {
				t.Fatalf("non-text visible survivor after omission: %v", err)
			}
		})
	}
}

// A response extension item with no data is not client-visible content
// (aipapi.OutputCommitted requires nonempty Data), so it cannot rescue a
// blank omitted turn.
func TestOmitTerminal_AllOmittedEmptyExtensionItemIsBlank(t *testing.T) {
	t.Parallel()
	f := newOmitTerminalFixture(t, true)
	f.release(aipapi.Event{Kind: aipapi.EventItem, Item: &aipapi.Item{Kind: aipapi.ItemKindExtension, Extension: &aipapi.OpaqueExtension{Namespace: "vendor", Type: "custom.part", Direction: "response"}}})
	_, _, err := f.finalize(aipapi.Event{Kind: aipapi.EventResponseFinished, FinishReason: "tool_calls"})
	assertOmitTerminalPolicyDenied(t, f, err)
}

// An omitted call still counts as produced visible output: prepareRecvEvent
// records produced-output facts before the assembler swallows the lifecycle.
// The empty-visible-turn correction therefore never retries a blank omitted
// turn (and a tool_calls finish would not be clean either).
func TestOmitTerminal_OmittedCallCountsAsProducedVisibleOutput(t *testing.T) {
	t.Parallel()
	f := newOmitTerminalFixture(t, true)
	for _, ev := range omitTerminalToolLifecycle("call-denied") {
		f.attempt.observeProducedOutput(ev)
	}
	if !producedVisibleOutput(f.attempt) {
		t.Fatal("omitted lifecycle did not count as produced visible output")
	}
	for _, finish := range map[string]aipapi.Event{
		"empty reason": {Kind: aipapi.EventResponseFinished},
		"tool_calls":   {Kind: aipapi.EventResponseFinished, FinishReason: "tool_calls"},
		"completed":    {Kind: aipapi.EventResponseFinished, ResponseStatus: "completed"},
	} {
		if emptyVisibleTurn(f.attempt, finish) {
			t.Fatalf("finish %v classified empty-visible after omission", finish)
		}
	}
}

func TestOmitTerminal_IncompleteLifecycleDoesNotCountAsTool(t *testing.T) {
	t.Parallel()
	f := newOmitTerminalFixture(t, true)
	f.release(omitTerminalToolLifecycle("call-kept")[:2]...)
	_, _, err := f.finalize(aipapi.Event{Kind: aipapi.EventResponseFinished})
	assertOmitTerminalPolicyDenied(t, f, err)
}

func TestOmitTerminal_PaddedOmittedIdentityCannotCountAsASurvivor(t *testing.T) {
	f := newOmitTerminalFixture(t, true)
	f.release(omitTerminalToolLifecycle(" call-denied ")...)
	_, _, err := f.finalize(aipapi.Event{Kind: aipapi.EventResponseFinished})
	assertOmitTerminalPolicyDenied(t, f, err)
}

func TestOmitTerminal_BlankWithoutOmissionUnchanged(t *testing.T) {
	t.Parallel()
	f := newOmitTerminalFixture(t, false)
	if _, _, err := f.finalize(aipapi.Event{Kind: aipapi.EventResponseFinished}); err != nil {
		t.Fatalf("blank finish without omission changed: %v", err)
	}
}

func TestOmitTerminal_GenuineIncompleteAndRefusalPreserved(t *testing.T) {
	t.Parallel()
	for name, finish := range map[string]aipapi.Event{
		"incomplete-length":     {Kind: aipapi.EventResponseFinished, ResponseStatus: "incomplete", FinishReason: "length"},
		"incomplete-max-tokens": {Kind: aipapi.EventResponseFinished, ResponseStatus: "incomplete", FinishReason: "max_tokens"},
		"refusal":               {Kind: aipapi.EventResponseFinished, FinishReason: "content_filter"},
		"completed-refusal":     {Kind: aipapi.EventResponseFinished, ResponseStatus: "completed", FinishReason: "content_filter"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newOmitTerminalFixture(t, true)
			_, _, err := f.finalize(finish)
			if errors.Is(err, aipapi.ErrPolicyDenied) {
				t.Fatalf("genuine %s finish rewritten to policy denial: %v", name, err)
			}
			if err != nil {
				t.Fatalf("genuine %s finish changed: %v", name, err)
			}
		})
	}
}

func TestOmitTerminal_SurfaceFailureBlankOmitStillPolicyDenied(t *testing.T) {
	t.Parallel()
	f := newOmitTerminalFixture(t, true)
	calls := 0
	provider := terminalDecisionProviderFunc{id: "omit-surface-probe", fn: func(context.Context, terminaldecision.Input) (terminaldecision.Decision, error) {
		calls++
		return terminaldecision.Decision{Kind: terminaldecision.DecisionSurfaceFailure, ReasonCode: "provider_failure"}, nil
	}}
	f.stream.terminal.terminalDecisionProvider = provider
	f.stream.terminal.terminalDecisionProviderID = provider.ID()
	f.stream.terminal.terminalDecisionProviderHasID = true
	_, _, err := f.finalize(aipapi.Event{Kind: aipapi.EventResponseFinished})
	if calls != 1 {
		t.Fatalf("terminal decision provider calls=%d, want 1", calls)
	}
	// A blank turn left by omission must never complete as an empty success,
	// even when a terminal-decision provider already chose surface failure:
	// the turn settles through the failure terminal and the policy denial
	// is returned after the winner effects.
	assertOmitTerminalPolicyDenied(t, f, err)
}

func TestOmitTerminal_HeldToolCountsAsProspectiveSurvival(t *testing.T) {
	t.Parallel()
	f := newOmitTerminalFixture(t, true)
	finish := aipapi.Event{Kind: aipapi.EventResponseFinished}
	held := &pendingCompletion{
		origin: f.attempt,
		events: omitTerminalToolLifecycle("call-held"),
		finish: finish,
	}
	f.stream.responsePipeline.setPendingPrepared(held)
	hooks := finishAuthorityInput{expectedPrepared: held, expectedOrigin: f.attempt}
	if _, _, err := f.finalize(finish, hooks); err != nil {
		t.Fatalf("held surviving tool finish: %v", err)
	}
}

func TestOmitTerminal_GateReplacedHeldCandidateIsEvaluated(t *testing.T) {
	t.Parallel()
	f := newOmitTerminalFixture(t, true)
	f.release(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "   "})
	finish := aipapi.Event{Kind: aipapi.EventResponseFinished}
	held := &pendingCompletion{
		origin: f.attempt,
		events: []aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: "  "}},
		finish: finish,
	}
	f.stream.responsePipeline.setPendingPrepared(held)
	hooks := finishAuthorityInput{expectedPrepared: held, expectedOrigin: f.attempt}
	_, _, err := f.finalize(finish, hooks)
	assertOmitTerminalPolicyDenied(t, f, err)
	if got := f.stream.responsePipeline.pendingPreparedSnapshot(); got != nil {
		t.Fatal("policy denial did not discard the pending candidate")
	}
}

func TestOmitTerminal_ContinueDoesNotRetryBlankOmittedTurn(t *testing.T) {
	t.Parallel()
	f := newOmitTerminalFixture(t, true)
	providerCalls := 0
	provider := terminalDecisionProviderFunc{id: "omit-continue-probe", fn: func(context.Context, terminaldecision.Input) (terminaldecision.Decision, error) {
		providerCalls++
		intent := continuationIntent()
		return terminaldecision.Decision{Kind: terminaldecision.DecisionContinue, ReasonCode: "continue", Continue: &intent}, nil
	}}
	f.stream.terminal.terminalDecisionProvider = provider
	f.stream.terminal.terminalDecisionProviderID = provider.ID()
	f.stream.terminal.terminalDecisionProviderHasID = true
	finish := aipapi.Event{Kind: aipapi.EventResponseFinished}
	held := &pendingCompletion{
		origin: f.attempt,
		events: []aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: "  "}},
		finish: finish,
	}
	f.stream.responsePipeline.setPendingPrepared(held)
	continuationCalls := 0
	hooks := finishAuthorityInput{
		expectedPrepared: held,
		expectedOrigin:   f.attempt,
		continuation: func(context.Context, terminaldecision.ContinuationIntent) (bool, error) {
			continuationCalls++
			return false, nil
		},
	}
	_, _, err := f.finalize(finish, hooks)
	if providerCalls == 0 {
		t.Fatal("terminal decision provider was not evaluated")
	}
	assertOmitTerminalPolicyDenied(t, f, err)
	if continuationCalls != 0 {
		t.Fatalf("continuation ran %d times for a deliberately blank omitted turn, want 0", continuationCalls)
	}
	if got := f.stream.responsePipeline.pendingPreparedSnapshot(); got != nil {
		t.Fatal("policy denial did not discard the pending candidate")
	}
}

func TestOmitTerminal_ContinueWithSurvivingTextUnchanged(t *testing.T) {
	t.Parallel()
	f := newOmitTerminalFixture(t, true)
	f.release(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "partial answer"})
	provider := terminalDecisionProviderFunc{id: "omit-continue-text-probe", fn: func(context.Context, terminaldecision.Input) (terminaldecision.Decision, error) {
		intent := continuationIntent()
		return terminaldecision.Decision{Kind: terminaldecision.DecisionContinue, ReasonCode: "continue", Continue: &intent}, nil
	}}
	f.stream.terminal.terminalDecisionProvider = provider
	f.stream.terminal.terminalDecisionProviderID = provider.ID()
	f.stream.terminal.terminalDecisionProviderHasID = true
	continuationCalls := 0
	hooks := finishAuthorityInput{
		continuation: func(context.Context, terminaldecision.ContinuationIntent) (bool, error) {
			continuationCalls++
			return false, nil
		},
	}
	_, _, err := f.finalize(aipapi.Event{Kind: aipapi.EventResponseFinished}, hooks)
	if errors.Is(err, aipapi.ErrPolicyDenied) {
		t.Fatalf("surviving-text continuation rewritten to policy denial: %v", err)
	}
	if continuationCalls != 1 {
		t.Fatalf("continuation calls = %d, want existing behavior preserved (1)", continuationCalls)
	}
}
