package runtime

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/billingport"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/metering/checkpoint"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	terminalworkapp "github.com/aiproxer/aiproxer/internal/core/terminalwork/app"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	sdkterminal "github.com/aiproxer/aiproxer/pkg/aipsdk/terminal"
)

// TestFinancialSafetyBF701 proves the request terminal owner runs the separate
// financial seal/handoff even when a publication, frontend-egress or non-money
// settlement effect fails. It keeps the publication fence (no forbidden output
// release) and never opens a second provider attempt.
func TestFinancialSafetyBF701(t *testing.T) {
	t.Run("nonmoney", bf701NonMoney)
	t.Run("seal", bf701Seal)
	t.Run("publication", bf701Publication)
	t.Run("replay", bf701Replay)
	t.Run("attempt_failure", bf701AttemptFailure)
	t.Run("attempt_failure_leg", bf701AttemptFailureLeg)
	t.Run("publication_stage_blocked", bf701PublicationStageBlocked)
}

// bf701ClosingStream is a real managed provider stream whose Close fails after
// it has already delivered paid provider usage and a finish candidate.
type bf701ClosingStream struct {
	events   []aipapi.Event
	next     int
	closeErr error
}

func (s *bf701ClosingStream) Recv(context.Context) (aipapi.Event, error) {
	if s.next >= len(s.events) {
		return aipapi.Event{}, io.EOF
	}
	ev := s.events[s.next]
	s.next++
	return ev, nil
}

func (s *bf701ClosingStream) Cancel(context.Context, aipapi.CancelCause) aipapi.CancelResult {
	return aipapi.CancelResult{}
}

func (s *bf701ClosingStream) Close() error { return s.closeErr }

func bf701Stream(t *testing.T, ex *Executor) (*retryRecvStream, *attemptSession, context.Context) {
	t.Helper()
	callID, err := usageevidence.NewBillingCallID()
	if err != nil {
		t.Fatal(err)
	}
	holder := &checkpoint.RequestHolder{}
	if _, err := holder.CaptureOrReuseFrontendIngress(checkpoint.FrontendIngressInput{
		Call:         aipapi.Call{ID: "req-bf701"},
		CheckpointID: "fe-bf701",
		StreamID:     "fe-bf701-stream",
		Now:          time.Unix(1, 0).UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	stream := &retryRecvStream{
		facts: testRecvTurnFacts(recvTurnFacts{
			traceID:       "trace-bf701",
			aLegID:        "a-bf701",
			billingCallID: callID,
			metering:      holder,
			baseline:      aipapi.Call{ID: "req-bf701", Session: aipapi.SessionRef{AuthoritativeSessionID: "sess-bf701"}},
		}),
		attempt: testAttemptSlot(
			b2bua.BLegRecord{BLegID: "b-bf701", ALegID: "a-bf701", Seq: 1},
			routing.AttemptCandidate{Key: "cand-bf701", Primary: routing.Primary{Backend: "backend-bf701", Model: "model-bf701"}},
			authorityLifecycle{},
		),
	}
	stream = stampStreamIdentity(stream, ex)
	ctx := withMeteringHolder(context.Background(), holder)
	return stream, stream.attempt.require(), ctx
}

func bf701Finish(ctx context.Context, stream *retryRecvStream, attempt *attemptSession, hooks ...finishAuthorityInput) error {
	_, _, err := stream.terminal.finalizeResponseFinishedAuthority(
		ctx,
		aipapi.Event{Kind: aipapi.EventResponseFinished},
		stream.facts.terminalFacts(),
		attempt,
		stream.responsePipeline,
		hooks...,
	)
	return err
}

func bf701NonMoney(t *testing.T) {
	t.Parallel()

	st, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	sinkErr := errors.New("bf701 call-closure append unavailable")
	egressErr := errors.New("bf701 frontend egress journal unavailable")
	var appends atomic.Int32
	var opens atomic.Int32
	ex := TestExecutor()
	ex.Store = st
	ex.Bus = hooks.New(hooks.Config{})
	ex.Rand = routing.NewSeededRng(7)
	egressBoundary := metering.BoundaryFrontendEgress
	ex.MeteringRecorder = &failingMeteringRecorder{err: egressErr, failBoundary: &egressBoundary}
	ex.BillingIdentity = testBillingIdentity()
	ex.BillingCreditGate = creditGateFunc(func(context.Context, string) error { return nil })
	ex.BillingExposureAdmission = exposureAdmissionFunc(func(_ context.Context, in BillingExposureAdmissionInput) (billingport.CallExposure, error) {
		return billingport.CallExposure{
			AccountID: "acct", CallID: in.CallID,
			PricingRef:      usageevidence.VersionRef{ID: "pricing:test", Version: "1"},
			ChargePolicyRef: usageevidence.VersionRef{ID: "policy:test", Version: "1"},
			Status:          billingport.ExposureOpen,
		}, nil
	})
	ex.TerminalUsageSink = testTerminalSink{appendCall: func(context.Context, usageevidence.CallUsageRecord) error {
		appends.Add(1)
		return sinkErr
	}}
	ex.Backends = map[string]execbackend.Backend{
		"backend-bf701": {
			Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
			Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				opens.Add(1)
				return aipapi.NewFixedEventStream([]aipapi.Event{
					{Kind: aipapi.EventResponseStarted},
					{Kind: aipapi.EventMessageStarted},
					{Kind: aipapi.EventTextDelta, Delta: "paid answer"},
					{Kind: aipapi.EventUsageDelta, InputTokens: 2, OutputTokens: 2, TotalTokens: 4},
					{Kind: aipapi.EventResponseFinished},
				}), nil
			},
		},
	}

	call := &aipapi.Call{
		Route:    aipapi.RouteIntent{Selector: "backend-bf701:model-bf701"},
		Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hi")}}},
	}
	stream, err := ex.Execute(context.Background(), call)
	if err != nil {
		t.Fatalf("execute the one paid provider turn: %v", err)
	}
	collected, err := aipapi.Collect(context.Background(), stream)
	if err == nil {
		t.Fatal("frontend-egress and financial handoff failures must both be reported")
	}
	if collected.Text.String() != "paid answer" {
		t.Fatalf("delivered text = %q, want the already-released provider output", collected.Text.String())
	}
	if !errors.Is(err, terminalworkapp.ErrDurableIntentRejected) {
		t.Fatalf("terminal error = %v, want the non-money durable-intent rejection", err)
	}
	if !errors.Is(err, sinkErr) {
		t.Fatalf("terminal error = %v, want the independent financial handoff failure", err)
	}
	if got := appends.Load(); got != 1 {
		t.Fatalf("financial handoff attempts = %d, want exactly one after the egress failure", got)
	}
	if got := opens.Load(); got != 1 {
		t.Fatalf("provider opens = %d, want the single paid execution; a financial failure must never retry", got)
	}
}

func bf701Seal(t *testing.T) {
	t.Parallel()

	var appends atomic.Int32
	ex := TestExecutor()
	ex.BillingIdentity = testBillingIdentity()
	ex.TerminalUsageSink = testTerminalSink{appendCall: func(context.Context, usageevidence.CallUsageRecord) error {
		appends.Add(1)
		return nil
	}}
	stream, _, _ := bf701Stream(t, ex)
	facts := stream.facts.terminalFacts()

	// An invalid sealed record is a real terminal failure and must never be
	// silently acknowledged as a successful closure. The pre-send obligation
	// and the request-level claim stay retryable.
	stream.terminal.billingWorkload = func(context.Context, string) usageevidence.WorkloadIdentity {
		return usageevidence.WorkloadIdentity{Class: usageevidence.WorkloadClass("not-a-valid-class")}
	}
	err := stream.terminal.handoffBillingTurn(context.Background(), facts, sdkterminal.CommandNormalFinish)
	if err == nil {
		t.Fatal("invalid call-closure seal must return a nonnil terminal error")
	}
	if !errors.Is(err, usageevidence.ErrInvalidWorkloadIdentity) {
		t.Fatalf("seal error = %v, want the invalid workload identity", err)
	}
	if got := appends.Load(); got != 0 {
		t.Fatalf("invalid seal appended %d closures, want zero", got)
	}
	if stream.terminal.billingClosureSuccess {
		t.Fatal("invalid seal must not mark the call closure successful")
	}

	stream.terminal.billingWorkload = func(context.Context, string) usageevidence.WorkloadIdentity {
		return usageevidence.WorkloadIdentity{}
	}
	if err := stream.terminal.handoffBillingTurn(context.Background(), facts, sdkterminal.CommandNormalFinish); err != nil {
		t.Fatalf("valid retry after an invalid seal: %v", err)
	}
	if got := appends.Load(); got != 1 || !stream.terminal.billingClosureSuccess {
		t.Fatalf("retry appended=%d success=%v, want one durable closure", appends.Load(), stream.terminal.billingClosureSuccess)
	}
}

func bf701Publication(t *testing.T) {
	t.Parallel()

	// Reuse the deterministic real-stream fixture: the accepted candidate is
	// staged and preflighted, customer settlement is already running, and only
	// then does the caller cancellation close the publication fence. The
	// withdrawal must keep the batch undeliverable but retain the incurred
	// financial work as one failed closure.
	barrier := newPendingLifetimeSettlementBarrier()
	var settleAttempts atomic.Int32
	fixture := newPendingRealStream(t, pendingRealOptions{
		observer: true,
		settleRequestHook: func(ctx context.Context, facts []metering.Fact) error {
			settleAttempts.Add(1)
			return barrier.settle(ctx, facts)
		},
		events: pendingRealFinishEvents(),
	})
	capture := pendingRealInstallBilling(t, fixture)
	pendingRealReceiveLeadingLifecycle(t, fixture.stream)

	callerCtx, cancelCaller := context.WithCancel(context.Background())
	defer cancelCaller()
	recvDone := pendingRealRecvAsyncOn(callerCtx, fixture.stream)
	barrier.awaitEntryOrRecvDone(t, recvDone)
	if fixture.pipe.pendingPreparedSnapshot() == nil {
		t.Fatal("the fixture must hold a prepared candidate before the withdrawal")
	}

	cancelCaller()
	barrier.unblock()
	got := <-recvDone
	if !errors.Is(got.err, errPendingPublicationWithdrawn) {
		t.Fatalf("terminal error = %v, want the publication withdrawal", got.err)
	}
	if got := settleAttempts.Load(); got != 1 {
		t.Fatalf("post-staging withdrawal settlement attempts = %d, want the one already-admitted normal settlement", got)
	}
	if completed := capture.completed(); len(completed) != 0 {
		t.Fatalf("withdrawn publication completed %d closures, want none", len(completed))
	}
	sealed := capture.sealed()
	if len(sealed) != 1 || sealed[0].Outcome != usageevidence.TurnOutcomeFailed {
		t.Fatalf("sealed closure = %+v, want one failed outcome for the unreleased publication", sealed)
	}
	if fixture.pipe.pendingPublicationActive() {
		t.Fatal("a withdrawn publication must stay undeliverable")
	}
	if _, queued := fixture.pipe.pendingPublicationHead(); queued {
		t.Fatal("a withdrawn publication must queue no output")
	}
}

// bf701PublicationStageBlocked exercises the pre-staging publication fence on
// the real pending-preparation seam. The candidate is genuinely prepared and
// claimed, then the deterministic fence withdraws it before staging. The
// settlementBlocked request winner must release its admitted non-money request
// authority exactly once while still handing off one failed closure.
func bf701PublicationStageBlocked(t *testing.T) {
	t.Parallel()

	requestProvider := &settleRecordingRequestProvider{id: "quota"}
	var callAppends atomic.Int32
	var callRecords []usageevidence.CallUsageRecord
	ex := TestExecutor()
	ex.RequestCoordinator = &authoritycoord.RequestCoordinator{Slots: []authoritycoord.RequestSlot{{
		ID: "quota", Class: authoritycoord.PriorityQuotaBudgetRate, Provider: requestProvider, Strength: authority.StrengthRequired,
	}}}
	ex.BillingIdentity = testBillingIdentity()
	ex.TerminalUsageSink = testTerminalSink{appendCall: func(_ context.Context, record usageevidence.CallUsageRecord) error {
		callAppends.Add(1)
		callRecords = append(callRecords, record)
		return nil
	}}

	callID, err := usageevidence.NewBillingCallID()
	if err != nil {
		t.Fatal(err)
	}
	facts := testRecvTurnFacts(recvTurnFacts{
		traceID:                "trace-bf701-stage-blocked",
		aLegID:                 "a-bf701-stage-blocked",
		billingCallID:          callID,
		billingAccountID:       "acct",
		billingCustomerPricing: usageevidence.VersionRef{ID: "pricing:test", Version: "1"},
		billingChargePolicy:    usageevidence.VersionRef{ID: "policy:test", Version: "1"},
		billingIdentityStamped: true,
		secureTurnOK:           true,
		baseline:               pendingDrainFacts().baseline,
	})
	attempt := pendingDrainAttempt(t, "blocked answer")
	p := newResponsePipeline()
	stream := &retryRecvStream{
		facts:            facts,
		responsePipeline: p,
		attempt:          attemptSlot{current: attempt},
	}
	stream = stampStreamIdentity(stream, ex)

	ctx, err := ex.admitRequestAuthorityOnce(context.Background(), "req-bf701-stage-blocked", "a-bf701-stage-blocked", "trace-bf701-stage-blocked", scope.PrincipalScopeView{PrincipalID: scope.Known("acct")})
	if err != nil {
		t.Fatalf("admit request authority: %v", err)
	}
	prep, err := p.preparePendingCompletion(context.Background(), facts, attempt, aipapi.Event{Kind: aipapi.EventResponseFinished}, nil, false)
	if err != nil || prep.prepared == nil {
		t.Fatalf("prepare the private candidate: candidate=%v err=%v", prep.prepared, err)
	}
	blocked := func() bool { return false }
	hooks := finishAuthorityInput{
		expectedPrepared: prep.prepared,
		expectedOrigin:   attempt,
		callerFence:      func() bool { return true },
		publishable:      blocked,
		acceptedNormal: func(cctx context.Context, _ aipapi.Event, _ bool) error {
			return stream.terminal.stagePendingCompletion(cctx, attempt, p, facts.terminalFacts(), pendingPublication{
				prepared:    prep.prepared,
				facts:       facts,
				callerCtx:   context.Background(),
				publishable: blocked,
			})
		},
	}

	_, _, terminalErr := stream.terminal.finalizeResponseFinishedAuthority(ctx, aipapi.Event{Kind: aipapi.EventResponseFinished}, facts.terminalFacts(), attempt, p, hooks)
	if !errors.Is(terminalErr, errPendingPublicationWithdrawn) {
		t.Fatalf("terminal error = %v, want the pre-staging publication withdrawal", terminalErr)
	}
	if settles, releases := requestProvider.settleCalls.Load(), requestProvider.releaseCalls.Load(); settles+releases != 1 {
		t.Fatalf("request authority cleanup settle=%d release=%d, want exactly one", settles, releases)
	} else if settles != 0 || releases != 1 {
		t.Fatalf("uncommitted stage withdrawal settle=%d release=%d, want release", settles, releases)
	}
	if auth := requestAuthorityFrom(ctx); auth != nil {
		if !auth.Released || auth.Settled {
			t.Fatalf("stage withdrawal authority released=%v settled=%v, want released", auth.Released, auth.Settled)
		}
	}
	if got := callAppends.Load(); got != 1 {
		t.Fatalf("failed-closure handoff attempts = %d, want exactly one", got)
	}
	if len(callRecords) != 1 || callRecords[0].Outcome != usageevidence.TurnOutcomeFailed {
		t.Fatalf("handed-off closure = %+v, want one failed outcome", callRecords)
	}
	if p.pendingPublicationActive() {
		t.Fatal("a pre-staging withdrawal must stay undeliverable")
	}
	if _, queued := p.pendingPublicationHead(); queued {
		t.Fatal("a pre-staging withdrawal must queue no output")
	}
}

func bf701Replay(t *testing.T) {
	t.Parallel()

	appendErr := errors.New("bf701 first call-closure append failed")
	var appends atomic.Int32
	var accepted atomic.Int32
	var sealed []usageevidence.CallUsageRecord
	ex := TestExecutor()
	ex.BillingIdentity = testBillingIdentity()
	ex.TerminalUsageSink = testTerminalSink{appendCall: func(_ context.Context, record usageevidence.CallUsageRecord) error {
		appends.Add(1)
		sealed = append(sealed, record)
		if appends.Load() == 1 {
			return appendErr
		}
		accepted.Add(1)
		return nil
	}}
	stream, attempt, ctx := bf701Stream(t, ex)

	err := bf701Finish(ctx, stream, attempt)
	if !errors.Is(err, appendErr) {
		t.Fatalf("terminal error = %v, want the failed first append", err)
	}
	if stream.terminal.billingClosureSuccess {
		t.Fatal("a failed append must leave the call closure retryable")
	}
	if !stream.terminal.requestTerminal().Owner().State().IsTerminal() {
		t.Fatal("the failed append must still surface a visible failed terminal")
	}

	if err := stream.terminal.handoffBillingTurn(context.Background(), stream.facts.terminalFacts(), sdkterminal.CommandNormalFinish); err != nil {
		t.Fatalf("retry call closure: %v", err)
	}
	if err := stream.terminal.handoffBillingTurn(context.Background(), stream.facts.terminalFacts(), sdkterminal.CommandNormalFinish); err != nil {
		t.Fatalf("duplicate replay call closure: %v", err)
	}
	if got := appends.Load(); got != 2 {
		t.Fatalf("append attempts = %d, want the failed attempt plus one retry and no third append", got)
	}
	if got := accepted.Load(); got != 1 {
		t.Fatalf("successful closures = %d, want exactly one financial effect", got)
	}
	if len(sealed) != 2 || sealed[0].Fingerprint == "" || sealed[0].Fingerprint != sealed[1].Fingerprint {
		t.Fatalf("sealed retry identity = %+v, want the same durable closure", sealed)
	}
}

// bf701AttemptFailure drives the real Recv path through paid provider usage and
// a non-money attempt-terminal effect failure (backend Close). The request owner
// must still attempt one attributable failed closure, keep the client finish
// withheld, preserve the earlier finish leg evidence, report both errors and
// never open a second provider attempt.
func bf701AttemptFailure(t *testing.T) {
	t.Parallel()

	st, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	closeErr := errors.New("bf701 backend close failed after paid finish")
	handoffErr := errors.New("bf701 financial handoff unavailable")
	var opens, callAppends, legAppends atomic.Int32
	var callRecords []usageevidence.CallUsageRecord
	var legRecords []usageevidence.CallLegUsageRecord
	requestProvider := &settleRecordingRequestProvider{id: "quota"}
	ex := TestExecutor()
	ex.Store = st
	ex.Bus = hooks.New(hooks.Config{})
	ex.Rand = routing.NewSeededRng(11)
	ex.RequestCoordinator = &authoritycoord.RequestCoordinator{Slots: []authoritycoord.RequestSlot{{
		ID: "quota", Class: authoritycoord.PriorityQuotaBudgetRate, Provider: requestProvider, Strength: authority.StrengthRequired,
	}}}
	ex.BillingIdentity = testBillingIdentity()
	ex.BillingCreditGate = creditGateFunc(func(context.Context, string) error { return nil })
	ex.BillingExposureAdmission = exposureAdmissionFunc(func(_ context.Context, in BillingExposureAdmissionInput) (billingport.CallExposure, error) {
		return billingport.CallExposure{
			AccountID: "acct", CallID: in.CallID,
			PricingRef:      usageevidence.VersionRef{ID: "pricing:test", Version: "1"},
			ChargePolicyRef: usageevidence.VersionRef{ID: "policy:test", Version: "1"},
			Status:          billingport.ExposureOpen,
		}, nil
	})
	ex.TerminalUsageSink = testTerminalSink{
		appendCall: func(_ context.Context, record usageevidence.CallUsageRecord) error {
			callAppends.Add(1)
			callRecords = append(callRecords, record)
			return handoffErr
		},
		appendLeg: func(_ context.Context, record usageevidence.CallLegUsageRecord) error {
			legAppends.Add(1)
			legRecords = append(legRecords, record)
			return nil
		},
	}
	ex.Backends = map[string]execbackend.Backend{
		"backend-bf701": {
			Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
			Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				opens.Add(1)
				return &bf701ClosingStream{
					closeErr: closeErr,
					events: []aipapi.Event{
						{Kind: aipapi.EventResponseStarted},
						{Kind: aipapi.EventMessageStarted},
						{Kind: aipapi.EventTextDelta, Delta: "native paid answer"},
						{
							Kind: aipapi.EventUsageDelta, InputTokens: 3, OutputTokens: 2, TotalTokens: 5,
							UsagePresence: aipapi.UsagePresence{InputTokens: true, OutputTokens: true, TotalTokens: true},
							Accounting: aipapi.UsageAccountingMetadata{
								Plane: aipapi.UsagePlaneProviderBillable, Source: aipapi.UsageSourceProviderReported, Authority: aipapi.UsageAuthorityAuthoritative,
							},
						},
						{Kind: aipapi.EventResponseFinished, FinishReason: "stop"},
					},
				}, nil
			},
		},
	}

	call := &aipapi.Call{
		Route:    aipapi.RouteIntent{Selector: "backend-bf701:model-bf701"},
		Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hi")}}},
	}
	stream, err := ex.Execute(context.Background(), call)
	if err != nil {
		t.Fatalf("execute the paid provider turn: %v", err)
	}
	rs, ok := stream.(*retryRecvStream)
	if !ok {
		t.Fatalf("runtime stream type = %T, want the real retry receive stream", stream)
	}
	if rs.facts.requestAuth == nil {
		t.Fatal("the fixture must admit request authority before the attempt failure")
	}
	collected, err := aipapi.Collect(context.Background(), stream)
	if err == nil {
		t.Fatal("the non-money attempt failure and the financial handoff failure must both be reported")
	}
	if collected.Text.String() != "native paid answer" {
		t.Fatalf("delivered text = %q, want the already-released paid provider output", collected.Text.String())
	}
	if collected.FinishReceived {
		t.Fatal("a failed attempt terminal must not release the finish")
	}
	if got := opens.Load(); got != 1 {
		t.Fatalf("provider opens = %d, want one paid execution and no retry", got)
	}
	settles, releases := requestProvider.settleCalls.Load(), requestProvider.releaseCalls.Load()
	if settles+releases != 1 {
		t.Fatalf("request authority cleanup settle=%d release=%d, want exactly one", settles, releases)
	}
	if rs.terminal.committed() && (settles != 1 || releases != 0) {
		t.Fatalf("committed attempt cleanup settle=%d release=%d, want settle", settles, releases)
	}
	if !rs.terminal.committed() && (settles != 0 || releases != 1) {
		t.Fatalf("uncommitted attempt cleanup settle=%d release=%d, want release", settles, releases)
	}
	if got := legAppends.Load(); got != 1 {
		t.Fatalf("finish leg appends = %d, want the earlier paid leg evidence retained", got)
	}
	if len(legRecords) != 1 || legRecords[0].Outcome != usageevidence.LegOutcomeWinner || legRecords[0].BLegID == "" {
		t.Fatalf("retained finish leg = %+v, want one winner B-leg with identity", legRecords)
	}
	if got := callAppends.Load(); got != 1 {
		t.Fatalf("failed-closure handoff attempts = %d, want exactly one", got)
	}
	if len(callRecords) != 1 || callRecords[0].Outcome != usageevidence.TurnOutcomeFailed {
		t.Fatalf("handed-off closure = %+v, want one failed outcome, never completed evidence", callRecords)
	}
	if !errors.Is(err, closeErr) {
		t.Fatalf("terminal error = %v, want the original non-money attempt failure", err)
	}
	if !errors.Is(err, handoffErr) {
		t.Fatalf("terminal error = %v, want the attributable failed-closure handoff error", err)
	}
}

// bf701AttemptFailureLeg checks the same failed-closure repair for the strict
// leg append path. A plain failure must leave the request terminal failed; a
// durable-pending fallback must remain pending. Neither may invent a completed
// call closure.
func bf701AttemptFailureLeg(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		legErr    error
		wantState sdkterminal.State
	}{
		{name: "strict", legErr: errors.New("bf701 strict leg append failed"), wantState: sdkterminal.StateFailed},
		{name: "pending", legErr: terminalworkapp.ErrDurablePending, wantState: sdkterminal.StateWorkPending},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
			if err != nil {
				t.Fatal(err)
			}
			var opens, callAppends atomic.Int32
			var callRecords []usageevidence.CallUsageRecord
			requestProvider := &settleRecordingRequestProvider{id: "quota"}
			ex := TestExecutor()
			ex.Store = st
			ex.Bus = hooks.New(hooks.Config{})
			ex.Rand = routing.NewSeededRng(13)
			ex.RequestCoordinator = &authoritycoord.RequestCoordinator{Slots: []authoritycoord.RequestSlot{{
				ID: "quota", Class: authoritycoord.PriorityQuotaBudgetRate, Provider: requestProvider, Strength: authority.StrengthRequired,
			}}}
			ex.BillingIdentity = testBillingIdentity()
			ex.BillingCreditGate = creditGateFunc(func(context.Context, string) error { return nil })
			ex.BillingExposureAdmission = exposureAdmissionFunc(func(_ context.Context, in BillingExposureAdmissionInput) (billingport.CallExposure, error) {
				return billingport.CallExposure{
					AccountID: "acct", CallID: in.CallID,
					PricingRef:      usageevidence.VersionRef{ID: "pricing:test", Version: "1"},
					ChargePolicyRef: usageevidence.VersionRef{ID: "policy:test", Version: "1"},
					Status:          billingport.ExposureOpen,
				}, nil
			})
			ex.TerminalUsageSink = testTerminalSink{
				appendCall: func(_ context.Context, record usageevidence.CallUsageRecord) error {
					callAppends.Add(1)
					callRecords = append(callRecords, record)
					return nil
				},
				appendLeg: func(context.Context, usageevidence.CallLegUsageRecord) error {
					return tc.legErr
				},
			}
			ex.Backends = map[string]execbackend.Backend{
				"backend-bf701": {
					Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
					Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
						opens.Add(1)
						return aipapi.NewFixedEventStream([]aipapi.Event{
							{Kind: aipapi.EventResponseStarted},
							{Kind: aipapi.EventMessageStarted},
							{
								Kind: aipapi.EventUsageDelta, InputTokens: 3, OutputTokens: 2, TotalTokens: 5,
								UsagePresence: aipapi.UsagePresence{InputTokens: true, OutputTokens: true, TotalTokens: true},
								Accounting: aipapi.UsageAccountingMetadata{
									Plane: aipapi.UsagePlaneProviderBillable, Source: aipapi.UsageSourceProviderReported, Authority: aipapi.UsageAuthorityAuthoritative,
								},
							},
							{Kind: aipapi.EventResponseFinished, FinishReason: "stop"},
						}), nil
					},
				},
			}

			call := &aipapi.Call{
				Route:    aipapi.RouteIntent{Selector: "backend-bf701:model-bf701"},
				Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hi")}}},
			}
			stream, err := ex.Execute(context.Background(), call)
			if err != nil {
				t.Fatalf("execute the paid provider turn: %v", err)
			}
			rs, ok := stream.(*retryRecvStream)
			if !ok {
				t.Fatalf("runtime stream type = %T, want the real retry receive stream", stream)
			}
			collected, err := aipapi.Collect(context.Background(), stream)
			if err == nil {
				t.Fatal("the strict leg failure must be surfaced")
			}
			if !errors.Is(err, tc.legErr) {
				t.Fatalf("terminal error = %v, want the strict leg failure", err)
			}
			if collected.FinishReceived {
				t.Fatal("a failed strict leg append must not release the finish")
			}
			if got := opens.Load(); got != 1 {
				t.Fatalf("provider opens = %d, want one and no retry", got)
			}
			if rs.facts.requestAuth == nil {
				t.Fatal("the fixture must admit request authority before the strict leg failure")
			}
			settles, releases := requestProvider.settleCalls.Load(), requestProvider.releaseCalls.Load()
			if tc.wantState == sdkterminal.StateWorkPending {
				if settles+releases != 0 {
					t.Fatalf("durable-pending cleanup settle=%d release=%d, want neither", settles, releases)
				}
				if rs.facts.requestAuth.Settled || rs.facts.requestAuth.Released {
					t.Fatalf("durable-pending authority settled=%v released=%v, want unresolved", rs.facts.requestAuth.Settled, rs.facts.requestAuth.Released)
				}
			} else {
				if settles+releases != 1 {
					t.Fatalf("request authority cleanup settle=%d release=%d, want exactly one", settles, releases)
				}
				if rs.terminal.committed() && (settles != 1 || releases != 0) {
					t.Fatalf("committed leg failure cleanup settle=%d release=%d, want settle", settles, releases)
				}
				if !rs.terminal.committed() && (settles != 0 || releases != 1) {
					t.Fatalf("uncommitted leg failure cleanup settle=%d release=%d, want release", settles, releases)
				}
			}
			if got := callAppends.Load(); got != 1 {
				t.Fatalf("failed-closure handoff attempts = %d, want exactly one", got)
			}
			if len(callRecords) != 1 || callRecords[0].Outcome != usageevidence.TurnOutcomeFailed {
				t.Fatalf("handed-off closure = %+v, want one failed outcome, never completed evidence", callRecords)
			}
			if state := rs.terminal.requestTerminal().Owner().State(); state != tc.wantState {
				t.Fatalf("request terminal state = %s, want %s", state, tc.wantState)
			}
		})
	}
}
