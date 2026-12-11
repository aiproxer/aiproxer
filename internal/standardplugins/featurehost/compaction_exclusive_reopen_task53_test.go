package featurehost

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/auxreq"
	"github.com/aiproxer/aiproxer/internal/core/execctx"
	corestate "github.com/aiproxer/aiproxer/internal/core/state"
	featurecontinuity "github.com/aiproxer/aiproxer/internal/plugins/features/compactioncontinuity"
	compactionstate "github.com/aiproxer/aiproxer/internal/plugins/features/compactioncontinuity/state"
	hostcompaction "github.com/aiproxer/aiproxer/internal/standardplugins/featurehost/compaction"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/auxiliary"
	sdkcompaction "github.com/aiproxer/aiproxer/pkg/aipsdk/compaction"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/session"
	aipstate "github.com/aiproxer/aiproxer/pkg/aipsdk/state"
	"github.com/stretchr/testify/require"
)

const (
	reopenSelectorNS  = "aip.compaction-continuity/branch-coordinator/v1"
	reopenSlotNS      = "aip.compaction-continuity/branch-coordinator/v2"
	reopenSelectorKey = "process"
)

type reopenStockStore struct {
	aipstate.Store
	beforePut func(aipstate.Scope, string, string) error
	writes    atomic.Int64
}

func (s *reopenStockStore) Put(ctx context.Context, scope aipstate.Scope, ns, key string, value any, ttl time.Duration) error {
	if s.beforePut != nil {
		if err := s.beforePut(scope, ns, key); err != nil {
			return err
		}
	}
	if err := s.Store.Put(ctx, scope, ns, key, value, ttl); err != nil {
		return err
	}
	s.writes.Add(1)
	return nil
}

func (s *reopenStockStore) exact(ctx context.Context, scope aipstate.Scope, ns, key string, out any) (bool, time.Time, error) {
	return corestate.GetMemWithDeadline(ctx, s.Store, scope, ns, key, out)
}

type reopenJobClient struct {
	auxiliary.BackgroundClient
	submitAttempts                int
	submitted, awaited, forgotten []auxiliary.JobID
}

func (c *reopenJobClient) SubmitCollect(ctx context.Context, req auxiliary.Request, opts auxiliary.SubmitOptions) (auxiliary.JobID, error) {
	c.submitAttempts++
	id, err := c.BackgroundClient.SubmitCollect(ctx, req, opts)
	if err == nil {
		c.submitted = append(c.submitted, id)
	}
	return id, err
}

func (c *reopenJobClient) Await(ctx context.Context, id auxiliary.JobID) (aipapi.Collected, error) {
	c.awaited = append(c.awaited, id)
	return c.BackgroundClient.Await(ctx, id)
}

func (c *reopenJobClient) Forget(id auxiliary.JobID) {
	c.forgotten = append(c.forgotten, id)
	c.BackgroundClient.Forget(id)
}

type reopenDeltaRunner struct {
	enter, release chan struct{}
	executions     atomic.Int32
}

func (r *reopenDeltaRunner) Execute(ctx context.Context, _ *aipapi.Call) (aipapi.EventStream, error) {
	if r.executions.Add(1) == 1 {
		close(r.enter)
	}
	select {
	case <-r.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	const delta = `{"schema_version":1,"base_revision":1,"facts":[],"plan_updates":[],"decision_updates":[{"id":"retained-decision","conflict_key":"runtime.mode","supersedes":[],"statement":"Use bounded mode.","status":"active","rationale":"explicit","source_ref":"msg-1"}],"remove_or_supersede":[]}`
	return aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: delta},
		{Kind: aipapi.EventResponseFinished},
	}), nil
}

func TestCompactionExclusiveReopenRetainsJobAuthority(t *testing.T) {
	t.Parallel()
	t.Run("retained_job", testCompactionReopenJob)
	t.Run("stock_peer_progress", testCompactionReopenPeer)
}

func testCompactionReopenJob(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	base := time.Unix(1_700_000_000, 0).UTC()
	var ticks atomic.Int64
	now := func() time.Time { return base.Add(time.Duration(ticks.Load())) }
	const branchTTL = 10 * time.Minute
	const resultTTL = time.Minute
	store := &reopenStockStore{Store: corestate.NewMem(now)}
	cfg := compactionstate.Config{Store: store, Now: now, TTL: branchTTL}
	runner := &reopenDeltaRunner{enter: make(chan struct{}), release: make(chan struct{})}
	scheduler, err := auxreq.NewBackgroundScheduler(ctx, func() auxreq.ExecutorRunner { return runner }, auxreq.SchedulerConfig{Now: now, ResultTTL: resultTTL})
	require.NoError(t, err)
	release := sync.OnceFunc(func() { close(runner.release) })
	t.Cleanup(func() {
		release()
		require.NoError(t, scheduler.Close())
	})
	background := &reopenJobClient{BackgroundClient: scheduler}
	services := sdkcompaction.Services{State: store, BackgroundAux: background}
	build := func(port *hostcompaction.ParentPort) *featurecontinuity.Plugin {
		t.Helper()
		plugin, err := featurecontinuity.New(featurecontinuity.Config{
			Extractor: featurecontinuity.ExtractorConfig{Enabled: true, Route: "extractor/model"},
			Barrier:   featurecontinuity.BarrierConfig{Timeout: time.Second},
		}, port)
		require.NoError(t, err)
		return plugin
	}
	turn := func(meta sdkcompaction.PreservationMeta, id, principal string) context.Context {
		return execctx.WithViews(ctx, execctx.Views{
			Scope:   scope.PrincipalScopeView{PrincipalID: scope.Known(principal)},
			Session: session.SessionView{AuthoritativeSessionID: meta.SessionID, ALegID: meta.ALegID, TurnID: id},
		})
	}
	input := func() aipapi.Call {
		return aipapi.Call{Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, ID: "msg-0", Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "Plan: retain the bounded continuity state before the next turn."}}},
			{Kind: aipapi.ItemKindMessage, ID: "msg-1", Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "I choose the bounded mode and require continuity."}}},
		}}
	}
	observe := func(c context.Context, plugin *featurecontinuity.Plugin, m sdkcompaction.PreservationMeta, commits []sdkcompaction.Event) {
		t.Helper()
		pre := m
		pre.AttemptSeq, pre.TransactionID = 0, ""
		call := input()
		require.NoError(t, plugin.BeforeRequest(c, &call, sdkcompaction.RequestPreview{Kind: sdkcompaction.PreviewNone}, pre, services))
		require.NoError(t, plugin.RequestOpened(c, call, commits, m, services))
	}
	snapshot := func(c context.Context, port *hostcompaction.ParentPort, parent featurecontinuity.ParentBranch) featurecontinuity.ParentState {
		t.Helper()
		state, err := port.Snapshot(c, parent)
		require.NoError(t, err)
		return state
	}
	jobMeta := func(leg, tx string) sdkcompaction.PreservationMeta {
		return sdkcompaction.PreservationMeta{TraceID: "retained-trace", SessionID: "session", ALegID: leg, BLegID: "primary-b", AttemptSeq: 1, TransactionID: tx}
	}
	seedJob := func(plugin *featurecontinuity.Plugin, port *hostcompaction.ParentPort, meta sdkcompaction.PreservationMeta) (featurecontinuity.ParentBranch, featurecontinuity.ParentState) {
		t.Helper()
		c := turn(meta, "submit-"+meta.TransactionID, "principal")
		opened := []sdkcompaction.Event{{Phase: sdkcompaction.PhaseStarted, TransactionID: meta.TransactionID, BLegID: meta.BLegID}}
		observe(c, plugin, meta, opened)
		capture, err := port.CaptureMeta(c, meta)
		require.NoError(t, err)
		prior := snapshot(c, port, capture)
		require.NotEmpty(t, prior.PendingJobID)
		require.EqualValues(t, 1, prior.Revision)
		require.Equal(t, prior.Revision, prior.PendingJobTargetRevision)
		return capture, prior
	}
	complete := func(c context.Context, plugin *featurecontinuity.Plugin, meta sdkcompaction.PreservationMeta) {
		t.Helper()
		ev := aipapi.Event{Kind: aipapi.EventResponseFinished, Opaque: []byte(`{"canonical":"exact"}`)}
		before := aipapi.Event{Kind: ev.Kind, Opaque: []byte(`{"canonical":"exact"}`)}
		require.NoError(t, plugin.BeforeResponseRelease(c, &ev, sdkcompaction.ResponsePreview{
			Kind: sdkcompaction.PreviewCompletionCandidate, TransactionID: meta.TransactionID,
		}, meta, services))
		require.Equal(t, before, ev)
	}

	legacy, err := compactionstate.NewBranchCoordinator(ctx, cfg)
	require.NoError(t, err)
	legacyPort, err := hostcompaction.NewParentPort(legacy)
	require.NoError(t, err)
	oldPlugin := build(legacyPort)
	expiredKey, err := compactionstate.NewBranchKey("session", "expires-before-import", "")
	require.NoError(t, err)
	_, err = legacy.CaptureBranch(ctx, expiredKey)
	require.NoError(t, err)
	ticks.Store(int64(branchTTL - resultTTL/2))
	meta := jobMeta("parent-a", "retained-job")
	oldHandle, prior := seedJob(oldPlugin, legacyPort, meta)
	select {
	case <-runner.enter:
	case <-ctx.Done():
		t.Fatal("real scheduler runner did not start")
	}
	release()
	_, receipt, err := scheduler.AwaitWithReceipt(ctx, prior.PendingJobID)
	require.NoError(t, err)
	require.Equal(t, now(), receipt.CompletedAt)
	require.Equal(t, []auxiliary.JobID{prior.PendingJobID}, background.submitted)
	require.Equal(t, 1, background.submitAttempts)
	require.Empty(t, background.awaited)
	require.Empty(t, background.forgotten)

	// Callback admission is synchronous in this fixture. All old callers returned.
	readSelector := func() (json.RawMessage, time.Time) {
		t.Helper()
		var raw json.RawMessage
		found, deadline, err := store.exact(ctx, aipstate.ScopeGlobal, reopenSelectorNS, reopenSelectorKey, &raw)
		require.NoError(t, err)
		require.True(t, found)
		return raw, deadline
	}
	before, deadline := readSelector()
	require.False(t, deadline.IsZero())
	refusal := errors.New("fixture refuses selector publication")
	store.beforePut = func(scope aipstate.Scope, namespace, key string) error {
		if scope == aipstate.ScopeGlobal && namespace == reopenSelectorNS && key == reopenSelectorKey {
			return refusal
		}
		return nil
	}
	rejected, rejectedPort, err := newCompactionPair(ctx, cfg, store.exact)
	require.ErrorIs(t, err, refusal)
	require.Nil(t, rejected)
	require.Nil(t, rejectedPort)
	after, afterDeadline := readSelector()
	require.Equal(t, before, after)
	require.Equal(t, deadline, afterDeadline)
	store.beforePut = nil

	// Prepublication refusal allows the old owner to resume. Join that mutation before retry.
	peerKey, err := compactionstate.NewBranchKey("session", "resumed-peer", "")
	require.NoError(t, err)
	_, err = legacy.CaptureBranch(ctx, peerKey)
	require.NoError(t, err)
	ticks.Store(int64(branchTTL))
	successor, port, err := newCompactionPair(ctx, cfg, store.exact)
	require.NoError(t, err)
	_, err = compactionstate.NewBranchCoordinator(ctx, cfg)
	require.ErrorIs(t, err, compactionstate.ErrInvalidState)
	_, exists, err := successor.Snapshot(ctx, expiredKey)
	require.NoError(t, err)
	require.False(t, exists)
	_, exists, err = successor.Snapshot(ctx, peerKey)
	require.NoError(t, err)
	require.True(t, exists)
	require.NotSame(t, legacyPort, port)

	next := build(port)
	fresh := turn(meta, "reconstructed-turn", "principal")
	writes := store.writes.Load()
	handle, err := port.CaptureMeta(fresh, meta)
	require.NoError(t, err)
	require.Equal(t, prior, snapshot(fresh, port, handle), "first trusted capture did not preserve retained job authority")
	require.Equal(t, writes, store.writes.Load())
	_, err = port.ValidatePendingJob(fresh, oldHandle, prior.PendingJobID)
	require.ErrorIs(t, err, compactionstate.ErrStaleBranchCapture)
	_, err = port.ValidatePendingJob(turn(meta, "wrong-turn", "other-principal"), handle, prior.PendingJobID)
	require.ErrorIs(t, err, compactionstate.ErrStaleBranchCapture)
	_, err = scheduler.Await(ctx, prior.PendingJobID)
	require.NoError(t, err)
	require.Empty(t, background.awaited)
	require.Empty(t, background.forgotten)
	require.Equal(t, writes, store.writes.Load())

	observe(fresh, next, meta, nil)
	complete(fresh, next, meta)
	merged := snapshot(fresh, port, handle)
	require.Equal(t, prior.Revision+1, merged.Revision)
	require.Empty(t, merged.PendingJobID)
	require.Contains(t, string(merged.CapsuleJSON), "Use bounded mode.")
	require.Equal(t, []auxiliary.JobID{prior.PendingJobID}, background.submitted)
	require.Equal(t, 1, background.submitAttempts)
	require.Equal(t, []auxiliary.JobID{prior.PendingJobID}, background.awaited)
	require.Equal(t, []auxiliary.JobID{prior.PendingJobID}, background.forgotten)
	require.EqualValues(t, 1, runner.executions.Load())
	_, err = scheduler.Await(ctx, prior.PendingJobID)
	require.ErrorIs(t, err, auxreq.ErrJobNotFound)

	expiring := jobMeta("expiry-parent", "expiry-job")
	expiringHandle, expiry := seedJob(next, port, expiring)
	_, expiryReceipt, err := scheduler.AwaitWithReceipt(ctx, expiry.PendingJobID)
	require.NoError(t, err)
	ticks.Store(int64(expiryReceipt.CompletedAt.Add(resultTTL).Sub(base)))
	_, err = scheduler.Await(ctx, expiry.PendingJobID)
	require.ErrorIs(t, err, auxreq.ErrJobNotFound)
	live := jobMeta("live-peer", "live-job")
	liveHandle, livePrior := seedJob(next, port, live)
	_, err = scheduler.Await(ctx, livePrior.PendingJobID)
	require.NoError(t, err)

	expiredTurn := turn(expiring, "response-after-expiry", "principal")
	_, err = port.SetPendingInjection(expiredTurn, expiringHandle, featurecontinuity.InjectionTarget{
		BoundaryKey: expiring.TransactionID, CapsuleRevision: expiry.Revision,
	})
	require.NoError(t, err)
	expiryBefore := snapshot(expiredTurn, port, expiringHandle)
	observe(expiredTurn, next, expiring, nil)
	complete(expiredTurn, next, expiring)
	require.Equal(t, expiryBefore, snapshot(expiredTurn, port, expiringHandle))
	require.Equal(t, livePrior, snapshot(turn(live, "probe-live", "principal"), port, liveHandle))
	require.Equal(t, []auxiliary.JobID{prior.PendingJobID, expiry.PendingJobID}, background.awaited)
	require.Equal(t, []auxiliary.JobID{prior.PendingJobID, expiry.PendingJobID}, background.forgotten)
	require.Equal(t, 3, background.submitAttempts)
	_, err = scheduler.Await(ctx, livePrior.PendingJobID)
	require.NoError(t, err)
}

func testCompactionReopenPeer(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	now := func() time.Time { return time.Unix(1_700_000_000, 0).UTC() }
	store := &reopenStockStore{Store: corestate.NewMem(now)}
	cfg := compactionstate.Config{Store: store, Now: now}
	coordinator, _, err := newCompactionPair(ctx, cfg, store.exact)
	require.NoError(t, err)

	targetKey, err := compactionstate.NewBranchKey("session", "target-a", "")
	require.NoError(t, err)
	peerKey, err := compactionstate.NewBranchKey("session", "peer-b", "")
	require.NoError(t, err)
	target, err := coordinator.CaptureBranch(ctx, targetKey)
	require.NoError(t, err)
	peer, err := coordinator.CaptureBranch(ctx, peerKey)
	require.NoError(t, err)

	var targetSlot string
	store.beforePut = func(scope aipstate.Scope, namespace, key string) error {
		if scope == aipstate.ScopeGlobal && namespace == reopenSlotNS {
			targetSlot = key
		}
		return nil
	}
	_, err = coordinator.CommitCapsule(ctx, target, 0, []byte(`{"target":"before"}`), [32]byte{1}, "before")
	require.NoError(t, err)
	require.NotEmpty(t, targetSlot)

	entered, unblock := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(unblock) })
	store.beforePut = func(scope aipstate.Scope, namespace, key string) error {
		if scope != aipstate.ScopeGlobal || namespace != reopenSlotNS || key != targetSlot {
			return nil
		}
		close(entered)
		select {
		case <-unblock:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	var workers sync.WaitGroup
	defer func() {
		release()
		workers.Wait()
	}()
	writes := store.writes.Load()
	targetDone := make(chan error, 1)
	workers.Go(func() {
		_, err := coordinator.CommitCapsule(ctx, target, 1, []byte(`{"target":"after"}`), [32]byte{2}, "target")
		targetDone <- err
	})
	select {
	case <-entered:
	case err := <-targetDone:
		t.Fatalf("target write did not reach its stock slot: %v", err)
	case <-ctx.Done():
		t.Fatal("target did not reach its slot write")
	}

	type peerResult struct {
		state compactionstate.BranchState
		found bool
		err   error
	}
	peerDone := make(chan peerResult, 1)
	workers.Go(func() {
		_, err := coordinator.CommitCapsule(ctx, peer, 0, []byte(`{"peer":"after"}`), [32]byte{3}, "peer")
		if err != nil {
			peerDone <- peerResult{err: err}
			return
		}
		state, found, err := coordinator.Snapshot(ctx, peer)
		peerDone <- peerResult{state: state, found: found, err: err}
	})

	var peerBeforeRelease compactionstate.BranchState
	select {
	case result := <-peerDone:
		require.NoError(t, result.err)
		require.True(t, result.found)
		require.EqualValues(t, 1, result.state.Revision)
		require.JSONEq(t, `{"peer":"after"}`, string(result.state.CapsuleJSON))
		peerBeforeRelease = result.state
	case <-ctx.Done():
		t.Fatal("peer did not persist and read back while the target was held")
	}
	require.Equal(t, writes+1, store.writes.Load())
	release()
	select {
	case err := <-targetDone:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("target did not finish after release")
	}
	workers.Wait()
	require.Equal(t, writes+2, store.writes.Load())
	store.beforePut = nil

	successor, _, err := newCompactionPair(ctx, cfg, store.exact)
	require.NoError(t, err)
	require.Equal(t, writes+2, store.writes.Load(), "v2 reopen wrote the store")
	got, found, err := successor.Snapshot(ctx, peerKey)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, peerBeforeRelease, got)
	got, found, err = successor.Snapshot(ctx, targetKey)
	require.NoError(t, err)
	require.True(t, found)
	require.EqualValues(t, 2, got.Revision)
	require.JSONEq(t, `{"target":"after"}`, string(got.CapsuleJSON))
}
