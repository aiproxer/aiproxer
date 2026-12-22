package runtime

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	accountingstream "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/streamusage"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// When non-authoritative provider-plane usage exists and produces an empty
// client-visible merge (authoritative provider usage is projected to the client
// plane instead), token accounting must still settle the authority reservation
// yet report ok=false so the receive loop does not emit an empty synthesized
// usage event.
func TestFinalizeTokenAccounting_ProviderOnlyClientMergeEmptyStillSettles(t *testing.T) {
	t.Parallel()
	auth := &recordingAuthorityService{
		admitResult: testReserveInputDecision("reservation-empty-client-merge", 7),
	}
	ex, _, aLegID := newAuthorityRuntimeTestExecutor(t, auth)
	ex.StreamUsage = accountingstream.New(nil)

	providerUsage := aipapi.Event{
		Kind:          aipapi.EventUsageDelta,
		InputTokens:   7,
		OutputTokens:  3,
		TotalTokens:   10,
		UsagePresence: aipapi.UsagePresence{InputTokens: true, OutputTokens: true, TotalTokens: true},
		Accounting: aipapi.UsageAccountingMetadata{
			Plane:     aipapi.UsagePlaneProviderBillable,
			Source:    aipapi.UsageSourceProviderReported,
			Authority: aipapi.UsageAuthorityAdvisory,
			DedupeKey: "anthropic.messages:stream",
		},
	}
	rs := &retryRecvStream{
		terminal: newTurnTerminal(),
		facts: testRecvTurnFacts(recvTurnFacts{
			baseline: aipapi.Call{ID: "request-empty-client-merge", Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions}},
		}),
		attempt:          testAttemptSlot(b2bua.BLegRecord{BLegID: aLegID, Seq: 1}, authorityCandidate(), testAuthorityLifecycle(ex, testAuthorityStateForDecision(auth.admitResult), authorityCandidate())),
		responsePipeline: &responsePipeline{seenEvents: []aipapi.Event{providerUsage}},
	}
	bindTestRuntimeOwners(rs, ex)
	usageEv, ok, err := rs.terminal.finalizeTokenAccounting(context.Background(), rs.attempt.snapshot(), aipapi.Event{Kind: aipapi.EventResponseFinished}, rs.facts.terminalFacts(), rs.responsePipeline)
	if err != nil {
		t.Fatalf("finalizeTokenAccounting: %v", err)
	}
	if ok {
		t.Fatalf("ok = true with empty client usage event %#v, want false", usageEv)
	}
	if usageEv.Kind != "" {
		t.Fatalf("usageEv = %#v, want empty event", usageEv)
	}
	assertRuntimeCustomerPlaneClean(t, rs.responsePipeline.lastCustomerUsageSnapshot())
	assertEmptyCustomerShell(t, rs.responsePipeline.lastCustomerUsageSnapshot())
	if auth.settleCalls.Load() != 1 {
		t.Fatalf("settle calls = %d, want 1", auth.settleCalls.Load())
	}
	if settle := auth.lastSettle(); settle.Kind != "final" {
		t.Fatalf("settle kind = %q, want final", settle.Kind)
	}
	if !testAttemptSession(rs).authority.Settled() {
		t.Fatal("expected authoritySettled=true after final settle")
	}
}
