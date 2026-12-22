package runtime

import (
	"context"
	"errors"
	"fmt"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/terminaldecision"
)

func (e *Executor) openInitialStream(ctx context.Context, prep *preparedRequest, plan *routePlanState) (aipapi.EventStream, error) {
	for {
		out, err := attemptOpenOwner{e}.openInitial(ctx, prep, plan)
		if err != nil {
			if out.ready == nil {
				e.notifyCompactionOpenFailed(ctx, prep)
			}
			return nil, err
		}
		stream, err := e.assembleOpened(ctx, prep, plan, out)
		if err == nil {
			return stream, nil
		}
		if !plan.progress.skipWithdrawnReady(ctx, out.ready) {
			return nil, err
		}
	}
}

func (e *Executor) assembleOpened(ctx context.Context, prep *preparedRequest, plan *routePlanState, out openedAttempt) (stream aipapi.EventStream, err error) {
	defer func() {
		if stream == nil {
			out.ready.Dispose(ctx, err)
		}
	}()
	prep.compactionOpenMeta = e.observeCompactionOpened(ctx, prep, out)
	stream, err = streamAssembler{e}.assemble(ctx, prep, plan, out)
	if err != nil {
		e.appendPostOpenFallback(ctx, prep.billingCallState, prep.identity.aLeg.ALegID, out)
	}
	return stream, err
}

func (e *Executor) assembleExecutorStream(ctx context.Context, prep *preparedRequest, plan *routePlanState, out openedAttempt) (aipapi.EventStream, error) {
	return streamAssembler{e}.assemble(ctx, prep, plan, out)
}

// assemble builds the retry-capable recv stream and applies
// interleaved-thinking wrappers when the opened candidate requires them.
func (a streamAssembler) assemble(ctx context.Context, prep *preparedRequest, plan *routePlanState, out openedAttempt) (aipapi.EventStream, error) {
	e := a.Executor
	if prep == nil {
		return nil, errors.New("runtime: nil prepared request for stream assembly")
	}
	prep.ensureRecvTurnFacts(ctx)
	terminal := newTurnTerminalWithALeg(prep.aScope, aLegEndBase)
	if e != nil && e.RuntimeSnapshot != nil && prep.terminalDecisionEnabled {
		terminal.terminalDecisionProvider = e.RuntimeSnapshot.TerminalDecisionProvider()
		terminal.terminalDecisionProviderID, terminal.terminalDecisionProviderHasID = e.RuntimeSnapshot.TerminalDecisionProviderIdentity()
	}
	if prep.call != nil {
		terminal.supportsContinuation = supportsContinuationForCall(*prep.call)
	}
	bindTurnTerminalRuntime(terminal, e)
	responsePipeline := newResponsePipelineWithCompaction(e, compactionResponseStateForBinding(compactionBindingOf(prep)), prep.compactionOpenMeta)
	rsFacts := prep.recvTurnFacts
	rsFacts.captureBoundModelViews(ctx)
	plan.progress.interleaved = out.interleaved
	plan.progress.opener = newReplacementOpener(e, prep.bus, prep.aScope)
	rs := &retryRecvStream{
		facts:            rsFacts,
		attempt:          attemptSlot{},
		responsePipeline: responsePipeline,
		terminal:         terminal,
		recovery:         plan.progress,
	}
	responsePipeline.continuationObserver, _ = routing.ContinuationSurfaceObserverFromContext(ctx)
	terminal.spillRelease = spill.ReleaseCallback(ctx)
	terminal.continuationTransaction = func(cctx context.Context, intent terminaldecision.ContinuationIntent) (bool, error) {
		return runContinuationTransaction(cctx, terminal, rs, intent)
	}
	responsePipeline.bindTerminalSnapshot(func() (bool, bool) {
		return terminal.committed(), terminal.accountingFinalized()
	})
	responsePipeline.bindCustomerUsage(func(ctx context.Context, text string, events []aipapi.Event) aipapi.Event {
		return reconstructCustomerUsageForResponse(ctx, responsePipeline.streamUsage, responsePipeline.log, receiveRequestFacts(rs), rs.attempt.snapshot(), text, events)
	})

	// All fallible assembly before atomic publish.
	if out.ready == nil {
		return nil, errors.New("runtime: nil ready for stream assembly")
	}
	tx := &streamAssemblyTx{
		ready:   out.ready,
		guard:   prep.guard,
		slot:    &rs.attempt,
		aLegEnd: terminal.aLegEndAuthority,
	}
	defer func() {
		if !tx.committed {
			tx.Rollback(ctx, errors.New("initial stream assembly failed before return"))
		}
	}()

	if err := prep.aScope.Err(); errors.Is(err, leglifecycle.ErrOperatorTerminated) {
		return nil, err
	}
	// Fallible preparation: sideband drain and final observation before publish.
	if err := out.ready.Prepare(ctx, rsFacts, responsePipeline, terminal.committed()); err != nil {
		return nil, err
	}

	var stream aipapi.EventStream = rs
	// Determine candidate for wrapper selection without consuming ready.
	cand := out.ready.Candidate()
	turn := openedTurn(out)
	if turn == nil && e != nil && e.interleavedEnabled() {
		turn, _ = e.getOrBeginInterleavedTurn(ctx, requestFacts{
			recvTurnFacts: rsFacts,
			bus:           prep.bus,
			aScope:        prep.aScope,
		}, cand)
	}
	if e.shouldWrapInterleavedThinker(cand, turn) {
		rs.terminal.setInterleavedThinker()
		rs.terminal.deferALegEndToOuter()
		stream = newInterleavedContinuationStream(rs, turn, out.interleaved)
	}

	if err := prep.aScope.Err(); errors.Is(err, leglifecycle.ErrOperatorTerminated) {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if !responsePipeline.continuationSuppressed {
		notifyAttemptContinuationSurface(responsePipeline.continuationObserver, tx.slot.snapshot(), true)
	}

	return stream, nil
}

type streamAssemblyTx struct {
	ready     *readyAttempt
	guard     *preStreamGuard
	slot      *attemptSlot
	aLegEnd   *aLegEndAuthority
	committed bool
}

func (tx *streamAssemblyTx) Commit() error {
	if tx == nil || tx.committed {
		return nil
	}
	if tx.ready == nil {
		return errors.New("runtime: nil ready for commit")
	}
	if tx.slot != nil {
		if _, published := tx.slot.publishReady(tx.ready); !published {
			return fmt.Errorf("runtime: %w", errPublicationClosed)
		}
	}
	tx.committed = true
	if tx.guard != nil {
		release := tx.guard.Handoff()
		if tx.aLegEnd != nil {
			tx.aLegEnd.releaseSecureTurn = release
		}
	}
	return nil
}

func (tx *streamAssemblyTx) Rollback(ctx context.Context, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if tx == nil || tx.committed {
		return
	}
	tx.committed = true
	if tx.ready != nil {
		tx.ready.Dispose(ctx, err)
	}
}

func openedTurn(a openedAttempt) InterleavedTurn {
	return a.turn
}
