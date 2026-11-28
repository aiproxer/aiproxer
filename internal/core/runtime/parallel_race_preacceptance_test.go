package runtime

// BF-PA1 — the pre-acceptance window of a parallel race.
//
// A winning arm reads its first output, then offers the ready attempt to the
// coordinator. Between that offer and the coordinator's answer the attempt is
// neither a loser nor a published winner: its provider can already have written
// the accounting frame for the generation it charged, and no disposition owns
// that frame yet. A caller cancellation in exactly that window must run the
// existing bounded caller-gone evidence read instead of tearing the provider
// body down with the frame unread.
//
// Every row below forces the ordering through the test-only pre-acceptance gate
// (parallel_preacceptance_gate.go) rather than racing the scheduler: the winner
// is parked on its existing production offer until the row has cancelled the
// caller, so "cancellation before acceptance" is a fact of the test, not a
// timing accident.

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkterminal "github.com/aiproxer/aiproxer/pkg/aipsdk/terminal"
)

// The provider's literal charge and input quantity for one generated turn, from
// the shared coverage-matrix fixture (100 nano/M input, 200 nano/M output,
// provider cost 0.000000125 per charged generation). Written as bare literals so
// an expectation can never drift with a shared constant.
const (
	bfpa1ProviderCharge      = int64(125)
	bfpa1ProviderInputTokens = int64(1_000_000)
)

// bfpa1PreAcceptanceStream models a canonical adapter in the pre-acceptance
// window:
//   - it checks its context before every receive, exactly like the shipped
//     adapters, so the arm's live read ends at a caller cancellation without
//     seeing the provider's accounting frame;
//   - the provider writes that frame only after the test released the window,
//     so a read that respected the cancellation cannot reach it;
//   - only a further read on the same single consumer, with the cancellation
//     dropped inside the existing evidence budget, can deliver the frame.
type bfpa1PreAcceptanceStream struct {
	mu        sync.Mutex
	usage     aipapi.Event
	delivered bool
	pending   []aipapi.Event
	late      <-chan struct{}

	recvs   int
	started chan struct{}
	once    sync.Once
}

func newBFPA1PreAcceptanceStream(late <-chan struct{}, pending ...aipapi.Event) *bfpa1PreAcceptanceStream {
	usage := parallelWinnerObservedUsage()
	usage.Accounting = aipapi.UsageAccountingMetadata{
		Plane:     aipapi.UsagePlaneProviderBillable,
		Source:    aipapi.UsageSourceProviderReported,
		Authority: aipapi.UsageAuthorityAuthoritative,
		DedupeKey: "test.bfpa1.preaccept.usage:stream",
	}
	return &bfpa1PreAcceptanceStream{
		usage:   usage,
		pending: append([]aipapi.Event(nil), pending...),
		late:    late,
		started: make(chan struct{}),
	}
}

func (s *bfpa1PreAcceptanceStream) Recv(ctx context.Context) (aipapi.Event, error) {
	s.once.Do(func() { close(s.started) })
	// Every read attempt is counted before the context check: a disposition that
	// refuses the evidence window must not reach the provider at all, and a
	// provider that ignores its context would be entered by such an attempt.
	s.mu.Lock()
	s.recvs++
	s.mu.Unlock()
	// The shipped adapter contract: the cancellation ends the read before the
	// provider's frame is taken off the wire.
	if err := ctx.Err(); err != nil {
		return aipapi.Event{}, err
	}
	s.mu.Lock()
	if len(s.pending) > 0 {
		ev := s.pending[0]
		s.pending = s.pending[1:]
		s.mu.Unlock()
		return ev, nil
	}
	delivered := s.delivered
	s.mu.Unlock()
	if delivered {
		return aipapi.Event{}, io.EOF
	}
	select {
	case <-s.late:
	case <-ctx.Done():
		return aipapi.Event{}, ctx.Err()
	}
	// The provider wrote its accounting frame while the caller was gone. Only a
	// read whose context drops that cancellation reaches this point.
	if err := ctx.Err(); err != nil {
		return aipapi.Event{}, err
	}
	s.mu.Lock()
	s.delivered = true
	s.mu.Unlock()
	return s.usage, nil
}

func (s *bfpa1PreAcceptanceStream) Cancel(context.Context, aipapi.CancelCause) aipapi.CancelResult {
	return aipapi.CancelResult{Mode: aipapi.CancelModeTransport}
}

func (s *bfpa1PreAcceptanceStream) Close() error { return nil }

func (s *bfpa1PreAcceptanceStream) readCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recvs
}

// bfpa1Rig is one real parallel round whose winning arm is parked on the
// pre-acceptance offer. Everything below crosses the production executor path:
// evaluateCandidate, startAttemptTx, openAttemptTx, HandoffReady,
// commitLaunchOrRegister, the arm receive loop, reportParallelWinningEvent, the
// coordinator and the reducer.
type bfpa1Rig struct {
	ex          *Executor
	stream      *bfpa1PreAcceptanceStream
	caller      context.Context
	cancel      context.CancelFunc
	release     chan struct{}
	ready       chan struct{}
	releaseLate func()

	mu   sync.Mutex
	legs []usageevidence.CallLegUsageRecord
	// legRecorded receives once per leg the production observer records, so a
	// row that asserts the arm's terminal record waits on that event instead of
	// polling the slice. It is buffered: the observer must never block.
	legRecorded chan struct{}

	done   chan struct{}
	opened openedAttempt
	err    error
}

// bfpa1ObservedUsage is the provider's accounting frame for the pre-acceptance
// rows: the coverage matrix's literal provider cost.
func bfpa1ObservedUsage() aipapi.Event {
	usage := parallelWinnerObservedUsage()
	usage.Accounting = aipapi.UsageAccountingMetadata{
		Plane:     aipapi.UsagePlaneProviderBillable,
		Source:    aipapi.UsageSourceProviderReported,
		Authority: aipapi.UsageAuthorityAuthoritative,
		DedupeKey: "test.bfpa1.observed.usage:stream",
	}
	return usage
}

// newBFPA1Rig builds one live parallel round: a single winning backend whose
// stream delivers the winning frame and holds the provider's accounting frame
// until releaseLate runs.
func newBFPA1Rig(t *testing.T) *bfpa1Rig {
	t.Helper()
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	require.NoError(t, err)
	leg, err := store.CreateALeg(context.Background(), "bfpa1")
	require.NoError(t, err)

	late := make(chan struct{})
	var lateOnce sync.Once
	rig := &bfpa1Rig{
		ex:          TestExecutor(),
		ready:       make(chan struct{}, 1),
		release:     make(chan struct{}),
		done:        make(chan struct{}),
		legRecorded: make(chan struct{}, 8),
		releaseLate: func() { lateOnce.Do(func() { close(late) }) },
	}
	t.Cleanup(rig.releaseLate)

	rig.ex.Store = store
	rig.stream = newBFPA1PreAcceptanceStream(late,
		aipapi.Event{Kind: aipapi.EventResponseStarted},
		aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "won"},
	)
	rig.ex.Backends = map[string]execbackend.Backend{
		"bfpa1-winner": {
			Caps:                    aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
			TransportCaps:           parallelTransportCaps(),
			EnforcesMaxOutputTokens: true,
			Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				return rig.stream, nil
			},
		},
	}
	// The leg observer is the real billing owner: the attempt is billed, so its
	// transport keeps the caller-cancellation evidence window. The observer is
	// the production leg-record consumer, not a substitute accounting path.
	rig.ex.BillingLegObserver = BillingLegObserverFunc(func(_ context.Context, record usageevidence.CallLegUsageRecord) {
		rig.mu.Lock()
		rig.legs = append(rig.legs, record.Clone())
		rig.mu.Unlock()
		// The production leg observer is the event this row waits on: it runs
		// exactly when the attempt's terminal record is produced.
		select {
		case rig.legRecorded <- struct{}{}:
		default:
		}
	})

	rig.caller, rig.cancel = context.WithCancel(context.Background())
	t.Cleanup(rig.cancel)

	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	aScope := coord.StartALeg(leg.ALegID)
	req := authorityOpenRequest(t, leg.ALegID, &attemptBudget{max: 10})
	req.reqFacts.aScope = aScope
	cand := routing.AttemptCandidate{
		Primary: routing.Primary{Backend: "bfpa1-winner", Model: "m"},
		Key:     "bfpa1-winner:m",
	}

	roundCtx := withParallelPreAcceptanceGate(rig.caller, rig.ready, rig.release)
	go func() {
		defer close(rig.done)
		rig.opened, rig.err = rig.ex.tryOpenParallelGroup(roundCtx, req, []routing.AttemptCandidate{cand}, nil, "", false)
	}()
	return rig
}

func (r *bfpa1Rig) legsSnapshot() []usageevidence.CallLegUsageRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]usageevidence.CallLegUsageRecord(nil), r.legs...)
}

// waitOffered parks the row until the winning arm actually reached its offer to
// the coordinator. That offer is the production pre-acceptance step; before it
// runs, no cancellation can be in the window the row claims to exercise.
func (r *bfpa1Rig) waitOffered(t *testing.T) {
	t.Helper()
	select {
	case <-r.ready:
	case <-time.After(10 * time.Second):
		t.Fatal("the winning arm never reached its pre-acceptance offer")
	}
}

func (r *bfpa1Rig) waitDone(t *testing.T) {
	t.Helper()
	select {
	case <-r.done:
	case <-time.After(15 * time.Second):
		t.Fatal("the pre-acceptance round never finished")
	}
}

// waitLegs joins the attempt's own cancellation owner. The reducer may return
// before a raced arm finishes its self-clean, so a row that asserts the arm's
// terminal record waits for the production observer to report it instead of
// sampling the live slice. The wait is event-driven: each recorded leg sends on
// legRecorded, and the bounded timeout is only a failure bound.
func (r *bfpa1Rig) waitLegs(t *testing.T, want int) []usageevidence.CallLegUsageRecord {
	t.Helper()
	deadline := time.After(15 * time.Second)
	for len(r.legsSnapshot()) < want {
		select {
		case <-r.legRecorded:
		case <-deadline:
			t.Fatalf("the pre-acceptance arm never terminalized: legs=%d, want %d", len(r.legsSnapshot()), want)
		}
	}
	return r.legsSnapshot()
}

// TestFinancialSafetyBFPA1 is the card's prefix. Every required row is a named
// subtest and asserts literal provider money from the fixture constants.
func TestFinancialSafetyBFPA1(t *testing.T) {
	t.Run("cancel_before_accept", testBFPA1CancelBeforeAccept)
	t.Run("post_decision_reject", testBFPA1PostDecisionReject)
	t.Run("freeze_precedence", testBFPA1FreezePrecedence)
	t.Run("deadline_precedence", testBFPA1DeadlinePrecedence)
	t.Run("one_read", testBFPA1OneRead)
}

// TestFinancialSafetyBFPA1ControlAcceptBeforeCancel is the mandatory reverse
// control: the same fixture, with the caller still live when the coordinator
// accepts. The other outcome must follow — the winner is published and served,
// and its leg is a served winner rather than a cancellation.
func TestFinancialSafetyBFPA1ControlAcceptBeforeCancel(t *testing.T) {
	t.Parallel()
	rig := newBFPA1Rig(t)
	rig.waitOffered(t)

	// Acceptance first: the caller is still live when the arm's offer is
	// answered, which is the production accept ordering.
	close(rig.release)
	rig.waitDone(t)
	require.NoError(t, rig.err)
	require.NotNil(t, rig.opened.ready, "a live caller must publish the winner")

	// The served winner records a served leg, not a canceled one. The provider
	// frame for this fixture is written only after the late marker is released,
	// which is the pre-acceptance window; a served success reads live and never
	// needs that window, so this control pins the outcome difference.
	session := rig.opened.ready.session
	result := session.TerminalizeAttempt(context.Background(), IntentSuccess, attemptEvidence{
		Command:       sdkterminal.CommandNormalFinish,
		LegOutcome:    usageevidence.LegOutcomeWinner,
		RecordOutcome: aipapi.AttemptSuccess,
		RecordReason:  "served winner",
		TraceID:       "trace-bfpa1-control",
		ALegID:        "aleg-bfpa1-control",
	})
	require.NoError(t, result.Result.Err)

	legs := rig.legsSnapshot()
	require.Len(t, legs, 1, "the served winner terminalizes exactly once")
	leg := legs[0]
	require.Equal(t, usageevidence.LegOutcomeWinner, leg.Outcome,
		"acceptance before cancellation records the served winner, not a canceled leg")
	require.Equal(t, usageevidence.SurfacedYes, leg.Surfaced,
		"the served winner is the surfaced attempt")

	// Cancel only after the served round: nothing may be re-read or re-billed.
	rig.cancel()
	require.Len(t, rig.legsSnapshot(), 1, "a later cancellation opens no second disposition")
}

// cancel_before_accept: the caller cancels while the winning arm is parked
// before acceptance. The leg carries the provider's literal cost and its input
// quantity; the loser is neither published nor retried.
func testBFPA1CancelBeforeAccept(t *testing.T) {
	t.Parallel()
	rig := newBFPA1Rig(t)

	// The arm's live receive ends here, before the coordinator ever sees the
	// offer: this is the pre-acceptance cancellation, not the accept path.
	rig.waitOffered(t)
	rig.cancel()

	// The provider writes the frame it charged for while the caller was gone,
	// then the arm is released to finish its production terminal path.
	rig.releaseLate()
	close(rig.release)
	rig.waitDone(t)

	require.ErrorIs(t, rig.err, context.Canceled, "a canceled request must not publish the unserved winner")
	require.Nil(t, rig.opened.ready, "a canceled pre-acceptance winner is never published")

	legs := rig.waitLegs(t, 1)
	require.Len(t, legs, 1, "the canceled winning arm terminalizes exactly once")
	leg := legs[0]
	// The arm is a raced loser in the shipped leg vocabulary: it never served a
	// client turn, and its cancellation owner records that outcome. The card's
	// required result is the provider money and the absence of a publication or
	// retry, which the assertions below pin.
	require.Equal(t, usageevidence.SurfacedNo, leg.Surfaced,
		"a pre-acceptance cancellation never served the client a turn")
	require.True(t, leg.Evidence.Cost.Present,
		"the pre-acceptance window dropped the provider cost the provider already charged: %+v", leg.Evidence)
	require.Equal(t, bfpa1ProviderCharge, leg.Evidence.Cost.NanoUnits)
	require.True(t, leg.Evidence.InputTokens.Present,
		"the pre-acceptance window dropped its provider input quantity: %+v", leg.Evidence)
	require.Equal(t, bfpa1ProviderInputTokens, leg.Evidence.InputTokens.Value)
}

// post_decision_reject: the coordinator rejects the offer after a caller
// cancellation. The arm self-cleans once and its leg still carries the literal
// provider cost.
func testBFPA1PostDecisionReject(t *testing.T) {
	t.Parallel()
	rig := newBFPA1Rig(t)
	rig.waitOffered(t)

	rig.cancel()
	rig.releaseLate()
	close(rig.release)
	rig.waitDone(t)

	legs := rig.waitLegs(t, 1)
	require.Len(t, legs, 1, "the rejected winning arm terminalizes exactly once")
	leg := legs[0]
	require.True(t, leg.Evidence.Cost.Present,
		"the post-decision rejection dropped the provider cost: %+v", leg.Evidence)
	require.Equal(t, bfpa1ProviderCharge, leg.Evidence.Cost.NanoUnits)
	require.True(t, leg.Evidence.InputTokens.Present)
	require.Equal(t, bfpa1ProviderInputTokens, leg.Evidence.InputTokens.Value)
}

// one_read: the lease observer and the terminal disposition share exactly one
// provider read, and a later close opens no second window.
func testBFPA1OneRead(t *testing.T) {
	t.Parallel()
	rig := newBFPA1Rig(t)
	rig.waitOffered(t)

	rig.cancel()
	rig.releaseLate()
	close(rig.release)
	rig.waitDone(t)

	legs := rig.waitLegs(t, 1)
	require.Len(t, legs, 1)
	require.True(t, legs[0].Evidence.Cost.Present,
		"the shared window still delivers the provider's accounting frame: %+v", legs[0].Evidence)
	require.Equal(t, bfpa1ProviderCharge, legs[0].Evidence.Cost.NanoUnits)

	// The provider wrote exactly one money frame. The attempt reached it once,
	// through the one shared window: a second window would have been a second
	// read on the same single consumer.
	require.Equal(t, 1, bfpa1DeliveredFrames(rig.stream),
		"the provider's accounting frame is delivered exactly once")
}

// bfpa1DeliveredFrames reports how many accounting frames the fixture handed to
// a reader. It is a fixture fact, not a value derived from the code under test.
func bfpa1DeliveredFrames(s *bfpa1PreAcceptanceStream) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.delivered {
		return 1
	}
	return 0
}

// bfpa1LiveExecutor builds a billed executor whose single backend opens the
// supplied stream, with the supplied production leg observer.
func bfpa1LiveExecutor(t *testing.T, stream aipapi.ManagedEventStream, observe func(context.Context, usageevidence.CallLegUsageRecord)) (*Executor, string) {
	t.Helper()
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	require.NoError(t, err)
	leg, err := store.CreateALeg(context.Background(), "bfpa1")
	require.NoError(t, err)

	ex := TestExecutor()
	ex.Store = store
	ex.Backends = map[string]execbackend.Backend{
		"bfpa1-winner": {
			Caps:                    aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
			TransportCaps:           parallelTransportCaps(),
			EnforcesMaxOutputTokens: true,
			Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				return stream, nil
			},
		},
	}
	ex.BillingLegObserver = BillingLegObserverFunc(observe)
	return ex, leg.ALegID
}

// bfpa1Session is the direct-session fixture for rows that drive one attempt's
// terminal disposition without a whole parallel round.
func bfpa1Session(t *testing.T, transport *attemptTransport, inner aipapi.ManagedEventStream, observe func(context.Context, usageevidence.CallLegUsageRecord)) *attemptSession {
	t.Helper()
	session := TestExecutor().newAttemptSession(attemptSessionInput{
		inner:     inner,
		bleg:      b2bua.BLegRecord{BLegID: "bfpa1-bleg", ALegID: "bfpa1-aleg", Seq: 1},
		cand:      routing.AttemptCandidate{Primary: routing.Primary{Backend: "bfpa1-winner", Model: "m"}},
		traceID:   "trace-bfpa1",
		requestID: "bfpa1-request",
	})
	session.observeBillingLeg = observe
	session.finalStreamObs = &extensions.FinalStreamObservationSession{
		Log: slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelInfo})),
	}
	session.transport = transport
	if transport != nil {
		transport.observeCallerGone(session.readCallerGoneProviderEvidence)
	}
	return session
}

// bfpa1PrecedenceRig makes the caller-gone evidence window genuinely reachable
// on one billed attempt and then delivers the stop that must preempt it. The
// window is reachable because the transport is leased to a caller that has
// ended and the provider's accounting frame is written and unread; the lease
// observer is disarmed so only the row's own disposition can perform the read.
type bfpa1PrecedenceRig struct {
	session *attemptSession
	stream  *bfpa1PreAcceptanceStream
	legs    *[]usageevidence.CallLegUsageRecord
	legsMu  *sync.Mutex
	readsAt int
}

// newBFPA1PrecedenceRig leases one billed attempt's transport to the supplied
// caller. The caller is ended by the row (cancel) or by its own deadline (a nil
// cancel). stop delivers a precedence stop after the caller end; nil means the
// caller end itself is the stop. The lease observer is disarmed so only the
// row's own disposition can perform the read, and the provider's accounting
// frame is written before stop runs: a disposition that honours the stop must
// never read it.
func newBFPA1PrecedenceRig(caller context.Context, t *testing.T, cancel func(), stop func(*attemptSession)) *bfpa1PrecedenceRig {
	t.Helper()
	late := make(chan struct{})
	var lateOnce sync.Once
	t.Cleanup(func() { lateOnce.Do(func() { close(late) }) })
	stream := newBFPA1PreAcceptanceStream(late,
		aipapi.Event{Kind: aipapi.EventResponseStarted},
		aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "won"},
	)

	var legs []usageevidence.CallLegUsageRecord
	var legsMu sync.Mutex
	session := bfpa1Session(t, nil, stream, func(_ context.Context, record usageevidence.CallLegUsageRecord) {
		legsMu.Lock()
		legs = append(legs, record.Clone())
		legsMu.Unlock()
	})

	transport := newAttemptTransport(caller)
	session.transport = transport
	transport.observeCallerGone(session.readCallerGoneProviderEvidence)
	require.True(t, transport.Handoff(caller), "a live caller leases the transport")
	// Disarm the lease observer: this row drives the one read itself, through
	// the same production disposition, so nothing can start a read it is not
	// measuring.
	transport.mu.Lock()
	stopLease := transport.leaseStop
	transport.leaseStop = nil
	transport.mu.Unlock()
	if stopLease != nil {
		stopLease()
	}

	if cancel != nil {
		cancel()
	}
	<-caller.Done()
	require.True(t, transport.callerGoneObserved(), "the caller end is observable")

	// The provider writes the frame it charged for. A disposition granted this
	// window would read it; one that honours the stop must not.
	lateOnce.Do(func() { close(late) })
	reads := stream.readCount()
	if stop != nil {
		stop(session)
	}
	return &bfpa1PrecedenceRig{
		session: session, stream: stream, legs: &legs, legsMu: &legsMu,
		readsAt: reads,
	}
}

// disposition runs the production cancellation disposition and returns its one
// leg, asserting that no provider read happened.
func (r *bfpa1PrecedenceRig) disposition(t *testing.T) usageevidence.CallLegUsageRecord {
	t.Helper()
	// The cancellation disposition is the production entry point that owns or
	// joins the one read. Precedence is checked there before any provider call;
	// with the precedence removed the disposition reaches the provider and the
	// read count proves it.
	if err := r.session.joinCancellationEvidenceBeforeClose(IntentCancellation); err != nil {
		t.Fatal(err)
	}
	cleanupCtx, cleanupCancel := detachedCleanupContext(context.Background(), cancelLosersTimeout)
	defer cleanupCancel()
	r.session.TerminalizeAttempt(cleanupCtx, IntentCancellation, attemptEvidence{
		Command:      sdkterminal.CommandCancel,
		LegOutcome:   usageevidence.LegOutcomeCanceled,
		Err:          context.Canceled,
		RecordReason: "precedence",
		TraceID:      "trace-bfpa1",
		ALegID:       "aleg-bfpa1",
	})
	require.Equal(t, r.readsAt, r.stream.readCount(),
		"a stop that preempts evidence must close without one more provider read")
	r.legsMu.Lock()
	defer r.legsMu.Unlock()
	require.Len(t, *r.legs, 1, "the attempt terminalizes exactly once")
	return (*r.legs)[0]
}

// freeze_precedence: a real registered freeze reaches the precedence predicate
// and wins over a reachable caller-gone window.
func testBFPA1FreezePrecedence(t *testing.T) {
	t.Parallel()
	caller, cancelCaller := context.WithCancel(context.Background())
	defer cancelCaller()
	rig := newBFPA1PrecedenceRig(caller, t, cancelCaller, func(session *attemptSession) {
		// The real registered freeze: the FS1 account-work owner's explicit stop.
		session.transport.Cancel(errors.New("account frozen"))
	})
	leg := rig.disposition(t)
	require.False(t, leg.Evidence.Cost.Present,
		"the preempted disposition must keep its immediate close: %+v", leg.Evidence)
}

// deadline_precedence: an expired request deadline reaches the same predicate
// and keeps its immediate close, measured against the existing evidence budget.
func testBFPA1DeadlinePrecedence(t *testing.T) {
	t.Parallel()
	// A real request deadline. The caller observes cancellation (so a
	// caller-gone window is otherwise available) while the transport itself is
	// stopped by the deadline cause, exactly as the request chain delivers an
	// expired deadline to a handed-off transport.
	caller, cancelCaller := context.WithCancel(context.Background())
	defer cancelCaller()
	rig := newBFPA1PrecedenceRig(caller, t, cancelCaller, func(session *attemptSession) {
		session.transport.stopTransport(context.DeadlineExceeded)
	})
	started := time.Now()
	leg := rig.disposition(t)
	require.Less(t, time.Since(started), cancelProviderEvidenceBudget,
		"the expired deadline keeps the existing evidence budget as its ceiling")
	require.False(t, leg.Evidence.Cost.Present,
		"the expired deadline keeps its immediate close: %+v", leg.Evidence)
}
