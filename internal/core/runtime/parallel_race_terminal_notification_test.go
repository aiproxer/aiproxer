package runtime

// CS04 — a recovered panic on the parallel race decision owner must publish one
// terminal decision.
//
// The coordinator and waiter run on goroutines the request recovery middleware
// cannot observe. Before this card their recovery only logged: the caller kept
// waiting on decisionCh, the arms kept waiting on an ack nobody would send, and
// a ready winner could be left without an owner. The rows below force the panic
// at fixed production steps through parallel_crash_gate.go, then assert the
// caller completes, no winner is published, and every attempt is terminalized
// exactly once. The after-decision control keeps the healthy winner servable.

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

const terminalNotificationTimeout = 15 * time.Second

type terminalNotificationResult struct {
	opened openedAttempt
	err    error
}

func runTerminalNotificationRace(
	t *testing.T,
	timeout time.Duration,
	fn func() (openedAttempt, error),
) (openedAttempt, error) {
	t.Helper()
	done := make(chan terminalNotificationResult, 1)
	go func() {
		opened, err := fn()
		done <- terminalNotificationResult{opened: opened, err: err}
	}()
	select {
	case result := <-done:
		return result.opened, result.err
	case <-time.After(timeout):
		t.Fatalf("tryOpenParallelGroup did not return within %s", timeout)
		return openedAttempt{}, nil
	}
}

// terminalNotificationLegs records the production leg observer's calls. The
// wait is event-driven: the race can return before a rejected arm finishes its
// self-clean, so a row that asserts exactly-once terminalization waits for the
// observer instead of sampling the slice.
type terminalNotificationLegs struct {
	mu       sync.Mutex
	legs     []usageevidence.CallLegUsageRecord
	recorded chan struct{}
}

func newTerminalNotificationLegs() *terminalNotificationLegs {
	return &terminalNotificationLegs{recorded: make(chan struct{}, 16)}
}

func (l *terminalNotificationLegs) observe(_ context.Context, record usageevidence.CallLegUsageRecord) {
	l.mu.Lock()
	l.legs = append(l.legs, record.Clone())
	l.mu.Unlock()
	select {
	case l.recorded <- struct{}{}:
	default:
	}
}

func (l *terminalNotificationLegs) snapshot() []usageevidence.CallLegUsageRecord {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]usageevidence.CallLegUsageRecord(nil), l.legs...)
}

func (l *terminalNotificationLegs) wait(t *testing.T, want int) []usageevidence.CallLegUsageRecord {
	t.Helper()
	deadline := time.After(terminalNotificationTimeout)
	for len(l.snapshot()) < want {
		select {
		case <-l.recorded:
		case <-deadline:
			t.Fatalf("attempts never terminalized: legs=%d, want %d", len(l.snapshot()), want)
		}
	}
	return l.snapshot()
}

// terminalNotificationBLegIDs returns the distinct terminalized B-legs. A count
// alone cannot distinguish "one attempt terminalized once" from "one attempt
// terminalized twice while another was orphaned".
func terminalNotificationBLegIDs(legs []usageevidence.CallLegUsageRecord) []string {
	seen := make(map[string]struct{}, len(legs))
	for _, leg := range legs {
		seen[leg.BLegID] = struct{}{}
	}
	return slices.Sorted(maps.Keys(seen))
}

func terminalNotificationEvents(text string) []aipapi.Event {
	return []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: text},
		{Kind: aipapi.EventResponseFinished},
	}
}

type terminalNotificationBlockingStream struct{}

func (terminalNotificationBlockingStream) Recv(ctx context.Context) (aipapi.Event, error) {
	<-ctx.Done()
	return aipapi.Event{}, ctx.Err()
}

func (terminalNotificationBlockingStream) Cancel(context.Context, aipapi.CancelCause) aipapi.CancelResult {
	return aipapi.CancelResult{}
}

func (terminalNotificationBlockingStream) Close() error { return nil }

type terminalNotificationLogHandler struct {
	slog.Handler
	onLog func(string)
}

func (h terminalNotificationLogHandler) Handle(ctx context.Context, record slog.Record) error {
	h.onLog(record.Message)
	return h.Handler.Handle(ctx, record)
}

func panicOnceAt(stage parallelCrashStage, message string) func(parallelCrashStage) {
	var once sync.Once
	return func(got parallelCrashStage) {
		if got == stage {
			once.Do(func() { panic(message) })
		}
	}
}

func terminalNotificationOpenRequest(t *testing.T, aLegID string) openNextRequest {
	t.Helper()
	req := authorityOpenRequest(t, aLegID, &attemptBudget{max: 10})
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	req.reqFacts.aScope = coord.StartALeg(aLegID)
	return req
}

func terminalNotificationCandidate(backend, model string) routing.AttemptCandidate {
	return routing.AttemptCandidate{
		Primary: routing.Primary{Backend: backend, Model: model},
		Key:     backend + ":" + model,
	}
}

// TestParallelRace_CoordinatorPanicPublishesTerminalDecision forces the panic
// before the coordinator accepts the offered winner and at the accepted-handoff
// point. In both rows the caller must return a typed terminal error, no winner
// may be published, and the ready attempt must be terminalized exactly once.
func TestParallelRace_CoordinatorPanicPublishesTerminalDecision(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stage parallelCrashStage
	}{
		{name: "before_decision", stage: parallelCrashCoordinatorOffer},
		{name: "at_accepted_handoff", stage: parallelCrashCoordinatorAccepted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			legs := newTerminalNotificationLegs()
			ex, aLegID := bfpa1LiveExecutor(t, aipapi.NewFixedEventStream(terminalNotificationEvents("won")), legs.observe)
			ctx := withParallelCrashPanic(context.Background(), panicOnceAt(tc.stage, "cs04 "+tc.name))

			opened, err := runTerminalNotificationRace(t, terminalNotificationTimeout, func() (openedAttempt, error) {
				return ex.tryOpenParallelGroup(ctx, terminalNotificationOpenRequest(t, aLegID),
					[]routing.AttemptCandidate{terminalNotificationCandidate("bfpa1-winner", "m")}, nil, "", false)
			})

			require.Error(t, err, "a recovered coordinator panic must reach the caller")
			var pe *safety.PanicError
			require.ErrorAs(t, err, &pe, "the caller must receive the typed isolated panic")
			require.Equal(t, "parallel_race_coordinator", pe.Operation())
			require.Nil(t, opened.ready, "a race whose decision owner died must not publish a winner")

			// The terminal abort joins every arm before it returns, so the
			// complete set of terminal records is already fixed here: a second
			// disposition of the same attempt could not arrive later.
			recorded := legs.wait(t, 1)
			require.Len(t, recorded, 1, "the ready attempt must be terminalized exactly once")
			require.Len(t, terminalNotificationBLegIDs(recorded), 1,
				"exactly one attempt must be terminalized, not one attempt twice: %+v", terminalNotificationBLegIDs(recorded))
			require.Len(t, legs.snapshot(), 1, "a recovered panic must not record the attempt twice")
			require.NotEqual(t, usageevidence.LegOutcomeWinner, recorded[0].Outcome,
				"an unserved winner must not be recorded as a winner")
		})
	}
}

func TestParallelRace_CoordinatorPanicWithCallerCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		legs := newTerminalNotificationLegs()
		ex, aLegID := bfpa1LiveExecutor(t, aipapi.NewFixedEventStream(terminalNotificationEvents("won")), legs.observe)
		logged := make(chan struct{}, 1)
		releaseLog := make(chan struct{})
		defer close(releaseLog)
		ex.Log = slog.New(terminalNotificationLogHandler{
			Handler: slog.NewTextHandler(io.Discard, nil),
			onLog: func(msg string) {
				if msg == "executor: isolated panic in parallel race coordinator" {
					logged <- struct{}{}
					<-releaseLog
				}
			},
		})
		caller, cancel := context.WithCancel(t.Context())
		defer cancel()
		ctx := withParallelCrashPanic(caller, func(stage parallelCrashStage) {
			if stage == parallelCrashCoordinatorOffer {
				cancel()
				panic("cs04 cancel while coordinator fails")
			}
		})

		req := terminalNotificationOpenRequest(t, aLegID)
		candidates := []routing.AttemptCandidate{terminalNotificationCandidate("bfpa1-winner", "m")}
		done := make(chan terminalNotificationResult, 1)
		go func() {
			opened, err := ex.tryOpenParallelGroup(ctx, req, candidates, nil, "", false)
			done <- terminalNotificationResult{opened, err}
		}()
		synctest.Wait()
		require.Len(t, logged, 1)
		require.Len(t, done, 1, "the caller must return while the panic diagnostic is blocked")
		result := <-done
		require.ErrorIs(t, result.err, context.Canceled)
		var pe *safety.PanicError
		require.ErrorAs(t, result.err, &pe)
		require.Equal(t, "parallel_race_coordinator", pe.Operation())
		require.Nil(t, result.opened.ready)
		require.Len(t, legs.snapshot(), 1, "the arm must terminalize while the diagnostic is blocked")
	})
}

func TestParallelRace_WaiterPanicPublishesTerminalDecision(t *testing.T) {
	for _, tc := range []struct {
		name     string
		blockLog bool
	}{
		{name: "synchronous_log"},
		{name: "blocked_log", blockLog: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ex, _, _ := setupTestExecutor(t)
				ex.Now = time.Now
				late := make(chan struct{})
				releaseLate := sync.OnceFunc(func() { close(late) })
				defer releaseLate()
				loser := newCtxRespectingLoserStream(late)
				backend := execbackend.Backend{
					Caps:          aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
					TransportCaps: parallelTransportCaps(),
					Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
						return loser, nil
					},
				}
				sibling := backend
				sibling.Open = func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
					return nil, io.EOF
				}
				ex.Backends = map[string]execbackend.Backend{"loser": backend, "sibling": sibling}
				legs := newTerminalNotificationLegs()
				ex.BillingLegObserver = BillingLegObserverFunc(func(ctx context.Context, record usageevidence.CallLegUsageRecord) {
					if record.BackendID == "loser" {
						legs.observe(ctx, record)
					}
				})
				logged := make(chan struct{}, 1)
				releaseLog := make(chan struct{})
				defer close(releaseLog)
				ex.Log = slog.New(terminalNotificationLogHandler{
					Handler: slog.NewTextHandler(io.Discard, nil),
					onLog: func(msg string) {
						if msg == "executor: isolated panic in parallel race waiter" {
							logged <- struct{}{}
							if tc.blockLog {
								<-releaseLog
							}
						}
					},
				})
				caller, cancel := context.WithCancel(bf402PrincipalContext())
				defer cancel()
				ctx := withParallelCrashPanic(caller, func(stage parallelCrashStage) {
					if stage == parallelCrashWaiter {
						<-loser.started
						panic("cs04 waiter panic during billed read")
					}
				})
				done := make(chan error, 1)
				go func() {
					_, err := ex.Execute(ctx, canonicalPanicCall("waiter-unread-loser", "loser:m!sibling:m"))
					done <- err
				}()

				synctest.Wait()
				require.Len(t, logged, 1)
				require.Empty(t, done, "the caller must wait for the billed arm")
				require.Empty(t, legs.snapshot(), "the billed arm must have time to read provider evidence")
				releaseLate()
				synctest.Wait()

				require.Len(t, done, 1, "the caller must return once the arms finish")
				var pe *safety.PanicError
				require.ErrorAs(t, <-done, &pe)
				require.Equal(t, "parallel_race_waiter", pe.Operation())
				recorded := legs.snapshot()
				require.Len(t, recorded, 1)
				require.True(t, recorded[0].Evidence.Cost.Present)
				require.EqualValues(t, 125, recorded[0].Evidence.Cost.NanoUnits)
			})
		})
	}
}

// TestParallelRace_CoordinatorPanicAfterDecisionServesWinner is the control:
// the panic happens after the decision was published. The winner was already
// handed to the reducer and must still be served; the panic may not turn a
// healthy decision into an abort or strand the loser.
func TestParallelRace_CoordinatorPanicAfterDecisionServesWinner(t *testing.T) {
	legs := newTerminalNotificationLegs()
	ex, _ := bfpa1LiveExecutor(t, aipapi.NewFixedEventStream(terminalNotificationEvents("fast")), legs.observe)
	ex.Bus = hooks.New(hooks.Config{})
	ex.Rand = routing.NewSeededRng(1)
	ex.MaxAttempts = 4
	ex.Backends["bfpa1-slow"] = execbackend.Backend{
		Caps:          aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
		TransportCaps: parallelTransportCaps(),
		Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			return terminalNotificationBlockingStream{}, nil
		},
	}

	ctx := withParallelCrashPanic(t.Context(), panicOnceAt(parallelCrashCoordinatorDecided, "cs04 after decision"))
	stream, err := ex.Execute(ctx, &aipapi.Call{
		Route: aipapi.RouteIntent{Selector: "bfpa1-winner:m!bfpa1-slow:m"},
		Messages: []aipapi.Message{{
			Role:  aipapi.RoleUser,
			Parts: []aipapi.Part{aipapi.TextPart("hello")},
		}},
	})
	require.NoError(t, err, "a panic after the decision must not abort the published winner")
	collected, err := aipapi.Collect(t.Context(), stream)
	require.NoError(t, err)
	require.Equal(t, "fast", collected.Text.String(), "the published winner must still be served")

	legs.wait(t, 1)
}

// TestParallelRace_ArmPanicAfterOpenDoesNotStrandSibling covers the arm
// recovery path: one arm panics after it owns an attempt transaction, its
// recovery rolls that transaction back, and the sibling still wins. The panic
// must not leave the arm's ready attempt unowned or block the race.
func TestParallelRace_ArmPanicAfterOpenDoesNotStrandSibling(t *testing.T) {
	legs := newTerminalNotificationLegs()
	ex, aLegID := bfpa1LiveExecutor(t, aipapi.NewFixedEventStream(terminalNotificationEvents("won")), legs.observe)
	// The sibling's Open waits until the first arm reaches the post-open
	// crash gate. Without that ordering the sibling can win and cancel the
	// other arm before it ever reaches the gate, so the row would not force
	// the arm-recovery path it claims to cover.
	armReached := make(chan struct{})
	var armPanicOnce sync.Once
	ctx := withParallelCrashPanic(context.Background(), func(stage parallelCrashStage) {
		if stage != parallelCrashArmOpened {
			return
		}
		armPanicOnce.Do(func() {
			close(armReached)
			panic("cs04 arm panic after open")
		})
	})
	ex.Backends["bfpa1-sibling"] = execbackend.Backend{
		Caps:          aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
		TransportCaps: parallelTransportCaps(),
		Open: func(ctx context.Context, _ aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			select {
			case <-armReached:
				return aipapi.NewFixedEventStream(terminalNotificationEvents("won")), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(terminalNotificationTimeout):
				return nil, errors.New("sibling never observed the arm panic gate")
			}
		},
	}
	opened, err := runTerminalNotificationRace(t, terminalNotificationTimeout, func() (openedAttempt, error) {
		return ex.tryOpenParallelGroup(ctx, terminalNotificationOpenRequest(t, aLegID),
			[]routing.AttemptCandidate{
				terminalNotificationCandidate("bfpa1-winner", "m"),
				terminalNotificationCandidate("bfpa1-sibling", "m"),
			}, nil, "", false)
	})
	require.NoError(t, err, "the sibling arm must still win after one arm panics")
	require.NotNil(t, opened.ready, "the sibling winner must be published")

	opened.ready.Dispose(context.Background(), context.Canceled)
	recorded := legs.wait(t, 2)
	require.Len(t, recorded, 2, "the panicked arm and the winner must both terminalize exactly once")
	require.Len(t, terminalNotificationBLegIDs(recorded), 2,
		"both raced attempts must terminalize once each, not one of them twice: %+v", terminalNotificationBLegIDs(recorded))
}

// TestParallelRace_HealthyRequestCompletesWhileAnotherCoordinatorPanics pins
// the isolation boundary: the recovered panic is per request, not a process or
// shared-runtime stop. A healthy concurrent request still serves its winner.
func TestParallelRace_HealthyRequestCompletesWhileAnotherCoordinatorPanics(t *testing.T) {
	legs := newTerminalNotificationLegs()
	ex, _ := bfpa1LiveExecutor(t, aipapi.NewFixedEventStream(terminalNotificationEvents("fast")), legs.observe)
	ex.Bus = hooks.New(hooks.Config{})
	ex.Rand = routing.NewSeededRng(1)
	ex.MaxAttempts = 4
	// Each request needs its own provider stream; a shared FixedEventStream
	// would make the concurrent control consume the other request's events.
	ex.Backends["bfpa1-winner"] = execbackend.Backend{
		Caps:          aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
		TransportCaps: parallelTransportCaps(),
		Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			return aipapi.NewFixedEventStream(terminalNotificationEvents("fast")), nil
		},
	}
	ex.Backends["bfpa1-slow"] = execbackend.Backend{
		Caps:          aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
		TransportCaps: parallelTransportCaps(),
		Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			return terminalNotificationBlockingStream{}, nil
		},
	}

	call := func() *aipapi.Call {
		return &aipapi.Call{
			Route: aipapi.RouteIntent{Selector: "bfpa1-winner:m!bfpa1-slow:m"},
			Messages: []aipapi.Message{{
				Role:  aipapi.RoleUser,
				Parts: []aipapi.Part{aipapi.TextPart("hello")},
			}},
		}
	}
	run := func(ctx context.Context) (string, error) {
		stream, err := ex.Execute(ctx, call())
		if err != nil {
			return "", err
		}
		collected, err := aipapi.Collect(context.Background(), stream)
		if err != nil {
			return "", err
		}
		return collected.Text.String(), nil
	}

	gated := withParallelCrashPanic(t.Context(), panicOnceAt(parallelCrashCoordinatorOffer, "cs04 concurrent coordinator panic"))
	type result struct {
		text string
		err  error
	}
	gatedDone := make(chan result, 1)
	healthyDone := make(chan result, 1)
	go func() {
		text, err := run(gated)
		gatedDone <- result{text: text, err: err}
	}()
	go func() {
		text, err := run(t.Context())
		healthyDone <- result{text: text, err: err}
	}()

	select {
	case got := <-healthyDone:
		require.NoError(t, got.err, "an unrelated healthy request must not inherit the recovered panic")
		require.Equal(t, "fast", got.text)
	case <-time.After(terminalNotificationTimeout):
		t.Fatal("the healthy request was stranded behind another request's coordinator panic")
	}

	select {
	case got := <-gatedDone:
		require.Error(t, got.err, "the gated request must report its terminal panic")
	case <-time.After(terminalNotificationTimeout):
		t.Fatal("the gated request never returned")
	}
}

// TestParallelRoundReducer_TerminalPanicDisposesWinnerWithObservedCost pins
// the reducer contract behind the accepted-handoff row: a terminal decision
// must not publish the winner, but its provider cost is still real money and
// must be carried by the single terminal leg.
func TestParallelRoundReducer_TerminalPanicDisposesWinnerWithObservedCost(t *testing.T) {
	t.Parallel()

	ex := TestExecutor()
	winnerCand := routing.AttemptCandidate{
		Key:     "cand-winner",
		Primary: routing.Primary{Backend: "backend-winner", Model: "model"},
	}
	entries := []legEntry{{cand: winnerCand}}
	candidates := []routing.AttemptCandidate{winnerCand}
	req := openNextRequest{
		reqFacts: requestFacts{
			recvTurnFacts: recvTurnFacts{traceID: "trace-terminal-panic", aLegID: "aleg-terminal-panic"},
		},
		progress: &recoveryController{
			excluded: map[string]struct{}{},
			failures: &candidateFailureHistory{TransformExcludes: &transformExcludeTracker{}},
		},
	}

	var winnerLegs []usageevidence.CallLegUsageRecord
	winnerSession := parallelWinnerSession(t, winnerCand, "bleg-winner", &winnerLegs)
	winner := parallelArmOutcome{
		cand:      winnerCand,
		ready:     &readyAttempt{session: winnerSession},
		arrival:   1,
		observed:  parallelWinnerObservedUsage(),
		winnerBuf: []aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: "won"}},
	}

	terminal := safety.Capture(safety.BoundaryWorker, "parallel_race_coordinator", "cs04 terminal")
	reducer := newParallelRoundReducer(ex, req, entries, candidates, nil)
	reducer.terminalErr = terminal
	opened, err := reducer.Reduce(context.Background(), nil, []parallelArmOutcome{winner})

	require.Error(t, err)
	require.ErrorIs(t, err, terminal, "the reducer must return the decision owner's typed panic")
	require.Nil(t, opened.ready, "a terminal decision must not publish the winner")

	require.Len(t, winnerLegs, 1, "the terminal winner attempt must be terminalized exactly once")
	leg := winnerLegs[0]
	require.Equal(t, "bleg-winner", leg.BLegID)
	require.True(t, leg.Evidence.Cost.Present, "terminal abort dropped the provider cost: %+v", leg.Evidence)
	require.Equal(t, int64(125), leg.Evidence.Cost.NanoUnits)
	require.True(t, leg.Evidence.InputTokens.Present)
	require.Equal(t, int64(1_000_000), leg.Evidence.InputTokens.Value)
	require.True(t, leg.Evidence.OutputTokens.Present)
	require.Equal(t, int64(1_000_000), leg.Evidence.OutputTokens.Value)
}

func TestParallelRoundReducer_TerminalPanicClassifiesCleanupExpiry(t *testing.T) {
	for _, requestDeadline := range []bool{false, true} {
		name := "live_request"
		if requestDeadline {
			name = "expired_request"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				if requestDeadline {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, time.Millisecond)
					defer cancel()
				}

				terminal := safety.Capture(safety.BoundaryWorker, "parallel_race_coordinator", "cs04 terminal")
				reducer := newParallelRoundReducer(TestExecutor(), openNextRequest{}, nil, nil, nil)
				reducer.terminalErr = terminal
				reducer.losersDone = make(chan struct{})

				started := time.Now()
				_, err := reducer.Reduce(ctx, nil, nil)
				require.Equal(t, cancelLosersTimeout, time.Since(started))
				require.ErrorIs(t, err, terminal)
				require.ErrorIs(t, err, leglifecycle.ErrCleanupAbandoned)
				if requestDeadline {
					require.ErrorIs(t, err, context.DeadlineExceeded)
				} else {
					require.NoError(t, ctx.Err())
					require.NotErrorIs(t, err, context.DeadlineExceeded)
				}
			})
		})
	}
}

// TestAwaitParallelDecision_BoundedWhenOwnerExitsWithoutDecision covers the
// last-resort recovery failure: the coordinator goroutine is gone and no
// decision is buffered. The caller must receive a bounded terminal error
// instead of blocking on a channel nobody owns.
func TestAwaitParallelDecision_BoundedWhenOwnerExitsWithoutDecision(t *testing.T) {
	coordinatorDone := make(chan struct{})
	close(coordinatorDone)

	snapshot := awaitParallelDecision(context.Background(), make(chan parallelDecisionSnapshot), coordinatorDone)
	require.ErrorIs(t, snapshot.terminalErr, errParallelRaceCoordinatorLost)
	require.False(t, snapshot.canceled)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	snapshot = awaitParallelDecision(ctx, make(chan parallelDecisionSnapshot), coordinatorDone)
	require.ErrorIs(t, snapshot.terminalErr, errParallelRaceCoordinatorLost)
	require.True(t, snapshot.canceled)
}

// TestParallelRace_ArmPanicAfterUsageKeepsObservedCost covers the arm recovery
// after it has already stored the provider's accounting frame. The panic leaves
// the ready attempt owned by the arm, and its single terminal leg must still
// carry the provider money the arm observed.
func TestParallelRace_ArmPanicAfterUsageKeepsObservedCost(t *testing.T) {
	legs := newTerminalNotificationLegs()
	usage := parallelWinnerObservedUsage()
	stream := aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		usage,
		{Kind: aipapi.EventTextDelta, Delta: "won"},
		{Kind: aipapi.EventResponseFinished},
	})
	ex, aLegID := bfpa1LiveExecutor(t, stream, legs.observe)
	ctx := withParallelCrashPanic(context.Background(), panicOnceAt(parallelCrashArmAfterUsage, "cs04 arm panic after usage"))

	opened, err := runTerminalNotificationRace(t, terminalNotificationTimeout, func() (openedAttempt, error) {
		return ex.tryOpenParallelGroup(ctx, terminalNotificationOpenRequest(t, aLegID),
			[]routing.AttemptCandidate{terminalNotificationCandidate("bfpa1-winner", "m")}, nil, "", false)
	})
	require.NoError(t, err, "a recovered arm panic is a failed arm, not a decision-owner failure")
	require.Nil(t, opened.ready, "the panicked arm must not publish a winner")

	recorded := legs.wait(t, 1)
	require.Len(t, recorded, 1, "the panicked arm must terminalize exactly once")
	leg := recorded[0]
	require.True(t, leg.Evidence.Cost.Present, "arm recovery dropped the provider cost: %+v", leg.Evidence)
	require.Equal(t, int64(125), leg.Evidence.Cost.NanoUnits)
	require.True(t, leg.Evidence.InputTokens.Present)
	require.Equal(t, int64(1_000_000), leg.Evidence.InputTokens.Value)
}

// TestParallelRace_ArmPanicBeforeOfferDisposesReadyAttempt covers the window
// between a winning arm's transport lease and its offer. The attempt has left
// the transaction (HandoffReady consumed it) but the coordinator does not own it
// yet, so an arm panic there must dispose it: no other path can.
func TestParallelRace_ArmPanicBeforeOfferDisposesReadyAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		legs := newTerminalNotificationLegs()
		ex, aLegID := bfpa1LiveExecutor(t, aipapi.NewFixedEventStream(terminalNotificationEvents("won")), legs.observe)
		entered := blockParallelPanicLog(t, ex, "executor: isolated panic in parallel race leg")
		ctx := withParallelCrashPanic(t.Context(), panicOnceAt(parallelCrashArmBeforeOffer, "cs04 arm panic before offer"))

		req := terminalNotificationOpenRequest(t, aLegID)
		done := make(chan terminalNotificationResult, 1)
		go func() {
			opened, err := ex.tryOpenParallelGroup(ctx, req,
				[]routing.AttemptCandidate{terminalNotificationCandidate("bfpa1-winner", "m")}, nil, "", false)
			done <- terminalNotificationResult{opened, err}
		}()
		synctest.Wait()

		requireClosedParallelSignal(t, entered, "the arm did not report its recovered panic")
		select {
		case result := <-done:
			require.NoError(t, result.err, "a single arm that never offers is an ordinary no-winner round")
			require.Nil(t, result.opened.ready, "an unowned ready attempt must never be published")
		default:
			t.Fatal("the diagnostic sink blocked arm cleanup and race completion")
		}

		// The terminal path joins every arm before returning, so the record set is
		// complete here: an orphaned attempt would leave zero records.
		recorded := legs.snapshot()
		require.Len(t, recorded, 1, "the pre-offer ready attempt must be terminalized exactly once, not orphaned")
		require.Equal(t, "bfpa1-winner", recorded[0].BackendID)
		require.NotEqual(t, usageevidence.LegOutcomeWinner, recorded[0].Outcome,
			"an attempt that never offered must not be recorded as a winner")
	})
}

func blockParallelPanicLog(t *testing.T, ex *Executor, message string) <-chan struct{} {
	t.Helper()
	entered := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	ex.Log = slog.New(terminalNotificationLogHandler{
		Handler: slog.NewTextHandler(io.Discard, nil),
		onLog: func(got string) {
			if got == message {
				close(entered)
				<-release
				panic("log sink panic")
			}
		},
	})
	return entered
}

func requireClosedParallelSignal(t *testing.T, signal <-chan struct{}, message string) {
	t.Helper()
	select {
	case <-signal:
	default:
		t.Fatal(message)
	}
}

type parallelClassificationPanicError struct{}

func (parallelClassificationPanicError) Error() string { return "backend receive failed" }
func (parallelClassificationPanicError) Is(error) bool { panic("backend error classification panic") }

type parallelClassificationPanicStream struct {
	terminalNotificationBlockingStream
	closes int
}

func (*parallelClassificationPanicStream) Recv(context.Context) (aipapi.Event, error) {
	return aipapi.Event{}, parallelClassificationPanicError{}
}

func (s *parallelClassificationPanicStream) Close() error {
	s.closes++
	return nil
}

func TestParallelRace_RejectedArmPanickingErrorStillTerminalizes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		legs := newTerminalNotificationLegs()
		stream := &parallelClassificationPanicStream{}
		ex, aLegID := bfpa1LiveExecutor(t, stream, legs.observe)
		req := terminalNotificationOpenRequest(t, aLegID)
		opened, err := ex.tryOpenParallelGroup(t.Context(), req,
			[]routing.AttemptCandidate{terminalNotificationCandidate("bfpa1-winner", "m")}, nil, "", false)
		synctest.Wait()

		require.Nil(t, opened.ready)
		var pe *safety.PanicError
		require.ErrorAs(t, err, &pe)
		require.Equal(t, "parallel_race_coordinator", pe.Operation())
		require.Equal(t, 1, stream.closes)
		recorded := legs.snapshot()
		require.Len(t, recorded, 1)
		require.Equal(t, "bfpa1-winner", recorded[0].BackendID)
	})
}
