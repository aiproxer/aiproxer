package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/streamrecovery"
	accountingapp "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/app"
	accountingstream "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/streamusage"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

func TestHandleRecvEOFRecoveryAllowsFinalAuthoritySettlement(t *testing.T) {
	t.Parallel()

	auth := &recordingAuthorityService{
		admitResult: testReserveInputDecision("reservation-eof-recovery", 7),
	}
	ex, _, aLegID := newAuthorityRuntimeTestExecutor(t, auth)
	ex.StreamUsage = accountingstream.New(&stubStreamCounter{
		call:   accountingapp.CountResult{InputTokens: 7, TotalTokens: 7},
		output: accountingapp.CountResult{OutputTokens: 3, TotalTokens: 10},
	})

	start := time.Unix(1, 0)
	rs := &retryRecvStream{
		terminal: newTurnTerminal(),
		facts: testRecvTurnFacts(recvTurnFacts{
			baseline: aipapi.Call{ID: "request-eof-recovery", Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions}},
			traceID:  "trace-eof-recovery",
			aLegID:   "a-leg-eof-recovery",
		}),
		attempt: testAttemptSlot(b2bua.BLegRecord{BLegID: aLegID, Seq: 1}, authorityCandidate(), testAuthorityLifecycle(ex, testAuthorityStateForDecision(auth.admitResult), authorityCandidate()), newAttemptAccountingTracker(time.Unix(1, 0))),
		responsePipeline: &responsePipeline{seenEvents: []aipapi.Event{
			{Kind: aipapi.EventTextDelta, Delta: "hello"},
		}},
		recovery: &recoveryController{recoverPolicy: streamrecovery.NewPolicy(streamrecovery.Config{Enabled: true}, start)},
	}
	bindTestRuntimeOwners(rs, ex)
	rs.responsePipeline.visibleText.WriteString("hello")
	rs.recovery.recoverPolicy.ObserveClientEvent(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "hello"}, start.Add(time.Second))
	rs.terminal.markCommitted(rs.attempt.snapshot())

	// handleRecvEOF must defer finalizeTokenAccounting and settle to the downstream drain path
	// in Recv: settle must not have run, recoverDrain must hold the Finish, and the stream
	// must not yet be marked finished.
	if _, err := testRecvEOF(context.Background(), rs); err != nil {
		t.Fatalf("handleRecvEOF: %v", err)
	}
	if auth.settleCalls.Load() != 0 {
		t.Fatalf("settle calls = %d, want 0 (deferred to drain path)", auth.settleCalls.Load())
	}
	if len(rs.responsePipeline.recoverDrain) == 0 {
		t.Fatal("recoverDrain should hold the deferred Finish after handleRecvEOF")
	}
	if rs.terminal.finished() {
		t.Fatal("stream should not be marked finished before the drain path runs")
	}

	// Drain recoverDrain via Recv until the Finish event surfaces; the drain path is what
	// actually finalizes token accounting and settles the authority reservation.
	var finishEv aipapi.Event
	for {
		ev, err := rs.Recv(context.Background())
		if err != nil {
			t.Fatalf("Recv: %v", err)
		}
		if ev.Kind == aipapi.EventResponseFinished {
			finishEv = ev
			break
		}
	}
	if finishEv.Kind != aipapi.EventResponseFinished {
		t.Fatalf("event kind = %q, want response_finished", finishEv.Kind)
	}
	if !rs.terminal.finished() {
		t.Fatal("stream should be marked finished after the drain path runs")
	}
	if auth.settleCalls.Load() != 1 {
		t.Fatalf("settle calls = %d, want 1", auth.settleCalls.Load())
	}
	got := auth.lastSettle()
	if got.Kind != "final" {
		t.Fatalf("settle kind = %q, want final", got.Kind)
	}
	if !got.BackendAttempted {
		t.Fatal("expected final settlement to record backendAttempted=true")
	}
	if !got.OutputCommitted {
		t.Fatal("expected final settlement to record outputCommitted=true after markCommitted")
	}
	if testSettlementFinalQuantity(got).Value != 7 {
		t.Fatalf("final usage = %d, want 7", testSettlementFinalQuantity(got).Value)
	}
}

func TestHandleRecvErrorRecoveryFinishSettlesAuthority(t *testing.T) {
	t.Parallel()

	auth := &recordingAuthorityService{
		admitResult: testReserveInputDecision("reservation-idle-finish", 7),
	}
	ex, _, aLegID := newAuthorityRuntimeTestExecutor(t, auth)
	ex.StreamUsage = accountingstream.New(&stubStreamCounter{
		call:   accountingapp.CountResult{InputTokens: 7, TotalTokens: 7},
		output: accountingapp.CountResult{OutputTokens: 3, TotalTokens: 10},
	})

	start := time.Unix(1, 0)
	rs := &retryRecvStream{
		terminal: newTurnTerminal(),
		facts: testRecvTurnFacts(recvTurnFacts{
			baseline: aipapi.Call{ID: "request-idle-finish", Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions}},
			traceID:  "trace-idle-finish",
			aLegID:   aLegID,
		}),
		attempt: testAttemptSlot(b2bua.BLegRecord{BLegID: aLegID, Seq: 1}, authorityCandidate(), testAuthorityLifecycle(ex, testAuthorityStateForDecision(auth.admitResult), authorityCandidate()), newAttemptAccountingTracker(time.Unix(1, 0))),
		responsePipeline: &responsePipeline{seenEvents: []aipapi.Event{
			{Kind: aipapi.EventTextDelta, Delta: "hello"},
		}},
		recovery: &recoveryController{recoverPolicy: streamrecovery.NewPolicy(streamrecovery.Config{
			Enabled:     true,
			IdleTimeout: time.Second,
		}, start)},
	}
	bindTestRuntimeOwners(rs, ex)
	rs.responsePipeline.visibleText.WriteString("hello")
	rs.recovery.recoverPolicy.ObserveClientEvent(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "hello"}, start.Add(time.Second))

	// handleRecvError now defers response_finished authority finalization to the recoverDrain
	// drain path on the next Recv call (single-owner invariant matches handleRecvEOF, and the
	// centralized helper emits the synthesized usage_delta there). It returns a zero event with
	// cont=false so Recv returns to the caller and re-enters at the recoverDrain drain check,
	// rather than finalizing inline or driving a replacement iteration.
	ev, err := testRecvError(context.Background(), rs, context.DeadlineExceeded)
	if err != nil {
		t.Fatalf("handleRecvError: %v", err)
	}
	if ev.Kind != "" {
		t.Fatalf("deferred idle recovery event kind = %q, want empty (finish stays in recoverDrain)", ev.Kind)
	}
	if auth.settleCalls.Load() != 0 {
		t.Fatalf("settle calls = %d, want 0 (finalization deferred to the drain path)", auth.settleCalls.Load())
	}
	if len(rs.responsePipeline.recoverDrain) == 0 {
		t.Fatal("recoverDrain should hold the deferred finish after handleRecvError")
	}
	if rs.terminal.finished() {
		t.Fatal("stream should not be marked finished before the drain path runs")
	}

	// Drain recoverDrain via Recv; the drain path finalizes via the centralized helper and emits
	// the synthesized usage_delta before the finish.
	var finishEv aipapi.Event
	var sawSynthesizedUsage bool
	for {
		ev, err := rs.Recv(context.Background())
		if err != nil {
			t.Fatalf("Recv: %v", err)
		}
		if ev.Kind == aipapi.EventUsageDelta {
			sawSynthesizedUsage = true
			continue
		}
		if ev.Kind == aipapi.EventResponseFinished {
			finishEv = ev
			break
		}
	}
	if finishEv.Kind != aipapi.EventResponseFinished {
		t.Fatalf("event kind = %q, want response_finished", finishEv.Kind)
	}
	if !sawSynthesizedUsage {
		t.Fatal("expected the drain path to emit the synthesized usage_delta before the finish")
	}
	if !rs.terminal.finished() {
		t.Fatal("stream should be marked finished after the drain path runs")
	}
	if auth.settleCalls.Load() != 1 {
		t.Fatalf("settle calls = %d, want 1", auth.settleCalls.Load())
	}
	if !testAttemptSession(rs).authority.Settled() {
		t.Fatal("expected authoritySettled=true after recovery finish")
	}
	if got := auth.lastSettle(); got.Kind != "final" {
		t.Fatalf("settle kind = %q, want final", got.Kind)
	}
}

func TestRetryRecvStreamCloseSettlesAuthorityReservation(t *testing.T) {
	t.Parallel()

	auth := &recordingAuthorityService{
		admitResult: testReserveInputDecision("reservation-close", 8),
	}
	ex, _, aLegID := newAuthorityRuntimeTestExecutor(t, auth)
	rs := &retryRecvStream{
		terminal: newTurnTerminal(),
		facts: testRecvTurnFacts(recvTurnFacts{
			baseline: aipapi.Call{ID: "request-close"},
			traceID:  "trace-close",
			aLegID:   aLegID,
		}),
		attempt: testAttemptSlot(b2bua.BLegRecord{BLegID: aLegID, Seq: 1}, authorityCandidate(), testAuthorityLifecycle(ex, testAuthorityStateForDecision(auth.admitResult), authorityCandidate()), newAttemptAccountingTracker(time.Unix(1, 0))),
	}
	bindTestRuntimeOwners(rs, ex)
	testStoreInner(rs, aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventResponseStarted}}))

	if err := rs.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if auth.settleCalls.Load() != 1 {
		t.Fatalf("settle calls = %d, want 1", auth.settleCalls.Load())
	}
	got := auth.lastSettle()
	if got.Kind != "cancellation" {
		t.Fatalf("settle kind = %q, want cancellation", got.Kind)
	}
	if !got.ClientCanceled {
		t.Fatal("expected client canceled settlement")
	}
	if !testAttemptSession(rs).authority.Settled() {
		t.Fatal("expected authoritySettled=true after Close")
	}
}

func TestHandleRecvEOFWithoutRecoveryPartialSettlesAuthority(t *testing.T) {
	t.Parallel()

	auth := &recordingAuthorityService{
		admitResult: testReserveInputDecision("reservation-eof-failure", 8),
	}
	ex, _, aLegID := newAuthorityRuntimeTestExecutor(t, auth)
	start := time.Unix(1, 0)
	rs := &retryRecvStream{
		terminal: newTurnTerminal(),
		facts: testRecvTurnFacts(recvTurnFacts{
			baseline: aipapi.Call{ID: "request-eof-failure"},
			traceID:  "trace-eof-failure",
			aLegID:   "a-leg-eof-failure",
		}),
		attempt:          testAttemptSlot(b2bua.BLegRecord{BLegID: aLegID, Seq: 1}, authorityCandidate(), testAuthorityLifecycle(ex, testAuthorityStateForDecision(auth.admitResult), authorityCandidate())),
		responsePipeline: &responsePipeline{seenEvents: []aipapi.Event{{Kind: aipapi.EventUsageDelta, TotalTokens: 4, CostNanoUnits: 11}}},
		recovery:         &recoveryController{recoverPolicy: streamrecovery.NewPolicy(streamrecovery.Config{Enabled: false}, start)},
	}
	bindTestRuntimeOwners(rs, ex)

	_, err := testRecvEOF(context.Background(), rs)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("handleRecvEOF err = %v, want EOF", err)
	}
	if auth.settleCalls.Load() != 1 {
		t.Fatalf("partial settle calls = %d, want 1", auth.settleCalls.Load())
	}
	if got := auth.lastSettle(); got.Kind != "partial" {
		t.Fatalf("settle kind = %q, want partial", got.Kind)
	}
	if got := auth.lastSettle(); !got.BackendAttempted || got.OutputCommitted {
		t.Fatalf("partial settle must project attempt lifecycle with no committed output: %#v", got)
	}
}

type trackingStreamCounter struct {
	callCalls   int
	outputCalls int
}

func (c *trackingStreamCounter) CountCall(context.Context, accountingapp.CountCallInput) (accountingapp.CountResult, error) {
	c.callCalls++
	return accountingapp.CountResult{InputTokens: 2, TotalTokens: 2}, nil
}

func (c *trackingStreamCounter) CountOutput(context.Context, accountingapp.CountOutputInput) (accountingapp.CountResult, error) {
	c.outputCalls++
	return accountingapp.CountResult{OutputTokens: 5, TotalTokens: 5}, nil
}

// assertEmptyCustomerShell pins the exact customer-plane fallback for turns
// whose authoritative provider usage must never be imported: a UsageDelta
// shell carrying no counters, scopes, presence, or accounting metadata.
func assertEmptyCustomerShell(t *testing.T, ev aipapi.Event) {
	t.Helper()
	if ev.Kind != aipapi.EventUsageDelta || ev.InputTokens != 0 || ev.OutputTokens != 0 ||
		ev.CacheReadTokens != 0 || ev.CacheWriteTokens != 0 || ev.ReasoningTokens != 0 ||
		ev.TotalTokens != 0 || len(ev.UsageScopes) != 0 ||
		ev.UsagePresence != (aipapi.UsagePresence{}) ||
		ev.Accounting != (aipapi.UsageAccountingMetadata{}) {
		t.Fatalf("customer fallback = %+v, want empty usage shell with no imported provider counters, scopes, or metadata", ev)
	}
}

// runtimeCustomerPlaneViolations reports every way ev carries provider-plane
// evidence into a customer-plane sink: provider-billable plane or
// provider-reported accounting at any authority (top-level or in any scope;
// provider-count-api ingress evidence is not a violation),
// provider correlation identifiers, a provider-sentinel tokenizer, any cost
// field, or any raw usage JSON. A local tokenizer is not a violation; only
// its provider-sentinel form is.
func runtimeCustomerPlaneViolations(ev aipapi.Event) []string {
	var violations []string
	checkAccounting := func(where string, acct aipapi.UsageAccountingMetadata) {
		if acct.Plane == aipapi.UsagePlaneProviderBillable {
			violations = append(violations, fmt.Sprintf("%s: provider-billable plane", where))
		}
		if acct.Source == aipapi.UsageSourceProviderReported {
			violations = append(violations, fmt.Sprintf("%s: provider-reported accounting (source=%q authority=%q)", where, acct.Source, acct.Authority))
		}
		for _, field := range []struct{ name, value string }{
			{"ProviderAccountKey", acct.ProviderAccountKey},
			{"ProviderRequestID", acct.ProviderRequestID},
			{"ProviderChargeID", acct.ProviderChargeID},
			{"ServiceContext", acct.ServiceContext},
			{"DedupeKey", acct.DedupeKey},
		} {
			if field.value != "" {
				violations = append(violations, fmt.Sprintf("%s: %s is set", where, field.name))
			}
		}
		if tok := acct.Tokenizer; tok.Type == "provider-tokenizer" || tok.Source == "provider" ||
			tok.Source == string(aipapi.UsageSourceProviderReported) {
			violations = append(violations, fmt.Sprintf("%s: tokenizer carries provider sentinel (type=%q source=%q)", where, tok.Type, tok.Source))
		}
	}
	checkAccounting("top-level accounting", ev.Accounting)
	for i := range ev.UsageScopes {
		checkAccounting(fmt.Sprintf("usage scope %d accounting", i), ev.UsageScopes[i].Accounting)
	}
	if ev.CostPresent || ev.CostNanoUnits != 0 || ev.Currency != "" || ev.CostSource != "" {
		violations = append(violations, "cost fields present on customer-plane event")
	}
	if ev.RawUsageJSON != "" {
		violations = append(violations, "RawUsageJSON present on customer-plane event")
	}
	return violations
}

func assertRuntimeCustomerPlaneClean(t *testing.T, ev aipapi.Event) {
	t.Helper()
	if violations := runtimeCustomerPlaneViolations(ev); len(violations) != 0 {
		t.Fatalf("customer-plane event violates cross-plane invariant: %v (event=%+v)", violations, ev)
	}
}

// TestCustomerPlaneMonitorInternalFlagsPoisonedAndAcceptsCleanLocal is the
// RED-proof for the package-runtime monitor copy: the poisoned provider
// event (and the same accounting carried only in a scope) must be flagged,
// while a locally reconstructed event carrying a local tokenizer is clean.
func TestCustomerPlaneMonitorInternalFlagsPoisonedAndAcceptsCleanLocal(t *testing.T) {
	t.Parallel()

	providerAccounting := aipapi.UsageAccountingMetadata{
		Plane: aipapi.UsagePlaneProviderBillable, Source: aipapi.UsageSourceProviderReported, Authority: aipapi.UsageAuthorityAuthoritative,
		ProviderAccountKey: "provider-account-key", ProviderRequestID: "provider-request-id", ProviderChargeID: "provider-charge-id",
		ServiceContext: "provider-service-context", DedupeKey: "provider-dedupe-key",
		Tokenizer: aipapi.TokenizerRef{Type: "provider-tokenizer", ID: "tok-1", Version: "v1", Source: "provider", ModelUsed: "gpt-test"},
	}
	poisoned := aipapi.Event{
		Kind: aipapi.EventUsageDelta, InputTokens: 100, OutputTokens: 50, TotalTokens: 150,
		CostPresent: true, RawUsageJSON: `{"provider":"usage"}`, Accounting: providerAccounting,
	}
	if violations := runtimeCustomerPlaneViolations(poisoned); len(violations) == 0 {
		t.Fatalf("runtimeCustomerPlaneViolations(poisoned provider event) = none, want violations (%+v)", poisoned)
	}
	scopedPoison := aipapi.Event{
		Kind:        aipapi.EventUsageDelta,
		UsageScopes: []aipapi.ScopedUsageDelta{{InputTokens: 100, OutputTokens: 50, TotalTokens: 150, Accounting: providerAccounting}},
	}
	if violations := runtimeCustomerPlaneViolations(scopedPoison); len(violations) == 0 {
		t.Fatalf("runtimeCustomerPlaneViolations(scope-poisoned event) = none, want violations (%+v)", scopedPoison)
	}

	// Hole cases: each variant carries exactly one leak signal, so a monitor
	// missing that signal returns no violations.
	localOnlyMeta := aipapi.UsageAccountingMetadata{
		Plane: aipapi.UsagePlaneClientVisible, Source: aipapi.UsageSourceLocalTokenizer, Authority: aipapi.UsageAuthorityEstimated,
	}
	holeCases := map[string]aipapi.Event{
		"client-visible provider-reported authoritative scope without identifiers": {
			Kind: aipapi.EventUsageDelta,
			UsageScopes: []aipapi.ScopedUsageDelta{{InputTokens: 100, OutputTokens: 50, TotalTokens: 150, Accounting: aipapi.UsageAccountingMetadata{
				Plane: aipapi.UsagePlaneClientVisible, Source: aipapi.UsageSourceProviderReported, Authority: aipapi.UsageAuthorityAuthoritative,
			}}},
		},
		"client-visible provider-reported advisory scope without identifiers": {
			Kind: aipapi.EventUsageDelta,
			UsageScopes: []aipapi.ScopedUsageDelta{{InputTokens: 100, OutputTokens: 50, TotalTokens: 150, Accounting: aipapi.UsageAccountingMetadata{
				Plane: aipapi.UsagePlaneClientVisible, Source: aipapi.UsageSourceProviderReported, Authority: aipapi.UsageAuthorityAdvisory,
			}}},
		},
		"provider-billable provider-count-api authoritative scope without identifiers": {
			Kind: aipapi.EventUsageDelta,
			UsageScopes: []aipapi.ScopedUsageDelta{{InputTokens: 7, OutputTokens: 3, TotalTokens: 10, Accounting: aipapi.UsageAccountingMetadata{
				Plane: aipapi.UsagePlaneProviderBillable, Source: aipapi.UsageSourceProviderCountAPI, Authority: aipapi.UsageAuthorityAuthoritative,
			}}},
		},
		"residual cost without CostPresent": {
			Kind: aipapi.EventUsageDelta, InputTokens: 2, OutputTokens: 5, TotalTokens: 7,
			CostNanoUnits: 77, Currency: "USD", CostSource: string(aipapi.UsageSourceProviderReported), Accounting: localOnlyMeta,
		},
		"raw provider JSON without fixture sentinels": {
			Kind: aipapi.EventUsageDelta, InputTokens: 2, OutputTokens: 5, TotalTokens: 7,
			RawUsageJSON: `{"prompt_tokens":100,"completion_tokens":50}`, Accounting: localOnlyMeta,
		},
	}
	for name, ev := range holeCases {
		if violations := runtimeCustomerPlaneViolations(ev); len(violations) == 0 {
			t.Errorf("runtimeCustomerPlaneViolations(%s) = none, want violations (%+v)", name, ev)
		}
	}

	localMeta := aipapi.UsageAccountingMetadata{
		Plane: aipapi.UsagePlaneClientVisible, Source: aipapi.UsageSourceLocalTokenizer, Authority: aipapi.UsageAuthorityEstimated,
		Tokenizer: aipapi.TokenizerRef{Type: "local", ID: "tok-local", Version: "v1", Source: "local", ModelUsed: "gpt-test"},
	}
	clean := aipapi.Event{
		Kind: aipapi.EventUsageDelta, InputTokens: 2, OutputTokens: 5, TotalTokens: 7,
		Accounting:  localMeta,
		UsageScopes: []aipapi.ScopedUsageDelta{{InputTokens: 2, OutputTokens: 5, TotalTokens: 7, Accounting: localMeta}},
	}
	if violations := runtimeCustomerPlaneViolations(clean); len(violations) != 0 {
		t.Fatalf("runtimeCustomerPlaneViolations(clean local event) = %v, want none (%+v)", violations, clean)
	}
	assertRuntimeCustomerPlaneClean(t, clean)

	// Authoritative provider-count-api ingress evidence retained on the
	// client-visible plane is customer evidence, not a violation, including
	// when its tokenizer carries the provider-count-api sentinel.
	countAPIMeta := aipapi.UsageAccountingMetadata{
		Plane: aipapi.UsagePlaneClientVisible, Source: aipapi.UsageSourceProviderCountAPI, Authority: aipapi.UsageAuthorityAuthoritative,
		Tokenizer: aipapi.TokenizerRef{Type: "provider_count_api", Source: string(aipapi.UsageSourceProviderCountAPI)},
	}
	countAPI := aipapi.Event{
		Kind: aipapi.EventUsageDelta, InputTokens: 7, UsagePresence: aipapi.UsagePresence{InputTokens: true, TotalTokens: true},
		Accounting:  countAPIMeta,
		UsageScopes: []aipapi.ScopedUsageDelta{{InputTokens: 7, TotalTokens: 7, Accounting: countAPIMeta}},
	}
	if violations := runtimeCustomerPlaneViolations(countAPI); len(violations) != 0 {
		t.Fatalf("runtimeCustomerPlaneViolations(retained provider-count-api event) = %v, want none (%+v)", violations, countAPI)
	}
}

func TestFinalizeTokenAccounting_SkipsLocalReconstructionForAuthoritativeProviderUsage(t *testing.T) {
	t.Parallel()

	auth := &recordingAuthorityService{
		admitResult: testReserveInputDecision("reservation-provider-fast-path", 7),
	}
	ex, _, aLegID := newAuthorityRuntimeTestExecutor(t, auth)
	counter := &trackingStreamCounter{}
	ex.StreamUsage = accountingstream.New(counter)
	provider := aipapi.Event{
		Kind: aipapi.EventUsageDelta, InputTokens: 3, OutputTokens: 11, TotalTokens: 14,
		UsagePresence: aipapi.UsagePresence{InputTokens: true, OutputTokens: true, TotalTokens: true},
		CostNanoUnits: 77, Currency: "USD", CostSource: string(aipapi.UsageSourceProviderReported), CostPresent: true,
		RawUsageJSON: `{"provider":"usage"}`,
		Accounting: aipapi.UsageAccountingMetadata{
			Plane: aipapi.UsagePlaneProviderBillable, Source: aipapi.UsageSourceProviderReported, Authority: aipapi.UsageAuthorityAuthoritative,
			ProviderAccountKey: "provider-account-key", ProviderRequestID: "provider-request-id", ProviderChargeID: "provider-charge-id",
			ServiceContext: "provider-service-context", DedupeKey: "provider-dedupe-key",
			Tokenizer:                    aipapi.TokenizerRef{Type: "provider-tokenizer", ID: "tok-1", Version: "v1", Source: "provider", ModelUsed: "gpt-test"},
			InputTokensExcludeCacheRead:  true,
			InputTokensExcludeCacheWrite: true,
		},
	}
	rs := &retryRecvStream{
		terminal: newTurnTerminal(),
		facts: testRecvTurnFacts(recvTurnFacts{
			baseline: aipapi.Call{ID: "request-provider-fast-path", Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions}},
		}),
		attempt:          testAttemptSlot(b2bua.BLegRecord{BLegID: aLegID, Seq: 1}, authorityCandidate(), testAuthorityLifecycle(ex, testAuthorityStateForDecision(auth.admitResult), authorityCandidate())),
		responsePipeline: &responsePipeline{seenEvents: []aipapi.Event{provider}},
	}
	bindTestRuntimeOwners(rs, ex)
	usageEv, ok, err := rs.terminal.finalizeTokenAccounting(context.Background(), rs.attempt.snapshot(), aipapi.Event{Kind: aipapi.EventResponseFinished}, rs.facts.terminalFacts(), rs.responsePipeline)
	if err != nil {
		t.Fatalf("finalizeTokenAccounting: %v", err)
	}
	if !ok {
		t.Fatal("expected usage accounting to finalize")
	}
	if counter.callCalls != 0 || counter.outputCalls != 0 {
		t.Fatalf("local token accounting calls = call:%d output:%d, want 0 when authoritative provider usage exists", counter.callCalls, counter.outputCalls)
	}
	scope := usageEv.UsageScopes[len(usageEv.UsageScopes)-1]
	if scope.Accounting.Plane != aipapi.UsagePlaneClientVisible || scope.InputTokens != 3 || scope.OutputTokens != 11 || scope.TotalTokens != 14 {
		t.Fatalf("client projection = %+v, want provider-reported 3/11/14 perspective", usageEv)
	}
	if !scope.Accounting.InputTokensExcludeCacheRead || !scope.Accounting.InputTokensExcludeCacheWrite ||
		scope.Accounting.ProviderAccountKey != "" || scope.Accounting.ProviderRequestID != "" ||
		scope.Accounting.ProviderChargeID != "" || scope.Accounting.ServiceContext != "" ||
		scope.Accounting.DedupeKey != "" || scope.Accounting.Tokenizer != (aipapi.TokenizerRef{}) {
		t.Fatalf("client projection accounting = %+v, want stripped provider metadata with cache-inclusion flags preserved", scope.Accounting)
	}
	assertEmptyCustomerShell(t, rs.responsePipeline.lastCustomerUsageSnapshot())
	assertRuntimeCustomerPlaneClean(t, rs.responsePipeline.lastCustomerUsageSnapshot())
	authority := rs.responsePipeline.lastAuthorityUsageSnapshot()
	if authority.Kind != aipapi.EventUsageDelta || authority.InputTokens != 3 || authority.OutputTokens != 11 || authority.TotalTokens != 14 || len(authority.UsageScopes) != 1 || authority.UsageScopes[0].Accounting != provider.Accounting || authority.UsageScopes[0].UsagePresence != provider.UsagePresence {
		t.Fatalf("authority usage = %+v, want provider-reported 3/11/14 retained on the provider plane", authority)
	}
	if auth.settleCalls.Load() != 1 || auth.lastSettle().Kind != "final" {
		t.Fatalf("authority settle calls=%d kind=%q, want one final settle", auth.settleCalls.Load(), auth.lastSettle().Kind)
	}
	settle := auth.lastSettle()
	quantities := map[int64]bool{}
	for _, fact := range settle.Facts {
		for _, q := range fact.Quantities {
			quantities[q.Value] = true
		}
	}
	if !quantities[3] || !quantities[11] || !quantities[14] {
		t.Fatalf("authority settle facts = %+v, want settled quantities 3/11/14 from authoritative provider usage", settle.Facts)
	}
}

func TestRetryRecvStreamAuthoritySettlementPaths(t *testing.T) {
	t.Parallel()

	t.Run("final", func(t *testing.T) {
		t.Parallel()
		auth := &recordingAuthorityService{
			admitResult: testReserveInputDecision("reservation-final", 7),
		}
		ex, _, aLegID := newAuthorityRuntimeTestExecutor(t, auth)
		ex.StreamUsage = accountingstream.New(&stubStreamCounter{
			call:   accountingapp.CountResult{InputTokens: 7, TotalTokens: 7},
			output: accountingapp.CountResult{OutputTokens: 3, TotalTokens: 10},
		})
		rs := &retryRecvStream{
			terminal: newTurnTerminal(),
			facts: testRecvTurnFacts(recvTurnFacts{
				baseline: aipapi.Call{ID: "request-final", Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions}},
			}),
			attempt: testAttemptSlot(b2bua.BLegRecord{BLegID: aLegID, Seq: 1}, authorityCandidate(), testAuthorityLifecycle(ex, testAuthorityStateForDecision(auth.admitResult), authorityCandidate())),
		}
		bindTestRuntimeOwners(rs, ex)
		usageEv, ok, err := rs.terminal.finalizeTokenAccounting(context.Background(), rs.attempt.snapshot(), aipapi.Event{Kind: aipapi.EventResponseFinished}, rs.facts.terminalFacts(), rs.responsePipeline)
		if err != nil {
			t.Fatalf("finalizeTokenAccounting: %v", err)
		}
		if !ok {
			t.Fatal("expected usage accounting to finalize")
		}
		if usageEv.TotalTokens == 0 {
			t.Fatal("expected reconstructed usage to be non-zero")
		}
		if auth.settleCalls.Load() != 1 {
			t.Fatalf("settle calls = %d, want 1", auth.settleCalls.Load())
		}
		settle := auth.lastSettle()
		if settle.Kind != "final" {
			t.Fatalf("settle kind = %q, want final", settle.Kind)
		}
		if testSettlementFinalQuantity(settle).Component != metering.ComponentInputToken {
			t.Fatalf("final usage component = %q, want input_token", testSettlementFinalQuantity(settle).Component)
		}
		if testSettlementFinalQuantity(settle).Value != int64(usageEv.InputTokens) {
			t.Fatalf("final usage = %d, want %d", testSettlementFinalQuantity(settle).Value, usageEv.InputTokens)
		}
	})

	t.Run("partial-and-cancel", func(t *testing.T) {
		t.Parallel()
		auth := &recordingAuthorityService{
			admitResult: testReserveInputDecision("reservation-partial", 8),
		}
		ex, _, aLegID := newAuthorityRuntimeTestExecutor(t, auth)
		rs := &retryRecvStream{
			terminal: newTurnTerminal(),
			facts: testRecvTurnFacts(recvTurnFacts{
				baseline: aipapi.Call{ID: "request-partial"},
			}),
			attempt:          testAttemptSlot(b2bua.BLegRecord{BLegID: aLegID, Seq: 1}, authorityCandidate(), testAuthorityLifecycle(ex, testAuthorityStateForDecision(auth.admitResult), authorityCandidate())),
			responsePipeline: &responsePipeline{seenEvents: []aipapi.Event{{Kind: aipapi.EventUsageDelta, TotalTokens: 4, CostNanoUnits: 11}}},
		}
		bindTestRuntimeOwners(rs, ex)
		rs.terminal.recordPartialTokenAccounting(context.Background(), rs.attempt.snapshot(), "partial", errors.New("stream dropped"), rs.facts.terminalFacts(), rs.responsePipeline)
		if auth.settleCalls.Load() != 1 {
			t.Fatalf("partial settle calls = %d, want 1", auth.settleCalls.Load())
		}
		if got := auth.lastSettle(); got.Kind != "partial" {
			t.Fatalf("partial settle kind = %q, want partial", got.Kind)
		}

		auth.settleCalls.Store(0)
		auth.lastSettleInput.Store(authority.AttemptSettlement{})
		// After the partial settle above, authoritySettled is true. The cancellation-authority
		// leak fix (persistCancellationBilling -> settleCancellationAuthority) no-ops when the
		// reservation is already settled, so a strict reservation is not double-settled as
		// Cancellation on top of the prior Partial settle. Previously this re-settled, which a
		// strict authority store would reject or double-count; the leak fix removes that.
		rs.terminal.persistCancellationBilling(context.Background(), rs.attempt.snapshot(), "client canceled", rs.facts.terminalFacts(), rs.responsePipeline)
		if auth.settleCalls.Load() != 0 {
			t.Fatalf("cancellation settle calls = %d, want 0 (already-settled reservation must not be double-settled)", auth.settleCalls.Load())
		}
		if auth.releaseCalls.Load() != 0 {
			t.Fatalf("release calls = %d, want 0 (already-settled reservation must not be released)", auth.releaseCalls.Load())
		}
		if !testAttemptSession(rs).authority.Settled() {
			t.Fatal("expected authoritySettled to remain true after cancellation billing on an already-settled reservation")
		}
	})

	t.Run("final-settle-uses-admission-estimate-when-reconstruction-empty", func(t *testing.T) {
		t.Parallel()
		auth := &recordingAuthorityService{
			admitResult: testReserveInputDecision("reservation-empty-reconstruct", 7),
		}
		ex, _, aLegID := newAuthorityRuntimeTestExecutor(t, auth)
		ex.StreamUsage = accountingstream.New(nil)

		rs := &retryRecvStream{
			terminal: newTurnTerminal(),
			facts: testRecvTurnFacts(recvTurnFacts{
				baseline: aipapi.Call{ID: "request-empty-reconstruct", Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions}},
			}),
			attempt: testAttemptSlot(b2bua.BLegRecord{BLegID: aLegID, Seq: 1}, authorityCandidate(), testAuthorityLifecycle(ex, testAuthorityStateForDecision(auth.admitResult), authorityCandidate())),
		}
		bindTestRuntimeOwners(rs, ex)
		usageEv, ok, err := rs.terminal.finalizeTokenAccounting(context.Background(), rs.attempt.snapshot(), aipapi.Event{Kind: aipapi.EventResponseFinished}, rs.facts.terminalFacts(), rs.responsePipeline)
		if err != nil {
			t.Fatalf("finalizeTokenAccounting: %v", err)
		}
		if ok {
			t.Fatal("expected ok=false when reconstruction returns no usage events")
		}
		if usageEv.Kind != "" {
			t.Fatalf("expected empty usage event, got %#v", usageEv)
		}
		if auth.settleCalls.Load() != 1 {
			t.Fatalf("settle calls = %d, want 1", auth.settleCalls.Load())
		}
		settle := auth.lastSettle()
		if settle.Kind != "final" {
			t.Fatalf("settle kind = %q, want final", settle.Kind)
		}
		if len(settle.Reservations) != 1 {
			t.Fatalf("settle reservations = %#v, want one admission reservation", settle.Reservations)
		}
		if q := settle.Reservations[0].Quantity; q == nil || q.Component != metering.ComponentInputToken || q.Value != 7 {
			t.Fatalf("reservation quantity = %#v, want 7 input_tokens", q)
		}
		if q := testSettlementFinalQuantity(settle); q.Present {
			t.Fatalf("final usage = %#v, want absent without reconstructed usage facts", q)
		}
		if !testAttemptSession(rs).authority.Settled() {
			t.Fatal("expected authoritySettled=true after final settle")
		}
	})

	t.Run("authority-only-final-without-stream-usage", func(t *testing.T) {
		t.Parallel()
		auth := &recordingAuthorityService{
			admitResult: testReserveInputDecision("reservation-authority-only", 7),
		}
		ex, _, aLegID := newAuthorityRuntimeTestExecutor(t, auth)
		ex.StreamUsage = nil

		rs := &retryRecvStream{
			terminal: newTurnTerminal(),
			facts: testRecvTurnFacts(recvTurnFacts{
				baseline: aipapi.Call{ID: "request-authority-only", Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions}},
			}),
			attempt: testAttemptSlot(b2bua.BLegRecord{BLegID: aLegID, Seq: 1}, authorityCandidate(), testAuthorityLifecycle(ex, testAuthorityStateForDecision(auth.admitResult), authorityCandidate())),
		}
		bindTestRuntimeOwners(rs, ex)
		usageEv, ok, err := rs.terminal.finalizeTokenAccounting(context.Background(), rs.attempt.snapshot(), aipapi.Event{Kind: aipapi.EventResponseFinished}, rs.facts.terminalFacts(), rs.responsePipeline)
		if err != nil {
			t.Fatalf("finalizeTokenAccounting: %v", err)
		}
		if ok {
			t.Fatal("expected ok=false when stream usage is disabled")
		}
		if usageEv.Kind != "" {
			t.Fatalf("expected empty usage event, got %#v", usageEv)
		}
		if auth.settleCalls.Load() != 1 {
			t.Fatalf("settle calls = %d, want 1", auth.settleCalls.Load())
		}
		settle := auth.lastSettle()
		if settle.Kind != "final" {
			t.Fatalf("settle kind = %q, want final", settle.Kind)
		}
		if testSettlementReservationID(settle) != "reservation-authority-only" {
			t.Fatalf("settle reservation ID = %q, want reservation-authority-only", testSettlementReservationID(settle))
		}
		if !testAttemptSession(rs).authority.Settled() {
			t.Fatal("expected authoritySettled=true after final settle")
		}
	})
}

// Quantity settlement is covered by lifecycle request/token tests.
// Quantity zero/missing behavior is covered by request/token lifecycle tests.
func TestMergeUsageEventsForClientPreservesMoneyCost(t *testing.T) {
	t.Parallel()

	usage := aipapi.Event{
		Kind:          aipapi.EventUsageDelta,
		InputTokens:   4,
		OutputTokens:  2,
		TotalTokens:   6,
		CostNanoUnits: 150,
		Currency:      "USD",
		CostSource:    "provider_reported",
		CostPresent:   true,
		UsageScopes: []aipapi.ScopedUsageDelta{
			{
				InputTokens:  4,
				OutputTokens: 2,
				TotalTokens:  6,
				Accounting: aipapi.UsageAccountingMetadata{
					Plane:     aipapi.UsagePlaneProviderBillable,
					Source:    aipapi.UsageSourceProviderReported,
					Authority: aipapi.UsageAuthorityAuthoritative,
				},
			},
			{
				InputTokens:  4,
				OutputTokens: 2,
				TotalTokens:  6,
				Accounting: aipapi.UsageAccountingMetadata{
					Plane:     aipapi.UsagePlaneClientVisible,
					Source:    aipapi.UsageSourceLocalTokenizer,
					Authority: aipapi.UsageAuthorityEstimated,
				},
			},
		},
	}

	merged := mergeUsageEventsForClient([]aipapi.Event{usage}, true)
	if len(merged.UsageScopes) != 1 {
		t.Fatalf("merged usage scopes = %d, want 1 client-visible scope", len(merged.UsageScopes))
	}
	if merged.CostNanoUnits != 150 {
		t.Fatalf("merged cost = %d, want 150", merged.CostNanoUnits)
	}
	if merged.Currency != "USD" {
		t.Fatalf("merged currency = %q, want USD", merged.Currency)
	}
	if merged.CostSource != "provider_reported" {
		t.Fatalf("merged cost source = %q, want provider_reported", merged.CostSource)
	}
	if !merged.CostPresent {
		t.Fatal("merged CostPresent = false, want true")
	}
}

func TestMergeUsageEventsAggregatesLaterScopeCounters(t *testing.T) {
	t.Parallel()

	merged := mergeUsageEventsForClient([]aipapi.Event{{
		Kind: aipapi.EventUsageDelta,
		UsageScopes: []aipapi.ScopedUsageDelta{
			{
				InputTokens:   0,
				UsagePresence: aipapi.UsagePresence{InputTokens: true},
				Accounting: aipapi.UsageAccountingMetadata{
					Plane:     aipapi.UsagePlaneProviderBillable,
					Source:    aipapi.UsageSourceProviderReported,
					Authority: aipapi.UsageAuthorityAuthoritative,
				},
			},
			{
				OutputTokens:  12,
				UsagePresence: aipapi.UsagePresence{OutputTokens: true},
				Accounting: aipapi.UsageAccountingMetadata{
					Plane:     aipapi.UsagePlaneProviderBillable,
					Source:    aipapi.UsageSourceProviderReported,
					Authority: aipapi.UsageAuthorityAuthoritative,
				},
			},
		},
	}}, false)
	if merged.InputTokens != 0 || merged.OutputTokens != 12 {
		t.Fatalf("aggregated counters = in=%d out=%d, want in=0 out=12", merged.InputTokens, merged.OutputTokens)
	}
	if !merged.UsagePresence.InputTokens || !merged.UsagePresence.OutputTokens {
		t.Fatalf("presence = %+v, want input and output present", merged.UsagePresence)
	}
}
