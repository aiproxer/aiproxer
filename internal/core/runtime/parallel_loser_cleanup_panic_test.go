package runtime

// CS04 follow-up: the parallel race's loser cleanup must not lose losers.
//
// The card that gave the race a terminal decision left three containment holes
// on the loser-cleanup path itself:
//
//   - releaseLosers disposed candidates in a bare loop, so the first panicking
//     dispose stranded every later candidate — never terminalized, so its pin,
//     lease and provider cost were dropped — and at most call sites the panic
//     escaped a context with no recovering owner;
//   - the loser-cleanup goroutine replaced the typed safety.PanicError with a
//     fmt.Errorf, so a recovered panic became indistinguishable from a plain
//     cleanup failure;
//   - the arm's cancellation owner, the only owner that terminalizes a losing
//     arm, recovered by logging and returning, leaving the ready attempt
//     unowned.
//
// Each row forces the panic through a fixed production step (the same test-only
// stage seam the card introduced) instead of racing the scheduler.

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

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkterminal "github.com/aiproxer/aiproxer/pkg/aipsdk/terminal"
)

const loserCleanupPanicTimeout = 15 * time.Second

// loserCleanupRecorder collects the production leg observer's records.
type loserCleanupRecorder struct {
	mu   sync.Mutex
	legs []usageevidence.CallLegUsageRecord
}

func (r *loserCleanupRecorder) record(_ context.Context, leg usageevidence.CallLegUsageRecord) {
	r.mu.Lock()
	r.legs = append(r.legs, leg.Clone())
	r.mu.Unlock()
}

func (r *loserCleanupRecorder) snapshot() []usageevidence.CallLegUsageRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]usageevidence.CallLegUsageRecord(nil), r.legs...)
}

// terminalBLegIDs returns the distinct terminalized B-legs in sorted order, so a
// set assertion cannot flake on map iteration order.
func (r *loserCleanupRecorder) terminalBLegIDs() []string {
	seen := make(map[string]struct{})
	for _, leg := range r.snapshot() {
		seen[leg.BLegID] = struct{}{}
	}
	return slices.Sorted(maps.Keys(seen))
}

// panicAtStageOnce panics on the first occurrence of the named stage only, so a
// recovery that re-runs the same step can finish instead of panicking forever.
func panicAtStageOnce(stage parallelCrashStage, message string) func(parallelCrashStage) {
	var once sync.Once
	return func(got parallelCrashStage) {
		if got == stage {
			once.Do(func() { panic(message) })
		}
	}
}

// losingLegWithReady builds one losing candidate that still owns a ready
// attempt, which is the shape releaseLosers disposes.
func losingLegWithReady(rec *loserCleanupRecorder, backend string) *parallelLeg {
	cand := routing.AttemptCandidate{
		Primary: routing.Primary{Backend: backend, Model: "m"},
		Key:     backend + ":m",
	}
	session := &attemptSession{
		terminal: newStreamTerminal(sdkterminal.ScopeAttempt),
		bleg:     b2bua.BLegRecord{BLegID: "bleg-" + backend},
		cand:     cand,
	}
	session.observeBillingLeg = rec.record
	return &parallelLeg{
		cand:  cand,
		bleg:  session.bleg,
		ready: &readyAttempt{session: session},
	}
}

// TestParallelRaceLoserCleanup_PanicDoesNotStrandSiblings covers the stranded
// candidates: when one candidate's dispose panics, no candidate may be left
// without its terminal record — including the interrupted one — and the panic
// must still reach the caller as the typed isolated failure.
func TestParallelRaceLoserCleanup_PanicDoesNotStrandSiblings(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		rec := new(loserCleanupRecorder)
		ex := TestExecutor()
		entered := blockParallelPanicLog(t, ex, "executor: isolated panic in parallel race loser dispose")
		legs := []*parallelLeg{
			losingLegWithReady(rec, "loser-first"),
			losingLegWithReady(rec, "loser-second"),
		}
		ctx := withParallelCrashPanic(t.Context(), panicAtStageOnce(parallelCrashLoserDispose, "loser dispose panic"))

		type callResult struct {
			err      error
			panicked any
		}
		done := make(chan callResult, 1)
		go func() {
			var res callResult
			defer func() {
				res.panicked = recover()
				done <- res
			}()
			res.err = ex.releaseLosers(ctx, nil, legs)
		}()

		synctest.Wait()
		requireClosedParallelSignal(t, entered, "the loser did not report its recovered disposal panic")

		var res callResult
		select {
		case res = <-done:
		default:
			t.Fatal("the diagnostic sink blocked sibling disposal and releaseLosers")
		}

		require.Nil(t, res.panicked, "a panic in one candidate's dispose must not escape the loser cleanup loop")
		require.Error(t, res.err, "the isolated panic must be reported to the caller")
		var pe *safety.PanicError
		require.ErrorAs(t, res.err, &pe, "the recovered panic lost its typed identity: %v", res.err)
		require.Equal(t, "parallel_race_loser_dispose", pe.Operation())

		// Neither candidate may be stranded: the loop continues past the failure and
		// the interrupted candidate's disposition is retried to completion exactly
		// once.
		ids := rec.terminalBLegIDs()
		require.Equal(t, []string{"bleg-loser-first", "bleg-loser-second"}, ids,
			"a panicking candidate stranded an attempt: terminalized %v", ids)
		require.Len(t, rec.snapshot(), 2, "each candidate must terminalize exactly once, never twice")
	})
}

// TestParallelRaceLoserCleanup_DispatcherPanicKeepsTypedIdentity covers the
// race-level reporting: a panic raised by the loser-cleanup goroutine itself —
// outside the per-candidate boundary, so nothing below it can contain it — must
// be reported as the typed isolated failure. Every sink of that error (the
// winner's close, cleanUpParallelFailure) classifies by type, so a plain string
// would be indistinguishable from an ordinary cleanup failure.
func TestParallelRaceLoserCleanup_DispatcherPanicKeepsTypedIdentity(t *testing.T) {
	t.Parallel()

	rec := new(loserCleanupRecorder)
	cand := routing.AttemptCandidate{Primary: routing.Primary{Backend: "winner", Model: "m"}, Key: "winner:m"}
	loserCand := routing.AttemptCandidate{Primary: routing.Primary{Backend: "loser", Model: "m"}, Key: "loser:m"}
	entries := []legEntry{{cand: cand}, {cand: loserCand}}
	candidates := []routing.AttemptCandidate{cand, loserCand}
	req := openNextRequest{
		reqFacts: requestFacts{
			recvTurnFacts: recvTurnFacts{traceID: "trace-dispatcher", aLegID: "aleg-dispatcher"},
		},
		progress: &recoveryController{
			excluded: map[string]struct{}{},
			failures: &candidateFailureHistory{TransformExcludes: &transformExcludeTracker{}},
		},
	}

	ex := TestExecutor()
	loserSession := newLoserCleanupSession(rec, loserCand, "bleg-loser")
	winnerSession := newLoserCleanupSession(rec, cand, "bleg-winner")
	loserLeg := &parallelLeg{cand: loserCand, bleg: loserSession.bleg, ready: &readyAttempt{session: loserSession}, stream: aipapi.NewFixedEventStream(nil)}
	winnerLeg := &parallelLeg{cand: cand, bleg: winnerSession.bleg, ready: &readyAttempt{session: winnerSession}}
	loser := parallelArmOutcome{
		cand:    loserCand,
		ready:   loserLeg.ready,
		arrival: 2,
		armLeg:  loserLeg,
	}
	winner := parallelArmOutcome{
		cand:      cand,
		ready:     winnerLeg.ready,
		arrival:   1,
		observed:  parallelWinnerObservedUsage(),
		winnerBuf: []aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: "won"}},
		armLeg:    winnerLeg,
	}

	ctx := withParallelCrashPanic(context.Background(), panicAtStageOnce(parallelCrashLoserDispatcher, "loser dispatcher panic"))
	reducer := newParallelRoundReducer(ex, req, entries, candidates, nil)
	opened, err := reducer.Reduce(ctx, nil, []parallelArmOutcome{winner, loser})
	require.NoError(t, err, "the winner is still served after a loser-cleanup panic")
	require.NotNil(t, opened.ready)

	// The winner's bridge reports the loser goroutine's outcome; that is where a
	// race-level loser-cleanup failure becomes visible to the caller.
	bridge, ok := opened.ready.session.inner.(*parallelBridgeStream)
	require.True(t, ok, "a race with a losing arm installs the bridge stream")
	select {
	case cleanupErr := <-bridge.losersDone:
		require.Error(t, cleanupErr, "the loser-cleanup panic must be reported, not swallowed")
		var pe *safety.PanicError
		require.ErrorAs(t, cleanupErr, &pe, "the reported loser-cleanup failure dropped its typed identity: %v", cleanupErr)
		require.Equal(t, "parallel_cancel_losers", pe.Operation())
	case <-time.After(loserCleanupPanicTimeout):
		t.Fatal("the losing arm's cleanup outcome was never reported")
	}
}

// TestParallelRaceLoserCleanup_ContainedPanicIsNotRetried pins the retry
// predicate. Only a panic that escaped the disposition may be retried: a
// disposition can also *return* an already-contained panic (a provider close
// that panicked is reported through the attempt's own result), and retrying
// that would run the disposition again for no reason.
func TestParallelRaceLoserCleanup_ContainedPanicIsNotRetried(t *testing.T) {
	t.Parallel()

	ex := TestExecutor()
	stream := &containedPanicStream{}
	// A candidate with no transaction and no ready attempt takes the
	// fresh-session branch, whose terminal is rebuilt on every call.
	leg := &parallelLeg{
		cand:     routing.AttemptCandidate{Primary: routing.Primary{Backend: "no-tx", Model: "m"}, Key: "no-tx:m"},
		stream:   stream,
		boundary: ex.newLocalBoundaryAccumulator(),
	}

	err := ex.releaseLosers(context.Background(), nil, []*parallelLeg{leg})
	// The contained close panic is reported through the attempt's own result. It
	// must not be mistaken for an escaping panic and re-disposed.
	require.Error(t, err, "the attempt reports its contained close failure")
	var pe *safety.PanicError
	require.ErrorAs(t, err, &pe)
	require.Equal(t, "backend_stream_close", pe.Operation(),
		"the retry must not re-run the disposition: a second pass would report its own operation")

	require.Equal(t, 1, stream.closes, "a disposition that returned a panic error must close the stream once")
}

type containedPanicStream struct {
	closes int
}

func (*containedPanicStream) Recv(context.Context) (aipapi.Event, error) {
	return aipapi.Event{}, io.EOF
}

func (*containedPanicStream) Cancel(context.Context, aipapi.CancelCause) aipapi.CancelResult {
	return aipapi.CancelResult{}
}

func (s *containedPanicStream) Close() error {
	s.closes++
	panic("close panic")
}

type loserWatchLogHandler struct {
	slog.Handler
	entered chan struct{}
	release <-chan struct{}
}

func (h loserWatchLogHandler) Handle(_ context.Context, record slog.Record) error {
	if record.Message == "executor: isolated panic in parallel race loser watch" {
		close(h.entered)
		<-h.release
		panic("log sink panic")
	}
	return nil
}

func TestParallelRaceLoserWatch_DisposesBeforeReportingPanic(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		rec := new(loserCleanupRecorder)
		leg := losingLegWithReady(rec, "loser-watch")
		entered := make(chan struct{})
		release := make(chan struct{})
		defer close(release)
		ex := TestExecutor()
		ex.Log = slog.New(loserWatchLogHandler{
			Handler: slog.NewTextHandler(io.Discard, nil),
			entered: entered,
			release: release,
		})
		parent := withParallelCrashPanic(t.Context(), panicAtStageOnce(parallelCrashLoserWatchDispose, "loser watch panic"))
		raceCtx, raceCancel := context.WithCancel(parent)
		readsFinished := make(chan struct{})
		close(readsFinished)

		_, done := ex.watchParallelLoserArm(raceCtx, parent, leg.ready, leg, readsFinished)
		raceCancel()
		synctest.Wait()

		select {
		case <-entered:
		default:
			t.Fatal("the watcher did not report its recovered panic to the handler")
		}
		select {
		case <-done:
		default:
			t.Fatal("the handler blocked completion of the losing arm")
		}
		records := rec.snapshot()
		require.Len(t, records, 1)
		require.Equal(t, leg.bleg.BLegID, records[0].BLegID)
	})
}

func TestParallelRaceLoserCleanup_TerminalAbortKeepsCleanupPanic(t *testing.T) {
	t.Parallel()

	rec := new(loserCleanupRecorder)
	leg := losingLegWithReady(rec, "terminal-abort")
	leg.stream = aipapi.NewFixedEventStream(nil)
	reducer := newParallelRoundReducer(TestExecutor(), openNextRequest{}, []legEntry{{cand: leg.cand}}, nil, nil)
	decisionErr := errors.New("decision owner failed")
	reducer.terminalErr = decisionErr
	ctx := withParallelCrashPanic(t.Context(), panicAtStageOnce(parallelCrashLoserDispose, "loser dispose panic"))

	opened, err := reducer.Reduce(ctx, nil, []parallelArmOutcome{{cand: leg.cand, ready: leg.ready, armLeg: leg}})
	require.Nil(t, opened.ready)
	require.ErrorIs(t, err, decisionErr)
	var pe *safety.PanicError
	require.ErrorAs(t, err, &pe)
	require.Equal(t, "parallel_race_loser_dispose", pe.Operation())
	require.Len(t, rec.snapshot(), 1)
}

// newLoserCleanupSession builds a terminal-capable session for the reducer rows.
func newLoserCleanupSession(rec *loserCleanupRecorder, cand routing.AttemptCandidate, blegID string) *attemptSession {
	session := &attemptSession{
		terminal: newStreamTerminal(sdkterminal.ScopeAttempt),
		bleg:     b2bua.BLegRecord{BLegID: blegID},
		cand:     cand,
	}
	session.observeBillingLeg = rec.record
	return session
}

// TestParallelRaceLoserWatch_RecoveryHonoursWinnerAndEvidence pins the recovery's
// parity with the normal disposition. The losing arm's owner is the only path
// that terminalizes that arm, so its recovery must repeat the guarded sequence
// instead of disposing blindly: an arm that won while the disposition was
// interrupted must not be terminalized as a race loser, and the provider cost
// that landed during the interruption must reach the terminal record.
func TestParallelRaceLoserWatch_RecoveryHonoursWinnerAndEvidence(t *testing.T) {
	t.Parallel()

	run := func(t *testing.T, interrupt func(*parallelLeg)) []usageevidence.CallLegUsageRecord {
		t.Helper()
		rec := new(loserCleanupRecorder)
		leg := losingLegWithReady(rec, "loser-watch-recovery")
		ex := TestExecutor()
		var once sync.Once
		parent := withParallelCrashPanic(context.Background(), func(stage parallelCrashStage) {
			if stage != parallelCrashLoserWatchDispose {
				return
			}
			once.Do(func() {
				interrupt(leg)
				panic("loser watch panic")
			})
		})

		raceCtx, raceCancel := context.WithCancel(parent)
		readsFinished := make(chan struct{})
		close(readsFinished)

		stop, done := ex.watchParallelLoserArm(raceCtx, parent, leg.ready, leg, readsFinished)
		require.NotNil(t, stop)
		raceCancel()

		select {
		case <-done:
		case <-time.After(loserCleanupPanicTimeout):
			t.Fatal("the losing arm's cancellation owner never finished")
		}
		return rec.snapshot()
	}

	t.Run("arm_became_winner", func(t *testing.T) {
		t.Parallel()
		records := run(t, func(leg *parallelLeg) { leg.winner.Store(true) })
		require.Empty(t, records,
			"recovery terminalized an arm that became the winner: %+v", records)
	})

	t.Run("late_provider_cost", func(t *testing.T) {
		t.Parallel()
		records := run(t, func(leg *parallelLeg) {
			leg.observedUsage.Store(parallelWinnerObservedUsage())
		})
		require.Len(t, records, 1, "the arm must terminalize exactly once")
		require.True(t, records[0].Evidence.Cost.Present,
			"recovery dropped the provider cost observed during the interruption: %+v", records[0].Evidence)
		require.Equal(t, int64(125), records[0].Evidence.Cost.NanoUnits)
	})
}
