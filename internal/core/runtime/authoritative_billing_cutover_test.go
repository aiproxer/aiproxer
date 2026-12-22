package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	accountingapp "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/app"
	accountingstream "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/streamusage"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestAuthoritativeBillingSuccessFinishSettlesAttemptAuthority(t *testing.T) {
	t.Parallel()

	auth := &recordingAuthorityService{
		admitResult: testReserveInputDecision("authoritative-success-reservation", 7),
	}
	executor, _, aLegID := newAuthorityRuntimeTestExecutor(t, auth)
	stream := &retryRecvStream{
		facts: testRecvTurnFacts(recvTurnFacts{
			baseline: aipapi.Call{ID: "request-authoritative-success", Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions}},
			aLegID:   aLegID,
			traceID:  "trace-authoritative-success",
		}),
		attempt: testAttemptSlot(b2bua.BLegRecord{BLegID: aLegID, Seq: 1}, authorityCandidate(), authorityLifecycle{}, newAttemptAccountingTracker(time.Unix(1, 0))),
	}
	testAttemptSession(stream).authority = testAuthorityLifecycle(executor, testAuthorityStateForDecision(auth.admitResult), authorityCandidate())
	installTestTurnTerminal(stream)
	bindTestRuntimeOwners(stream, executor)

	_, ok, err := stream.terminal.finalizeResponseFinishedAuthority(context.Background(), aipapi.Event{Kind: aipapi.EventResponseFinished}, stream.facts.terminalFacts(), stream.attempt.snapshot(), stream.responsePipeline)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("expected no synthesized usage when StreamUsage is unset")
	}
	if got := auth.settleCalls.Load(); got != 1 {
		t.Fatalf("attempt authority settle calls = %d, want 1 on authoritative success finish", got)
	}
	if !testAttemptSession(stream).authority.Settled() {
		t.Fatal("authoritative success finish left attempt authority unsettled")
	}
	if got := auth.lastSettle(); got.Kind != "final" {
		t.Fatalf("settle kind = %q, want final", got.Kind)
	}
}

func TestAuthoritativeBillingPreservesProtocolUsageProjection(t *testing.T) {
	t.Parallel()

	auth := &recordingAuthorityService{
		admitResult: testReserveInputDecision("authoritative-protocol-usage", 7),
	}
	executor, _, aLegID := newAuthorityRuntimeTestExecutor(t, auth)
	executor.StreamUsage = accountingstream.New(&stubStreamCounter{
		call:   accountingapp.CountResult{InputTokens: 7, TotalTokens: 7},
		output: accountingapp.CountResult{OutputTokens: 3, TotalTokens: 10},
	})
	stream := &retryRecvStream{
		facts: testRecvTurnFacts(recvTurnFacts{
			baseline: aipapi.Call{ID: "request-authoritative-protocol", Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions}},
			aLegID:   aLegID,
			traceID:  "trace-authoritative-protocol",
		}),
		attempt: testAttemptSlot(b2bua.BLegRecord{BLegID: aLegID, Seq: 1}, authorityCandidate(), authorityLifecycle{}, newAttemptAccountingTracker(time.Unix(1, 0))),
	}
	testAttemptSession(stream).authority = testAuthorityLifecycle(executor, testAuthorityStateForDecision(auth.admitResult), authorityCandidate())
	installTestTurnTerminal(stream)
	bindTestRuntimeOwners(stream, executor)

	usage, ok, err := stream.terminal.finalizeResponseFinishedAuthority(context.Background(), aipapi.Event{Kind: aipapi.EventResponseFinished}, stream.facts.terminalFacts(), stream.attempt.snapshot(), stream.responsePipeline)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || usage.Kind == "" || usage.TotalTokens == 0 {
		t.Fatalf("protocol usage projection missing under authoritative cutover: ok=%t usage=%+v", ok, usage)
	}
	if usage.CostPresent || usage.CostNanoUnits != 0 || usage.CostSource != "" {
		t.Fatalf("stream-time monetary enrichment leaked into protocol usage: %+v", usage)
	}
	if got := auth.settleCalls.Load(); got != 1 {
		t.Fatalf("attempt authority settle calls = %d, want 1", got)
	}
	if !testAttemptSession(stream).authority.Settled() {
		t.Fatal("authoritative protocol-usage finish left attempt authority unsettled")
	}
}

func TestAuthoritativeBillingKeepsNonMoneyAuthorityCoordination(t *testing.T) {
	t.Parallel()

	auth := &recordingAuthorityService{
		admitResult: testReserveInputDecision("authoritative-cutover-reservation", 7),
	}
	executor, _, aLegID := newAuthorityRuntimeTestExecutor(t, auth)
	stream := &retryRecvStream{
		facts: testRecvTurnFacts(recvTurnFacts{
			aLegID: aLegID,
		}),
		attempt: testAttemptSlot(b2bua.BLegRecord{}, authorityCandidate(), authorityLifecycle{}),
	}
	testAttemptSession(stream).authority = testAuthorityLifecycle(executor, testAuthorityStateForDecision(auth.admitResult), authorityCandidate())
	bindTestRuntimeOwners(stream, executor)

	stream.terminal.recordPartialTokenAccounting(context.Background(), stream.attempt.snapshot(), "authoritative-cutover", nil, stream.facts.terminalFacts(), stream.responsePipeline)
	if got := auth.settleCalls.Load(); got != 1 {
		t.Fatalf("non-money authority settle calls = %d, want 1", got)
	}
	if !testAttemptSession(stream).authority.Settled() {
		t.Fatal("non-money authority lifecycle was not finalized")
	}
}
