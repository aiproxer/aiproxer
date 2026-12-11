package runtime

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/response"
	sdkterminal "github.com/aiproxer/aiproxer/pkg/aipsdk/terminal"
	"github.com/stretchr/testify/require"
)

type selectedAssemblyObserver struct {
	emitTestObserverFactory
	entered, release chan struct{}
	opens            atomic.Int32
}

func (f *selectedAssemblyObserver) Open(ctx context.Context, meta response.StreamMeta, svc response.Services) (response.StreamObserver, error) {
	if f.opens.Add(1) == 1 {
		close(f.entered)
		<-f.release
	}
	return f.emitTestObserverFactory.Open(ctx, meta, svc)
}

func TestSelectedWithdrawal_AssemblyRecovers(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ex := TestExecutor()
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	require.NoError(t, err)
	ex.Store = store
	bus := hooks.New(hooks.Config{})
	ex.Bus = bus
	observer := &selectedAssemblyObserver{entered: make(chan struct{}), release: make(chan struct{})}
	defer close(observer.release)
	ex.RuntimeSnapshot = extensions.NewRequestRuntimeSnapshot(bus, extensions.SnapshotOptions{
		FeaturePlanes: freezeBundle(testFeatureBundle{StreamObserverFactories: []response.StreamObserverFactory{observer}}),
	})
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	ex.ALegLifecycle = coord
	primary := &spyLoserStream{}
	var fallback atomic.Int32
	ex.Backends = map[string]execbackend.Backend{
		"primary": {Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming), Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			return primary, nil
		}},
		"fallback": {Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming), Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			fallback.Add(1)
			return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: "survivor"}, {Kind: aipapi.EventResponseFinished}}), nil
		}},
	}
	type outcome struct {
		stream aipapi.EventStream
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		s, err := ex.Execute(ctx, &aipapi.Call{Route: aipapi.RouteIntent{Selector: "primary:model|fallback:model"}, Items: []aipapi.Item{textMessageItem(aipapi.RoleUser, "hi")}})
		done <- outcome{s, err}
	}()
	select {
	case <-observer.entered:
	case <-ctx.Done():
		t.Fatal("stream assembly did not reach observer")
	}
	rows := coord.Snapshot()
	require.Len(t, rows, 1)
	require.Len(t, rows[0].BLegs, 1)
	require.Equal(t, "opened", rows[0].BLegs[0].State)
	withdrawn := make(chan error, 1)
	go func() {
		result, err := coord.TerminateBLeg(ctx, rows[0].ALegID, rows[0].BLegs[0].ID)
		if !result.Accepted {
			withdrawn <- leglifecycle.ErrBLegInactive
			return
		}
		withdrawn <- err
	}()
	require.Eventually(t, func() bool {
		live := coord.Snapshot()
		return len(live) == 1 && len(live[0].BLegs) == 0
	}, time.Second, time.Millisecond)
	observer.release <- struct{}{}
	select {
	case err := <-withdrawn:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("withdrawal did not finish")
	}
	select {
	case got := <-done:
		require.NoError(t, got.err)
		require.NotNil(t, got.stream)
		defer func() { _ = got.stream.Close() }()
		ev, err := got.stream.Recv(ctx)
		require.NoError(t, err)
		require.Equal(t, "survivor", ev.Delta)
	case <-ctx.Done():
		t.Fatal("execution did not recover")
	}
	require.EqualValues(t, 1, fallback.Load())
	cancels, closes, cause := primary.counts()
	require.Equal(t, 1, cancels)
	require.Equal(t, 1, closes)
	require.Equal(t, leglifecycle.OperatorCancelCause(), cause)
}

func TestSelectedWithdrawal_ParallelDecisionBeforeBridgeReplans(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ex := TestExecutor()
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	require.NoError(t, err)
	ex.Store = store
	ex.Bus = hooks.New(hooks.Config{})
	leg, err := store.CreateALeg(ctx, "withdraw-race-winner")
	require.NoError(t, err)
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	a := coord.StartObservedALeg(leg.ALegID, false, leglifecycle.LiveFacts{})
	defer a.End()
	otherEntered := make(chan struct{})
	var otherOpens atomic.Int32
	ex.Backends = map[string]execbackend.Backend{
		"selected": {Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming), Open: func(ctx context.Context, _ aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			select {
			case <-otherEntered:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: "withdrawn"}}), nil
		}},
		"survivor": {Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming), Open: func(ctx context.Context, _ aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			if otherOpens.Add(1) == 1 {
				close(otherEntered)
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: "survivor"}}), nil
		}},
	}
	req := authorityOpenRequest(t, leg.ALegID, &attemptBudget{max: 10})
	req.reqFacts.aScope = a
	candidates := []routing.AttemptCandidate{
		{Primary: routing.Primary{Backend: "selected", Model: "m"}, Key: "selected:m"},
		{Primary: routing.Primary{Backend: "survivor", Model: "m"}, Key: "survivor:m"},
	}
	accepted := make(chan leglifecycle.BLegTerminationResult, 1)
	gated := withParallelCrashPanic(ctx, func(stage parallelCrashStage) {
		if stage == parallelCrashCoordinatorAccepted {
			for _, row := range coord.Snapshot() {
				for _, b := range row.BLegs {
					if b.Backend == "selected" {
						result, _ := coord.TerminateBLeg(ctx, row.ALegID, b.ID)
						accepted <- result
						return
					}
				}
			}
		}
	})
	out, err := ex.tryOpenParallelGroup(gated, req, candidates, nil, "", false)
	require.NoError(t, err)
	select {
	case result := <-accepted:
		require.True(t, result.Accepted)
	default:
		t.Fatal("winner was not withdrawn at decision boundary")
	}
	require.Nil(t, out.ready)
	require.Contains(t, req.progress.excluded, "selected:m")
	require.NotContains(t, req.progress.excluded, "survivor:m")
	require.NoError(t, req.progress.getFailures().ParallelFailure)
	out, err = ex.tryOpenParallelGroup(ctx, req, candidates[1:], nil, "", false)
	require.NoError(t, err)
	require.NotNil(t, out.ready)
	defer out.ready.Dispose(ctx, nil)
	require.Equal(t, "survivor", out.ready.Candidate().Primary.Backend)
	require.EqualValues(t, 2, otherOpens.Load())
}

func TestSelectedWithdrawal_ParallelNoWinner(t *testing.T) {
	for _, stage := range []string{"before-open", "open-error", "late-open", "ready-offer"} {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			ex, _, backend, aLegID := newAuthorityRuntimeTestExecutorWithStore(t, nil)
			coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
			a := coord.StartObservedALeg(aLegID, false, leglifecycle.LiveFacts{})
			defer a.End()
			var accepted atomic.Bool
			withdraw := func() {
				for _, row := range coord.Snapshot() {
					for _, leg := range row.BLegs {
						if leg.Model == "model-1" {
							res, _ := coord.TerminateBLeg(ctx, row.ALegID, leg.ID)
							accepted.Store(res.Accepted)
							return
						}
					}
				}
			}
			if stage == "before-open" {
				ex.AttemptGuard = adminDisableGuard{disable: withdraw}
			}
			backend.openFn = func(ctx context.Context, _ aipapi.Call, cand routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				if cand.Primary.Model == "model-1" {
					switch stage {
					case "open-error":
						withdraw()
						return nil, ctx.Err()
					case "late-open":
						withdraw()
					}
				}
				return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: "survivor"}}), nil
			}
			if stage == "ready-offer" {
				ctx = withParallelCrashPanic(ctx, func(stage parallelCrashStage) {
					if stage == parallelCrashCoordinatorOffer {
						withdraw()
					}
				})
			}
			maxAttempts := 2
			if stage == "before-open" {
				maxAttempts = 1
			} else {
				ex.AdminExclusions = func() routing.AdminExclusions {
					return routing.AdminExclusions{BackendModels: map[routing.BackendModel]struct{}{{Backend: "backend-1", Model: "model-2"}: {}}}
				}
			}
			budget := &attemptBudget{max: maxAttempts}
			req := authorityOpenRequest(t, aLegID, budget)
			req.reqFacts.aScope = a
			candidates := []routing.AttemptCandidate{
				{Primary: routing.Primary{Backend: "backend-1", Model: "model-1"}, Key: "backend-1:model-1", Handicap: time.Hour},
				{Primary: routing.Primary{Backend: "backend-1", Model: "model-2"}, Key: "backend-1:model-2"},
			}
			out, err := ex.tryOpenParallelGroup(ctx, req, candidates, nil, "", false)
			require.NoError(t, err)
			require.Nil(t, out.ready)
			require.True(t, accepted.Load())
			require.NoError(t, req.progress.getFailures().ParallelFailure)
			require.Contains(t, req.progress.excluded, candidates[0].Key)
			require.NoError(t, a.Err())
			if stage == "before-open" {
				require.Zero(t, backend.openCalls.Load())
				require.Zero(t, budget.usedNow())
				require.NotContains(t, req.progress.excluded, candidates[1].Key)
				ex.AttemptGuard = nil
				out, err = ex.tryOpenParallelGroup(ctx, req, candidates[1:], nil, "", false)
				require.NoError(t, err)
				require.NotNil(t, out.ready)
				defer out.ready.Dispose(ctx, nil)
				require.Equal(t, "model-2", out.ready.Candidate().Primary.Model)
				require.EqualValues(t, 1, backend.openCalls.Load())
				require.Equal(t, 1, budget.usedNow())
			} else {
				require.EqualValues(t, 1, backend.openCalls.Load())
				require.Equal(t, 1, budget.usedNow())
				require.Contains(t, req.progress.excluded, candidates[1].Key)
			}
		})
	}
}

func TestSelectedWithdrawal_ParallelPreservesRealFailure(t *testing.T) {
	ex := TestExecutor()
	req := authorityOpenRequest(t, "withdraw-failure", &attemptBudget{max: 2})
	selected := routing.AttemptCandidate{Key: "selected:m"}
	failed := routing.AttemptCandidate{Key: "failed:m"}
	r := newParallelRoundReducer(ex, req, []legEntry{{cand: selected}, {cand: failed}}, []routing.AttemptCandidate{selected, failed}, nil)
	_, err := r.Reduce(t.Context(), nil, []parallelArmOutcome{{cand: selected, failErr: leglifecycle.ErrBLegWithdrawn}, {cand: failed, failErr: errors.New("provider unavailable")}})
	require.NoError(t, err)
	require.ErrorContains(t, req.progress.getFailures().ParallelFailure, "failed:m")
	require.NotContains(t, req.progress.getFailures().ParallelFailure.Error(), "selected:m")
}

type selectedFinishBarrier struct {
	aipapi.ManagedEventStream
	entered, release chan struct{}
}

func (s *selectedFinishBarrier) Close() error {
	close(s.entered)
	<-s.release
	return s.ManagedEventStream.Close()
}

func TestSelectedWithdrawal_NormalClaimWinsBeforeCleanup(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	terminal, stream, attempt, authority, _, _ := newTask91TerminalPathHarness(t, 0)
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{CancelTimeout: 20 * time.Millisecond})
	a := coord.StartObservedALeg(attempt.bleg.ALegID, false, leglifecycle.LiveFacts{})
	defer a.End()
	attempt.aScope = a
	terminal.aLegEndAuthority = &aLegEndAuthority{scope: a, mode: aLegEndBase}
	_, permit, err := a.BeginBLegLaunch(ctx, attempt.bleg.BLegID)
	require.NoError(t, err)
	attempt.bindLaunchPermit(permit)
	_, err = permit.Commit(attempt.lifecycleHandle())
	require.NoError(t, err)
	require.True(t, permit.TryMarkBridged())
	backend := &selectedFinishBarrier{
		ManagedEventStream: aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: "done"}, {Kind: aipapi.EventResponseFinished}}),
		entered:            make(chan struct{}), release: make(chan struct{}),
	}
	defer close(backend.release)
	attempt.storeInner(backend)
	_, err = stream.Recv(ctx)
	require.NoError(t, err)
	type received struct {
		ev  aipapi.Event
		err error
	}
	done := make(chan received, 1)
	go func() { ev, err := stream.Recv(ctx); done <- received{ev, err} }()
	select {
	case <-backend.entered:
	case <-ctx.Done():
		t.Fatal("normal cleanup not entered")
	}
	result, withdrawErr := coord.TerminateBLeg(ctx, attempt.bleg.ALegID, attempt.bleg.BLegID)
	backend.release <- struct{}{}
	require.NoError(t, withdrawErr)
	require.False(t, result.Accepted, "normal terminal claim already won")
	select {
	case got := <-done:
		require.NoError(t, got.err)
		require.Equal(t, aipapi.EventResponseFinished, got.ev.Kind)
	case <-ctx.Done():
		t.Fatal("normal finish did not complete")
	}
	outcome, ok := terminal.requestTerminal().Owner().Outcome()
	require.True(t, ok)
	require.Equal(t, sdkterminal.CommandNormalFinish, outcome.Command)
	require.EqualValues(t, 1, authority.settleCalls.Load())
}
