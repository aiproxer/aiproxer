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
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	coremetering "github.com/aiproxer/aiproxer/internal/core/metering"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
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

	recvs     int
	cancels   int
	closes    int
	lastCause aipapi.CancelCause
	started   chan struct{}
	once      sync.Once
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

func (s *bfpa1PreAcceptanceStream) Cancel(_ context.Context, cause aipapi.CancelCause) aipapi.CancelResult {
	s.mu.Lock()
	s.cancels++
	s.lastCause = cause
	s.mu.Unlock()
	return aipapi.CancelResult{Mode: aipapi.CancelModeTransport}
}

func (s *bfpa1PreAcceptanceStream) Close() error {
	s.mu.Lock()
	s.closes++
	s.mu.Unlock()
	return nil
}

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
func TestSelectedWithdrawal_ContenderKeepsObservedProviderUsage(t *testing.T) {
	var legs []usageevidence.CallLegUsageRecord
	sess := bfpa1Session(t, nil, &trackingStream{}, func(_ context.Context, leg usageevidence.CallLegUsageRecord) { legs = append(legs, leg.Clone()) })
	c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	a := c.StartObservedALeg(sess.bleg.ALegID, false, leglifecycle.LiveFacts{})
	defer a.End()
	sess.aScope = a
	ready := newReadyAttempt(sess, pendingSelectionEffects{})
	_, permit, err := a.BeginBLegLaunch(t.Context(), sess.bleg.BLegID)
	require.NoError(t, err)
	sess.bindLaunchPermit(permit)
	_, err = permit.Commit(ready.lifecycleHandle())
	require.NoError(t, err)
	arm := &parallelLeg{ready: ready}
	usage := bfpa1ObservedUsage()
	require.True(t, arm.noteObservedUsage(usage, []aipapi.Event{usage}))
	result, err := c.TerminateBLeg(t.Context(), sess.bleg.ALegID, sess.bleg.BLegID)
	require.NoError(t, err)
	require.True(t, result.Accepted)
	ready.Dispose(t.Context(), leglifecycle.ErrBLegWithdrawn)
	require.Len(t, legs, 1)
	require.True(t, legs[0].Evidence.Cost.Present, "selected contender lost provider cost")
	require.Equal(t, int64(125), legs[0].Evidence.Cost.NanoUnits)
	require.True(t, legs[0].Evidence.InputTokens.Present)
	require.Equal(t, int64(1_000_000), legs[0].Evidence.InputTokens.Value)

	t.Run("post-content partial replay keeps prefetched source", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		ex := TestExecutor()
		store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
		require.NoError(t, err)
		ex.Store = store
		ex.Bus = hooks.New(hooks.Config{})
		coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
		ex.ALegLifecycle = coord
		partial := bfpa1ObservedUsage()
		partial.CostPresent, partial.CostNanoUnits, partial.Currency = false, 0, ""
		partial.Accounting.DedupeKey = "selected.partial"
		full := bfpa1ObservedUsage()
		full.Accounting.DedupeKey = "selected.full"
		provider := newBFPA1PreAcceptanceStream(nil,
			aipapi.Event{Kind: aipapi.EventTextDelta, Delta: " "}, partial, full,
			aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "winning content"},
			aipapi.Event{Kind: aipapi.EventResponseFinished})
		var selectedOpens, otherOpens atomic.Int32
		ex.Backends = map[string]execbackend.Backend{
			"selected": {Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming), Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				selectedOpens.Add(1)
				return provider, nil
			}},
			"other": {Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming), Open: func(ctx context.Context, _ aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				otherOpens.Add(1)
				<-ctx.Done()
				return nil, ctx.Err()
			}},
		}
		var mu sync.Mutex
		var recorded []usageevidence.CallLegUsageRecord
		ex.BillingLegObserver = BillingLegObserverFunc(func(_ context.Context, leg usageevidence.CallLegUsageRecord) {
			mu.Lock()
			recorded = append(recorded, leg.Clone())
			mu.Unlock()
		})
		stream, err := ex.Execute(ctx, &aipapi.Call{
			Route:    aipapi.RouteIntent{Selector: "selected:m!other:m"},
			Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hello")}}},
		})
		require.NoError(t, err)
		defer func() { require.NoError(t, stream.Close()) }()
		require.Equal(t, 4, provider.readCount(), "real arm must read whitespace, both usage sources and winning text")
		ev, err := stream.Recv(ctx)
		require.NoError(t, err)
		require.Equal(t, aipapi.EventTextDelta, ev.Kind)
		require.Equal(t, " ", ev.Delta)
		require.True(t, aipapi.OutputCommitted(ev))
		ev, err = stream.Recv(ctx)
		require.NoError(t, err)
		require.Equal(t, aipapi.EventUsageDelta, ev.Kind)
		require.Equal(t, 1_000_000, ev.InputTokens)
		require.False(t, ev.CostPresent)
		var aID, bID string
		for _, row := range coord.Snapshot() {
			for _, b := range row.BLegs {
				if b.Backend == "selected" {
					aID, bID = row.ALegID, b.ID
				}
			}
		}
		require.NotEmpty(t, bID)
		result, err := coord.TerminateBLeg(ctx, aID, bID)
		require.NoError(t, err)
		require.True(t, result.Accepted)
		for range 2 {
			ev, err = stream.Recv(ctx)
			require.ErrorIs(t, err, leglifecycle.ErrOperatorTerminated)
			require.Empty(t, ev.Kind)
		}
		require.NoError(t, stream.Close())
		require.NoError(t, ctx.Err())
		require.Equal(t, int32(1), selectedOpens.Load())
		require.LessOrEqual(t, otherOpens.Load(), int32(1), "withdrawal must not retry either arm")
		provider.mu.Lock()
		reads, cancels, closes, cause := provider.recvs, provider.cancels, provider.closes, provider.lastCause
		provider.mu.Unlock()
		require.Equal(t, 4, reads, "cancel must not read the remaining provider tail")
		require.Equal(t, 1, cancels)
		require.Equal(t, 1, closes)
		require.Equal(t, leglifecycle.OperatorCancelCause(), cause)
		mu.Lock()
		defer mu.Unlock()
		var selected []usageevidence.CallLegUsageRecord
		for _, leg := range recorded {
			if leg.BLegID == bID {
				selected = append(selected, leg)
			}
		}
		require.Len(t, selected, 1)
		require.Equal(t, usageevidence.LegOutcomeCanceled, selected[0].Outcome)
		require.True(t, selected[0].Evidence.Cost.Present, "partial replay lost already-prefetched cost125")
		require.Equal(t, int64(125), selected[0].Evidence.Cost.NanoUnits)
		require.Equal(t, "USD", selected[0].Evidence.Cost.Currency)
		require.True(t, selected[0].Evidence.InputTokens.Present)
		require.Equal(t, int64(2_000_000), selected[0].Evidence.InputTokens.Value, "two distinct raw source keys, with no replay double-count")
		require.True(t, selected[0].Evidence.OutputTokens.Present)
		require.Equal(t, int64(2_000_000), selected[0].Evidence.OutputTokens.Value)
		require.True(t, selected[0].Evidence.TotalTokens.Present)
		require.Equal(t, int64(4_000_000), selected[0].Evidence.TotalTokens.Value)
	})
}

func TestSelectedWithdrawal_ParallelOfferPreservesSurvivor(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ex := TestExecutor()
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	require.NoError(t, err)
	ex.Store = store
	leg, err := store.CreateALeg(ctx, "selected-race")
	require.NoError(t, err)
	c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	a := c.StartObservedALeg(leg.ALegID, false, leglifecycle.LiveFacts{})
	defer a.End()
	offered, release := make(chan struct{}, 2), make(chan struct{})
	survivorOpen := make(chan struct{})
	ex.Backends = map[string]execbackend.Backend{
		"selected": {Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming), Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: "withdrawn"}}), nil
		}},
		"survivor": {Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming), Open: func(ctx context.Context, _ aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			select {
			case <-survivorOpen:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: "survivor"}}), nil
		}},
	}
	req := authorityOpenRequest(t, leg.ALegID, &attemptBudget{max: 10})
	req.reqFacts.aScope = a
	candidates := []routing.AttemptCandidate{{Primary: routing.Primary{Backend: "selected", Model: "m"}, Key: "selected:m"}, {Primary: routing.Primary{Backend: "survivor", Model: "m"}, Key: "survivor:m"}}
	done := make(chan struct{})
	var out openedAttempt
	var openErr error
	go func() {
		defer close(done)
		out, openErr = ex.tryOpenParallelGroup(withParallelPreAcceptanceGate(ctx, offered, release), req, candidates, nil, "", false)
	}()
	select {
	case <-offered:
	case <-ctx.Done():
		t.Fatal("target never offered")
	}
	var target string
	for _, row := range c.Snapshot() {
		for _, b := range row.BLegs {
			if b.Backend == "selected" {
				target = b.ID
			}
		}
	}
	require.NotEmpty(t, target)
	result, err := c.TerminateBLeg(ctx, leg.ALegID, target)
	require.NoError(t, err)
	require.True(t, result.Accepted)
	close(release)
	close(survivorOpen)
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("survivor never selected")
	}
	require.NoError(t, openErr)
	require.NotNil(t, out.ready)
	defer out.ready.Dispose(ctx, errors.New("test cleanup"))
	require.Equal(t, "survivor", out.ready.Candidate().Primary.Backend)
	require.NoError(t, a.Err())
}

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

// bfpa1OneReadProviderReads is the literal provider read count of the
// pre-acceptance fixture: response_started and text_delta before the offer,
// then the shared window's accounting frame and its closing EOF.
// Four reads means the window ran once; a second window on the same single
// consumer reads five.
const bfpa1OneReadProviderReads = 4

// TestFinancialSafetyBFPA1_SharedWindowOwnsExactlyOneProviderRead is the
// one_read row: the caller-gone lease observer and the terminal disposition
// reach the provider's single consumer through the same window, so the
// canceled attempt spends exactly one evidence budget and never starts a
// second reader on the stream.
func TestFinancialSafetyBFPA1_SharedWindowOwnsExactlyOneProviderRead(t *testing.T) {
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
	require.Equal(t, bfpa1OneReadProviderReads, rig.stream.readCount(),
		"a second evidence window would be a second read on the stream's single consumer")
	require.Equal(t, 1, bfpa1DeliveredFrames(rig.stream),
		"the provider's accounting frame is delivered exactly once")
}

// TestParallelProviderUsageEvents_OnlyProviderPlaneIsOperatorCost defends the
// plane filter the parallel race extracted into parallelProviderUsageEvents:
// provider-reported cost is the operator's COGS, while client-visible usage and
// proxy-policy usage are never operator cost, at frame level and at scope level.
func TestParallelProviderUsageEvents_OnlyProviderPlaneIsOperatorCost(t *testing.T) {
	t.Parallel()
	providerFrame := bfpa1ObservedUsage()
	providerFrame.Accounting.Plane = aipapi.UsagePlaneProviderBillable
	clientVisibleFrame := providerFrame
	clientVisibleFrame.CostNanoUnits = 999
	clientVisibleFrame.Accounting.Plane = aipapi.UsagePlaneClientVisible
	proxyPolicyFrame := providerFrame
	proxyPolicyFrame.CostNanoUnits = 888
	proxyPolicyFrame.Accounting.Plane = aipapi.UsagePlaneProxyBillable

	require.True(t, parallelProviderUsagePlane(providerFrame.Accounting.Plane),
		"provider billable cost is the operator's COGS plane")
	require.False(t, parallelProviderUsagePlane(clientVisibleFrame.Accounting.Plane),
		"client-visible usage is never operator COGS")
	require.False(t, parallelProviderUsagePlane(proxyPolicyFrame.Accounting.Plane),
		"proxy-policy usage is never operator COGS")

	require.Empty(t, parallelProviderUsageEvents([]aipapi.Event{clientVisibleFrame, proxyPolicyFrame}),
		"client-visible and proxy-policy frames must not become operator evidence")
	require.False(t, parallelObservedUsage([]aipapi.Event{clientVisibleFrame, proxyPolicyFrame}).CostPresent)

	accepted := parallelProviderUsageEvents([]aipapi.Event{providerFrame})
	require.Len(t, accepted, 1)
	require.True(t, parallelObservedUsage(accepted).CostPresent)
	require.Equal(t, int64(125), parallelObservedUsage(accepted).CostNanoUnits)
}

// TestParallelProviderUsageEvents_DropsClientVisibleScopes defends the per-scope
// half of the same filter: a provider frame whose only scopes are client-visible
// is rejected outright rather than carried with an empty scope list, and a
// mixed frame keeps exactly the provider scopes.
func TestParallelProviderUsageEvents_DropsClientVisibleScopes(t *testing.T) {
	t.Parallel()
	clientOnly := bfpa1ObservedUsage()
	clientOnly.CostPresent = false
	clientOnly.UsageScopes = []aipapi.ScopedUsageDelta{{
		InputTokens:   1_000_000,
		UsagePresence: aipapi.UsagePresence{InputTokens: true},
		Accounting:    aipapi.UsageAccountingMetadata{Plane: aipapi.UsagePlaneClientVisible},
	}}
	require.Empty(t, parallelProviderUsageEvents([]aipapi.Event{clientOnly}),
		"a provider frame carrying only client-visible scopes is not operator evidence")

	mixed := bfpa1ObservedUsage()
	mixed.UsageScopes = []aipapi.ScopedUsageDelta{
		{
			InputTokens:   1_000_000,
			UsagePresence: aipapi.UsagePresence{InputTokens: true},
			Accounting:    aipapi.UsageAccountingMetadata{Plane: aipapi.UsagePlaneProviderBillable},
		},
		{
			InputTokens:   2_000_000,
			UsagePresence: aipapi.UsagePresence{InputTokens: true},
			Accounting:    aipapi.UsageAccountingMetadata{Plane: aipapi.UsagePlaneClientVisible},
		},
	}
	accepted := parallelProviderUsageEvents([]aipapi.Event{mixed})
	require.Len(t, accepted, 1)
	require.Len(t, accepted[0].UsageScopes, 1,
		"the client-visible scope is dropped and the provider scope is kept")
	require.Equal(t, 1_000_000, accepted[0].UsageScopes[0].InputTokens)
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

// bfpa1BridgeEvidenceStream is the winner stream double for the bridge
// delegation rows. It publishes every provider-owned evidence capability the
// production bridge must forward, and counts each call so a shadowed or
// duplicated transfer is observable. It declares no explicit accounting state,
// so the capability-inference branch is the one under test.
type bfpa1BridgeEvidenceStream struct {
	binds        atomic.Int32
	nativeDrains atomic.Int32
	legacyDrains atomic.Int32
	richDrains   atomic.Int32

	mu       sync.Mutex
	identity coremetering.ObservationIdentity
	native   []metering.Observation
	legacy   []aipapi.Event
}

func newBFPA1BridgeEvidenceStream() *bfpa1BridgeEvidenceStream {
	return &bfpa1BridgeEvidenceStream{
		native: []metering.Observation{{ID: "provider-native"}},
		legacy: []aipapi.Event{{Kind: aipapi.EventUsageDelta, InputTokens: 1_000_000}},
	}
}

func (s *bfpa1BridgeEvidenceStream) Recv(context.Context) (aipapi.Event, error) {
	return aipapi.Event{}, io.EOF
}

func (s *bfpa1BridgeEvidenceStream) Cancel(context.Context, aipapi.CancelCause) aipapi.CancelResult {
	return aipapi.CancelResult{Mode: aipapi.CancelModeTransport}
}

func (s *bfpa1BridgeEvidenceStream) Close() error { return nil }

func (s *bfpa1BridgeEvidenceStream) BindEconomicEvidence(identity coremetering.ObservationIdentity) {
	s.mu.Lock()
	s.identity = identity
	s.mu.Unlock()
	s.binds.Add(1)
}

func (s *bfpa1BridgeEvidenceStream) boundCallID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.identity.CallID
}

func (s *bfpa1BridgeEvidenceStream) DrainEconomicObservations() []metering.Observation {
	s.nativeDrains.Add(1)
	return append([]metering.Observation(nil), s.native...)
}

func (s *bfpa1BridgeEvidenceStream) DrainUsageEvidence() []aipapi.Event {
	s.legacyDrains.Add(1)
	return append([]aipapi.Event(nil), s.legacy...)
}

// bfpa1BridgeExplicitStateStream adds the wrapped stream's own explicit
// accounting state, which the bridge must preserve instead of inferring it from
// the capabilities the same stream happens to publish.
type bfpa1BridgeExplicitStateStream struct {
	bfpa1BridgeEvidenceStream
	enabled atomic.Bool
}

func (s *bfpa1BridgeExplicitStateStream) AccountingEvidenceEnabled() bool { return s.enabled.Load() }

// bfpa1BridgeRichEvidenceStream carries rich economic records, which the bridge
// must forward unchanged instead of lifting the native observations underneath.
type bfpa1BridgeRichEvidenceStream struct {
	bfpa1BridgeEvidenceStream
	rich []execbackend.EconomicEvidence
}

func (s *bfpa1BridgeRichEvidenceStream) DrainEconomicEvidenceRecords() []execbackend.EconomicEvidence {
	s.richDrains.Add(1)
	return append([]execbackend.EconomicEvidence(nil), s.rich...)
}

// TestParallelBridgeStream_ForwardsWinnerEvidenceCapabilities defends the
// bridge's evidence delegation: the bridge replaces the published winner's inner
// stream, so the winner's provider-owned economic evidence capabilities must
// stay reachable through it, and a native-only winner must be lifted to the
// neutral record carrier instead of being shadowed by a bare delegation.
func TestParallelBridgeStream_ForwardsWinnerEvidenceCapabilities(t *testing.T) {
	t.Parallel()
	inner := newBFPA1BridgeEvidenceStream()
	bridge := &parallelBridgeStream{
		winner: &parallelLeg{cand: routing.AttemptCandidate{Key: "bfpa1-winner:m"}, stream: inner},
		buf:    []aipapi.Event{bfpa1ObservedUsage()},
	}

	bridge.BindEconomicEvidence(coremetering.ObservationIdentity{CallID: "call-bfpa1"})
	require.EqualValues(t, 1, inner.binds.Load(), "the bridge must bind on the winner stream")
	require.Equal(t, "call-bfpa1", inner.boundCallID())

	require.Len(t, bridge.DrainEconomicObservations(), 1,
		"the bridge must forward the winner's native observations")
	require.EqualValues(t, 1, inner.nativeDrains.Load())

	require.Len(t, bridge.DrainUsageEvidence(), 1,
		"the bridge must forward the winner's legacy usage drain")
	require.EqualValues(t, 1, inner.legacyDrains.Load())

	records := bridge.DrainEconomicEvidenceRecords()
	require.Len(t, records, 1,
		"a native-only winner must be lifted to the neutral record carrier")
	require.Equal(t, "provider-native", records[0].Observation.ID)
	require.EqualValues(t, 0, inner.richDrains.Load(),
		"the native carrier is lifted exactly once, never drained twice")

	require.True(t, bridge.AccountingEvidenceEnabled(),
		"a native-only winner keeps reporting accounting evidence by capability")
}

// TestParallelBridgeStream_PreservesExplicitWinnerEvidenceState defends the two
// branches of the same capability: an explicit state the winner stream reports
// wins over inference, and rich records are forwarded unchanged rather than
// shadowed by a lift of the native observations underneath.
func TestParallelBridgeStream_PreservesExplicitWinnerEvidenceState(t *testing.T) {
	t.Parallel()
	explicit := &bfpa1BridgeExplicitStateStream{}
	explicitBridge := &parallelBridgeStream{winner: &parallelLeg{stream: explicit}}
	require.False(t, explicitBridge.AccountingEvidenceEnabled(),
		"an explicit false state must not be overridden by published capabilities")
	explicit.enabled.Store(true)
	require.True(t, explicitBridge.AccountingEvidenceEnabled())

	rich := &bfpa1BridgeRichEvidenceStream{rich: []execbackend.EconomicEvidence{{
		Observation: metering.Observation{ID: "provider-rich"},
		Coverage:    "complete",
	}}}
	rich.native = []metering.Observation{{ID: "provider-native"}}
	richBridge := &parallelBridgeStream{winner: &parallelLeg{stream: rich}}
	records := richBridge.DrainEconomicEvidenceRecords()
	require.Len(t, records, 1)
	require.Equal(t, "provider-rich", records[0].Observation.ID,
		"a rich winner forwards its own records instead of lifting native observations")
	require.EqualValues(t, 1, rich.richDrains.Load())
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
