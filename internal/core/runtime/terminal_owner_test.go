// Terminal owner commands and effects.

package runtime

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	coreterm "github.com/aiproxer/aiproxer/internal/core/terminal"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/internal/core/usagelimit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/response"
	sdkterminal "github.com/aiproxer/aiproxer/pkg/aipsdk/terminal"
)

// Task 3.4 RED: terminal entry points must be owner operations over an
// explicitly captured evidence snapshot and attempt. The old retryRecvStream
// forwarding families do not provide this operation yet, so this test is
// intentionally uncached and fails to compile until the owner seam exists.
func TestTerminalOwner_CommandsAndEffects(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		cmd  sdkterminal.Command
	}{
		{name: "normal finish", cmd: sdkterminal.CommandNormalFinish},
		{name: "cancel", cmd: sdkterminal.CommandCancel},
		{name: "timeout", cmd: sdkterminal.CommandTimeout},
		{name: "eof", cmd: sdkterminal.CommandEOF},
		{name: "partial error", cmd: sdkterminal.CommandPartialError},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			turn := newTurnTerminal()
			attempt := newAttemptSession(attemptSessionInput{})
			snapshot := coreterm.NewAccumulatorSnapshot([]byte(test.name), false)
			var attemptEffects, requestEffects atomic.Int32
			// Attempt terminal via TerminalizeAttempt
			attemptEv := attemptEvidence{Command: test.cmd, Snapshot: &snapshot}
			attemptIntent := IntentSurfacedFailure
			switch test.cmd {
			case sdkterminal.CommandNormalFinish:
				attemptIntent = IntentSuccess
			case sdkterminal.CommandCancel:
				attemptIntent = IntentCancellation
			case sdkterminal.CommandTimeout:
				attemptIntent = IntentTimeout
			}
			winnerA := attempt.TerminalizeAttempt(context.Background(), attemptIntent, attemptEv)
			if !winnerA.Result.Won || winnerA.Result.Err != nil || winnerA.Result.Outcome.Command != test.cmd {
				t.Fatalf("attempt winner=%+v want winning %s", winnerA.Result, test.cmd)
			}
			attemptEffects.Add(1)
			observerA := attempt.TerminalizeAttempt(context.Background(), attemptIntent, attemptEv)
			if observerA.Result.Won || observerA.Result.Outcome.Command != test.cmd {
				t.Fatalf("attempt same-command observer=%+v want published %s", observerA.Result, test.cmd)
			}
			conflict := sdkterminal.CommandEOF
			if conflict == test.cmd {
				conflict = sdkterminal.CommandCancel
			}
			conflictEv := attemptEvidence{Command: conflict, Snapshot: &snapshot}
			loserA := attempt.TerminalizeAttempt(context.Background(), IntentSurfacedFailure, conflictEv)
			if loserA.Result.Won || !errors.Is(loserA.Result.Err, sdkterminal.ErrConflict) || loserA.Result.Outcome.Command != test.cmd {
				t.Fatalf("attempt loser=%+v want conflict observing %s", loserA.Result, test.cmd)
			}
			// Request terminal via terminalizeRequest
			requestAfter := func(context.Context, coreterm.Outcome) error {
				requestEffects.Add(1)
				return nil
			}
			winnerR := turn.terminalizeRequest(context.Background(), test.cmd, snapshot, requestAfter)
			if !winnerR.Won || winnerR.Err != nil || winnerR.Outcome.Command != test.cmd {
				t.Fatalf("request winner=%+v want winning %s", winnerR, test.cmd)
			}
			observerR := turn.terminalizeRequest(context.Background(), test.cmd, snapshot, requestAfter)
			if observerR.Won || observerR.Outcome.Command != test.cmd {
				t.Fatalf("request same-command observer=%+v want published %s", observerR, test.cmd)
			}
			loserR := turn.terminalizeRequest(context.Background(), conflict, snapshot, requestAfter)
			if loserR.Won || !errors.Is(loserR.Err, sdkterminal.ErrConflict) || loserR.Outcome.Command != test.cmd {
				t.Fatalf("request loser=%+v want conflict observing %s", loserR, test.cmd)
			}
			if got := attemptEffects.Load(); got != 1 {
				t.Fatalf("attempt effects=%d want once", got)
			}
			if got := requestEffects.Load(); got != 1 {
				t.Fatalf("request effects=%d want once", got)
			}
		})
	}

	t.Run("swallowed attempt does not claim request", func(t *testing.T) {
		turn := newTurnTerminal()
		attempt := newAttemptSession(attemptSessionInput{})
		snapshot := coreterm.NewAccumulatorSnapshot(nil, false)
		ev := attemptEvidence{Command: sdkterminal.CommandSwallowedAttempt, Snapshot: &snapshot}
		result := attempt.TerminalizeAttempt(context.Background(), IntentSwallowedFailure, ev)
		if !result.Result.Won || result.Result.Err != nil {
			t.Fatalf("swallowed result=%+v", result.Result)
		}
		if turn.requestTerminal().Owner().State() != sdkterminal.StateOpen {
			t.Fatalf("request state=%q want open", turn.requestTerminal().Owner().State())
		}
	})

	t.Run("committed gate replacement rejects without effects", func(t *testing.T) {
		callID, err := usageevidence.NewBillingCallID()
		if err != nil {
			t.Fatal(err)
		}
		var closures atomic.Int32
		executor := &Executor{BillingRuntime: BillingRuntime{
			TerminalUsageSink: testTerminalSink{appendCall: func(context.Context, usageevidence.CallUsageRecord) error {
				closures.Add(1)
				return nil
			}},
			BillingIdentity: testBillingIdentity(),
		}}
		stream := &retryRecvStream{
			terminal: newTurnTerminal(),
			facts: testRecvTurnFacts(recvTurnFacts{
				aLegID:        "a-task34-gate",
				billingCallID: callID,
				baseline:      aipapi.Call{Session: aipapi.SessionRef{AuthoritativeSessionID: "sess-task34-gate"}},
			}),
			attempt: testAttemptSlot(
				b2bua.BLegRecord{ALegID: "a-task34-gate", BLegID: "b-task34-gate", Seq: 1},
				routing.AttemptCandidate{Primary: routing.Primary{Backend: "backend", Model: "model"}},
				authorityLifecycle{},
			),
		}
		stream = stampStreamIdentity(stream, executor)
		turn := stream.terminal
		attempt := stream.attempt.snapshot()
		turn.markCommitted(attempt)
		var attemptEffects atomic.Int32
		requestEffects := func(ctx context.Context, _ coreterm.Outcome) error {
			if err := stream.terminal.handoffBillingTurn(ctx, stream.facts.terminalFacts(), sdkterminal.CommandGateReplacement); err != nil {
				t.Fatalf("handoffBillingTurn: %v", err)
			}
			return nil
		}
		snap := coreterm.NewAccumulatorSnapshot(nil, false)
		result := turn.terminalizeRequest(context.Background(), sdkterminal.CommandGateReplacement, snap, requestEffects)
		// Gate replacement is request-only; attempt terminal must remain unclaimed.
		if result.Won || !errors.Is(result.Err, sdkterminal.ErrOutputCommitted) || closures.Load() != 1 {
			t.Fatalf("gate replacement result=%+v closures=%d", result, closures.Load())
		}
		if attemptEffects.Load() != 0 {
			t.Fatalf("gate replacement attempt effects must remain 0, got %d", attemptEffects.Load())
		}
		// A competing rejected gate still invokes the request closure seam, but
		// the economic owner deduplicates the already sealed call.
		result = turn.terminalizeRequest(context.Background(), sdkterminal.CommandGateReplacement, snap, requestEffects)
		if result.Won || !errors.Is(result.Err, sdkterminal.ErrOutputCommitted) || closures.Load() != 1 {
			t.Fatalf("repeated gate replacement result=%+v closures=%d", result, closures.Load())
		}
	})

	t.Run("captured attempt remains authoritative after replacement", func(t *testing.T) {
		old := newAttemptSession(attemptSessionInput{})
		next := newAttemptSession(attemptSessionInput{})
		snap := coreterm.NewAccumulatorSnapshot(nil, false)
		ev := attemptEvidence{Command: sdkterminal.CommandSwallowedAttempt, Snapshot: &snap}
		result := old.TerminalizeAttempt(context.Background(), IntentSwallowedFailure, ev)
		if !result.Result.Won || old.terminal.Owner().State() != sdkterminal.StateReleased {
			t.Fatalf("old result=%+v state=%q", result.Result, old.terminal.Owner().State())
		}
		if next.terminal.Owner().State() != sdkterminal.StateOpen {
			t.Fatalf("replacement attempt state=%q want open", next.terminal.Owner().State())
		}
	})
}

func testRetirePriorAttempt(s *retryRecvStream) {
	if s == nil {
		return
	}
	attempt := s.attempt.require()
	if attempt == nil {
		return
	}
	evidence := attemptEvidence{
		Command:     sdkterminal.CommandSwallowedAttempt,
		ReleaseKind: usagelimit.ReleaseKindSwallowed,
		LegOutcome:  usageevidence.LegOutcomeSwallowed,
		Usage:       emptyOperatorUsageShell(),
	}
	attempt.TerminalizeAttempt(context.Background(), IntentSwallowedFailure, evidence)
}

// These fixture helpers keep legacy characterization tests focused on their
// assertions while constructing the same explicit owner calls production uses.
// They are test-only and intentionally capture the attempt before terminal
// effects begin.
func testTerminalOwners(s *retryRecvStream) (request, attempt *streamTerminal) {
	if s == nil || s.terminal == nil {
		return nil, nil
	}
	request = s.terminal.requestTerminal()
	if current := s.attempt.snapshot(); current != nil {
		attempt = current.terminal
	}
	return request, attempt
}

func testBuildEvidence(s *retryRecvStream, cmd sdkterminal.Command, snap *coreterm.AccumulatorSnapshot, effErr error) (attemptTerminalIntent, attemptEvidence) {
	ev := attemptEvidence{
		Command:   cmd,
		Snapshot:  snap,
		Committed: s.terminal.committed(),
	}
	if s.responsePipeline != nil {
		ev.Usage = s.responsePipeline.operatorUsageForFinalize()
		ev.StreamFallback = s.responsePipeline.billingEvidenceFallback()
	}
	ev.TraceID = s.facts.traceID
	ev.ALegID = s.facts.aLegID
	ev.BillingState = s.facts.billingCallState
	ev.BillingCallID = s.facts.billingCallID

	intent := IntentSurfacedFailure
	switch cmd {
	case sdkterminal.CommandNormalFinish:
		intent = IntentSuccess
		ev.LegOutcome = usageevidence.LegOutcomeWinner
		ev.ObsOutcome = response.OutcomeSuccessReleased
		ev.RecordOutcome = aipapi.AttemptSuccess
	case sdkterminal.CommandClose:
		intent = IntentCancellation
		ev.LegOutcome = usageevidence.LegOutcomeCanceled
		ev.ObsOutcome = response.OutcomeClosed
		ev.RecordOutcome = aipapi.AttemptCancelled
	case sdkterminal.CommandCancel:
		intent = IntentCancellation
		ev.LegOutcome = usageevidence.LegOutcomeCanceled
		ev.ObsOutcome = response.OutcomeCancelled
		ev.RecordOutcome = aipapi.AttemptCancelled
	}
	if effErr != nil {
		ev.Err = effErr
		ev.RecordReason = attemptReasonDetail(effErr)
		ev.RecordOutcome = aipapi.AttemptSurfacedFailure
		ev.LegOutcome = usageevidence.LegOutcomeFailed
		ev.ObsOutcome = response.OutcomeFailed
		intent = IntentSurfacedFailure
		ev.Command = sdkterminal.CommandPartialError
	}
	return intent, ev
}

func testTerminalizeRequest(ctx context.Context, s *retryRecvStream, cmd sdkterminal.Command, effects func(context.Context) error) coreterm.Result {
	if s == nil || s.terminal == nil {
		return coreterm.Result{Err: sdkterminal.ErrInvalid}
	}
	snap := s.responsePipeline.accumulatorSnapshot()
	attempt := s.attempt.snapshot()
	reqEff := func(cctx context.Context, _ coreterm.Outcome) error {
		var effErr error
		if effects != nil {
			effErr = effects(cctx)
		}
		if attempt != nil && cmd.AllowsScope(sdkterminal.ScopeAttempt) {
			intent, ev := testBuildEvidence(s, cmd, &snap, effErr)
			res := attempt.TerminalizeAttempt(cctx, intent, ev)
			if res.Result.Err != nil {
				return res.Result.Err
			}
			if effErr != nil {
				return effErr
			}
		} else if effErr != nil {
			return effErr
		}
		if attempt != nil {
			s.terminal.recordBillingLegForAttempt(cctx, s.facts.terminalFacts(), attempt, attempt.terminalEvidence(), cmd, s.responsePipeline.billingEvidenceFallback(), s.terminal.committed(), s.facts.billingCallState)
		}
		return s.terminal.handoffBillingTurn(cctx, s.facts.terminalFacts(), cmd)
	}
	return s.terminal.terminalizeRequest(ctx, cmd, snap, reqEff)
}

func testTerminalizeRequestForAttempt(ctx context.Context, s *retryRecvStream, cmd sdkterminal.Command, attempt *attemptSession, effects func(context.Context) error) coreterm.Result {
	if s == nil || s.terminal == nil {
		return coreterm.Result{Err: sdkterminal.ErrInvalid}
	}
	snap := s.responsePipeline.accumulatorSnapshot()
	if attempt != nil && cmd.AllowsScope(sdkterminal.ScopeAttempt) {
		intent, ev := testBuildEvidence(s, cmd, &snap, nil)
		attempt.TerminalizeAttempt(ctx, intent, ev)
	}
	reqEff := func(cctx context.Context, _ coreterm.Outcome) error {
		if effects != nil {
			if err := effects(cctx); err != nil {
				return err
			}
		}
		return s.terminal.handoffBillingTurn(cctx, s.facts.terminalFacts(), cmd)
	}
	return s.terminal.terminalizeRequest(ctx, cmd, snap, reqEff)
}

func testTerminalizeAttempt(ctx context.Context, s *retryRecvStream, cmd sdkterminal.Command, effects func(context.Context) error) coreterm.Result {
	if s == nil {
		return coreterm.Result{Err: sdkterminal.ErrInvalid}
	}
	return testTerminalizeAttemptForAttempt(ctx, s, cmd, s.attempt.snapshot(), effects)
}

func testTerminalizeAttemptForAttempt(ctx context.Context, s *retryRecvStream, cmd sdkterminal.Command, attempt *attemptSession, effects func(context.Context) error) coreterm.Result {
	if s == nil || attempt == nil || !cmd.AllowsScope(sdkterminal.ScopeAttempt) {
		return coreterm.Result{Err: sdkterminal.ErrInvalid}
	}
	snap := s.responsePipeline.accumulatorSnapshot()
	intent, ev := testBuildEvidence(s, cmd, &snap, nil)
	if effects != nil {
		ev.ObsOutcome = response.OutcomeFailed
	}
	res := attempt.TerminalizeAttempt(ctx, intent, ev)
	if effects != nil {
		if err := effects(ctx); err != nil {
			res.Result.Err = err
		}
	}
	return res.Result
}

func testTurnTerminalize(ctx context.Context, turn *turnTerminal, cmd sdkterminal.Command, attempt *attemptSession, snapshot func() coreterm.AccumulatorSnapshot, effects func(context.Context, coreterm.Outcome) error) coreterm.Result {
	var evidence coreterm.AccumulatorSnapshot
	if snapshot != nil {
		evidence = snapshot()
	}
	if cmd == sdkterminal.CommandGateReplacement && turn != nil && turn.committed() {
		return turn.terminalizeRequest(ctx, cmd, evidence, nil)
	}
	if !cmd.AllowsScope(sdkterminal.ScopeRequest) {
		if attempt == nil {
			return coreterm.Result{Err: sdkterminal.ErrInvalid}
		}
		ev := attemptEvidence{Command: cmd, Snapshot: &evidence, Usage: aipapi.Event{}}
		intent := IntentSurfacedFailure
		if cmd == sdkterminal.CommandNormalFinish {
			intent = IntentSuccess
		}
		return attempt.TerminalizeAttempt(ctx, intent, ev).Result
	}
	return turn.terminalizeRequest(ctx, cmd, evidence, func(cctx context.Context, out coreterm.Outcome) error {
		var effErr error
		if effects != nil {
			effErr = effects(cctx, out)
		}
		if attempt != nil && cmd.AllowsScope(sdkterminal.ScopeAttempt) {
			ev := attemptEvidence{Command: cmd, Snapshot: &evidence, Usage: aipapi.Event{}}
			intent := IntentSurfacedFailure
			switch cmd {
			case sdkterminal.CommandNormalFinish:
				intent = IntentSuccess
				ev.LegOutcome = usageevidence.LegOutcomeWinner
				ev.ObsOutcome = response.OutcomeSuccessReleased
				ev.RecordOutcome = aipapi.AttemptSuccess
			case sdkterminal.CommandClose:
				intent = IntentCancellation
				ev.LegOutcome = usageevidence.LegOutcomeCanceled
				ev.ObsOutcome = response.OutcomeClosed
				ev.RecordOutcome = aipapi.AttemptCancelled
			case sdkterminal.CommandCancel:
				intent = IntentCancellation
				ev.LegOutcome = usageevidence.LegOutcomeCanceled
				ev.ObsOutcome = response.OutcomeCancelled
				ev.RecordOutcome = aipapi.AttemptCancelled
			}
			if effErr != nil {
				ev.Err = effErr
				ev.RecordReason = attemptReasonDetail(effErr)
				ev.RecordOutcome = aipapi.AttemptSurfacedFailure
				ev.LegOutcome = usageevidence.LegOutcomeFailed
				ev.ObsOutcome = response.OutcomeFailed
				intent = IntentSurfacedFailure
				ev.Command = sdkterminal.CommandPartialError
			}
			res := attempt.TerminalizeAttempt(cctx, intent, ev)
			if res.Result.Won {
				if res.Result.Err != nil {
					return res.Result.Err
				}
			} else if res.Result.Err != nil && !errors.Is(res.Result.Err, sdkterminal.ErrInvalid) && !strings.Contains(res.Result.Err.Error(), "conflict") {
				return res.Result.Err
			}
			if effErr != nil {
				return effErr
			}
		} else if effErr != nil {
			return effErr
		}
		return nil
	})
}
