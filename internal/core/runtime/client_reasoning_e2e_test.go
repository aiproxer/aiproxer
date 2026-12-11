package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// Claim: the same Codex-style history through two candidates is downgraded
// per attempt: the lossless candidate receives the exact reasoning item with
// no skip recorded, and the non-replaying candidate receives the stripped
// clone (five messages, tool-output order preserved) with exactly one
// backend-labelled skip; under reject the non-replaying candidate still fails
// with the 400-class missing-reasoning_replay reject and opens no further
// attempt.
// Source: .kiro/specs/archive/client-reasoning-unrepresentable-policy/
// requirements.md 1.1, 1.2, 1.5, 2.1, 4.1, 4.2.

func clientReasoningHistoryCall(selector string) *aipapi.Call {
	toolCall := func(id string) aipapi.Item {
		return aipapi.Item{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: id, Name: "w"}}
	}
	return &aipapi.Call{
		Route: aipapi.RouteIntent{Selector: selector},
		Invocation: aipapi.Invocation{
			Operation:    aipapi.OperationOpenAIChatCompletions,
			DeliveryMode: aipapi.DeliveryModeNonStreaming,
		},
		Items: []aipapi.Item{
			textMessageItem(aipapi.RoleUser, "start"),
			toolCall("cA"),
			{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, Text: "client-thought", Opaque: json.RawMessage(`{"id":"rs_1"}`)}}}},
			toolCall("cB"),
			{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "cA", Output: `"ok-a"`, RawOutput: true}},
			{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "cB", Output: `"ok-b"`, RawOutput: true}},
		},
		Tools: []aipapi.ToolDef{{Name: "w", Parameters: []byte(`{}`)}},
	}
}

type capturedBackend struct {
	calls atomic.Int64
	got   aipapi.Call
}

func (c *capturedBackend) open(_ context.Context, call aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
	c.calls.Add(1)
	c.got = call
	return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventResponseFinished}}), nil
}

func clientReasoningExecutor(t *testing.T, lossless, profile *capturedBackend) *Executor {
	t.Helper()
	st, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	transport := aipapi.NewBackendTransportCaps(aipapi.OperationTransportSupport{
		Operation: aipapi.OperationOpenAIChatCompletions,
		Modes:     []aipapi.TransportMode{aipapi.TransportModeStreaming, aipapi.TransportModeNonStreaming},
	})
	ex := TestExecutor()
	ex.Store = st
	ex.Bus = hooks.New(hooks.Config{})
	ex.Backends = map[string]execbackend.Backend{
		"lossless": {
			Caps:          aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityTools, aipapi.CapabilityReasoningReplay, aipapi.CapabilityOrderedItems),
			ReplaySupport: aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenAIResponsesItemV1}},
			DialectSupport: aipapi.DialectSupport{
				ReasoningDialects: []aipapi.DialectRequirement{{Kind: "reasoning", Dialect: string(aipapi.ReasoningDialectOpenAIResponsesItemV1)}},
			},
			TransportCaps: transport,
			Open:          lossless.open,
		},
		"profile": {
			Caps:          aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityTools, aipapi.CapabilityOrderedItems),
			TransportCaps: transport,
			Open:          profile.open,
		},
	}
	ex.Rand = routing.NewSeededRng(1)
	return ex
}

func TestExecute_ClientReasoningStripsOnlyNonReplayingCandidate(t *testing.T) {
	t.Parallel()
	var lossless, profile capturedBackend
	ex := clientReasoningExecutor(t, &lossless, &profile)
	sink := &skipRecordingSink{}
	ex.Metrics = sink

	stream, err := ex.Execute(context.Background(), clientReasoningHistoryCall("lossless:m"))
	if err != nil {
		t.Fatalf("lossless execute: %v", err)
	}
	// Opens (asserted below) are the proof; fixed-stream collection quirks
	// are irrelevant here.
	_, _ = aipapi.Collect(context.Background(), stream)
	if lossless.calls.Load() != 1 {
		t.Fatalf("lossless backend must open once, got %d", lossless.calls.Load())
	}
	foundExact := false
	for _, item := range lossless.got.Items {
		for _, part := range item.Content {
			if part.Kind == aipapi.ContentPartReasoning && part.Reasoning != nil &&
				part.Reasoning.Dialect == aipapi.ReasoningDialectOpenAIResponsesItemV1 &&
				part.Reasoning.Text == "client-thought" && string(part.Reasoning.Opaque) == `{"id":"rs_1"}` {
				foundExact = true
			}
		}
	}
	if !foundExact {
		t.Fatalf("lossless candidate must receive the exact reasoning item: %+v", lossless.got.Items)
	}
	if sink.skips.Load() != 0 {
		t.Fatal("lossless candidate must record no skip")
	}

	stream, err = ex.Execute(context.Background(), clientReasoningHistoryCall("profile:m"))
	if err != nil {
		t.Fatalf("profile execute: %v", err)
	}
	_, _ = aipapi.Collect(context.Background(), stream)
	if profile.calls.Load() != 1 {
		t.Fatalf("profile backend must open once, got %d", profile.calls.Load())
	}
	if len(profile.got.Items) != 5 {
		t.Fatalf("profile candidate must receive the stripped clone (5 items), got %d", len(profile.got.Items))
	}
	var gotCalls []string
	for _, item := range profile.got.Items {
		if item.Kind == aipapi.ItemKindReasoning {
			t.Fatalf("profile candidate must not receive reasoning: %+v", item)
		}
		for _, part := range item.Content {
			if part.Kind == aipapi.ContentPartReasoning {
				t.Fatalf("profile candidate must not receive reasoning: %+v", part)
			}
		}
		if item.Kind == aipapi.ItemKindToolCall && item.ToolCall != nil {
			gotCalls = append(gotCalls, item.ToolCall.CallID)
		}
	}
	if len(gotCalls) != 2 || gotCalls[0] != "cA" || gotCalls[1] != "cB" {
		t.Fatalf("stripped order must be preserved, got %v", gotCalls)
	}
	// Exactly one skip per stripped attempt, labelled by backend; this also
	// pins clone-only accounting end to end (see mutant note in report).
	if sink.skips.Load() != 1 {
		t.Fatalf("one stripped attempt must record exactly one skip, got %d", sink.skips.Load())
	}
	if got, _ := sink.backend.Load().(string); got != "profile" {
		t.Fatalf("skip must be labelled by backend, got %q", got)
	}

	// Strict leg (req 1.2): under reject the profile route fails as today.
	ex.AttemptPolicy = aipapi.AttemptReject
	_, rejectErr := ex.Execute(context.Background(), clientReasoningHistoryCall("profile:m"))
	if rejectErr == nil {
		t.Fatal("reject policy must fail the profile route exactly as today")
	}
	if !errors.Is(rejectErr, aipapi.ErrCapabilityReject) {
		t.Fatalf("reject must surface the missing reasoning_replay capability, got %T: %v", rejectErr, rejectErr)
	}
	if !aipapi.IsReject(rejectErr) {
		t.Fatalf("reject must stay a 400-class client reject, got %T: %v", rejectErr, rejectErr)
	}
	if profile.calls.Load() != 1 {
		t.Fatalf("rejected candidate must never open beyond the stripped attempt, got %d", profile.calls.Load())
	}
}
