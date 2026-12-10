package featurehost

import (
	"context"
	"errors"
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
	sdkcompaction "github.com/aiproxer/aiproxer/pkg/aipsdk/compaction"
	aipfeature "github.com/aiproxer/aiproxer/pkg/aipsdk/feature"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/session"
	aipstate "github.com/aiproxer/aiproxer/pkg/aipsdk/state"
	"github.com/stretchr/testify/require"
)

func TestCompactionStockCallbacksRetainInjectionWithoutTurnAuthority(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	now := func() time.Time { return time.Unix(1_700_000_000, 0).UTC() }
	store := corestate.NewMem(now)
	runner := &stockCallbackUnexpectedRunner{}
	scheduler, err := auxreq.NewBackgroundScheduler(ctx, func() auxreq.ExecutorRunner {
		return runner
	}, auxreq.SchedulerConfig{Now: now})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, scheduler.Close()) })
	services := sdkcompaction.Services{State: store, BackgroundAux: scheduler}

	type installed struct {
		coordinator *compactionstate.BranchCoordinator
		parent      *hostcompaction.ParentPort
		callbacks   sdkcompaction.Preserver
		terminal    sdkcompaction.AfterResponseReleasePreserver
	}
	open := func() installed {
		t.Helper()
		readExact := func(ctx context.Context, scope aipstate.Scope, namespace, key string, out any) (bool, time.Time, error) {
			return corestate.GetMemWithDeadline(ctx, store, scope, namespace, key, out)
		}
		coordinator, parent, err := newCompactionPair(ctx, compactionstate.Config{Store: store, Now: now}, readExact)
		require.NoError(t, err)
		bundle, err := featurecontinuity.FeatureBundleWithPort(featurecontinuity.Config{
			Extractor: featurecontinuity.ExtractorConfig{Enabled: true, Route: "extractor/model"},
			Preserve:  featurecontinuity.PreserveConfig{Plan: true},
		}, parent)
		require.NoError(t, err)
		callbacks := aipfeature.Get(bundle.PlaneSet, aipfeature.PlaneCompactionPreservers)
		require.Len(t, callbacks, 1)
		terminal, ok := callbacks[0].(sdkcompaction.AfterResponseReleasePreserver)
		require.True(t, ok)
		return installed{coordinator: coordinator, parent: parent, callbacks: callbacks[0], terminal: terminal}
	}

	const boundary = "retained-compaction"
	meta := sdkcompaction.PreservationMeta{
		TraceID: "same-trace", SessionID: "session", ALegID: "parent-a", BLegID: "primary-b",
		AttemptSeq: 1, TransactionID: boundary,
	}
	turnContext := func(meta sdkcompaction.PreservationMeta, turnID string) context.Context {
		return execctx.WithViews(ctx, execctx.Views{
			Scope: scope.PrincipalScopeView{PrincipalID: scope.Known("principal")},
			Session: session.SessionView{
				AuthoritativeSessionID: meta.SessionID, ALegID: meta.ALegID, TurnID: turnID,
			},
		})
	}
	oldTurn, newTurn := turnContext(meta, "old-turn"), turnContext(meta, "new-turn")
	seedInput := func() aipapi.Call {
		return aipapi.Call{Items: []aipapi.Item{{
			Kind: aipapi.ItemKindMessage, ID: "u1", Role: aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "ordinary request"}},
		}}}
	}
	planInput := func(id string) aipapi.Call {
		call := seedInput()
		call.Items = append(call.Items, aipapi.Item{
			Kind: aipapi.ItemKindToolCall, ID: id, ToolCall: &aipapi.ToolCallItem{
				Name: "update_plan", CallID: id,
				Arguments: string(`{"plan":[{"step":"inspect bounded state","status":"in_progress"}]}`),
			},
		})
		return call
	}
	previewMeta := meta
	previewMeta.AttemptSeq = 0
	previewMeta.TransactionID = ""
	opened := []sdkcompaction.Event{{Phase: sdkcompaction.PhaseStarted, TransactionID: boundary, BLegID: meta.BLegID}}
	completed := sdkcompaction.ResponsePreview{Kind: sdkcompaction.PreviewCompletionCandidate, TransactionID: boundary}
	prepared := sdkcompaction.RequestPreview{Kind: sdkcompaction.PreviewCompletionCandidate, BoundaryFingerprint: boundary}
	finished := aipapi.Event{Kind: aipapi.EventResponseFinished, FinishReason: "stop"}
	opaque := func() aipapi.Event {
		return aipapi.Event{Kind: aipapi.EventItem, Item: &aipapi.Item{
			Kind:       aipapi.ItemKindCompaction,
			Compaction: &aipapi.CompactionItem{EncryptedContent: "ciphertext", Opaque: []byte(`{"native":"opaque"}`)},
		}}
	}
	snapshot := func(owner installed, c context.Context, handle featurecontinuity.ParentBranch) featurecontinuity.ParentState {
		t.Helper()
		result, err := owner.parent.Snapshot(c, handle)
		require.NoError(t, err)
		return result
	}
	observeCompletion := func(owner installed, c context.Context, preview sdkcompaction.ResponsePreview) {
		t.Helper()
		ev := opaque()
		require.NoError(t, owner.callbacks.BeforeResponseRelease(c, &ev, preview, meta, services))
		require.Equal(t, opaque(), ev)
	}

	old := open()
	seedTurn := turnContext(meta, "seed-turn")
	seedCall := seedInput()
	require.NoError(t, old.callbacks.BeforeRequest(seedTurn, &seedCall, sdkcompaction.RequestPreview{Kind: sdkcompaction.PreviewNone}, previewMeta, services))
	require.NoError(t, old.callbacks.RequestOpened(seedTurn, seedCall, opened, meta, services))
	require.NoError(t, old.terminal.AfterResponseRelease(seedTurn, finished, meta, services))

	input := planInput("call-1")
	inputItems := aipapi.CloneCall(input).Items
	require.NoError(t, old.callbacks.BeforeRequest(oldTurn, &input, prepared, previewMeta, services))
	require.Len(t, input.Items, len(inputItems)+1)
	require.Equal(t, inputItems, input.Items[:len(inputItems)])
	require.NoError(t, old.callbacks.RequestOpened(oldTurn, input, opened, meta, services))
	observeCompletion(old, oldTurn, completed)
	oldHandle, err := old.parent.CaptureMeta(oldTurn, meta)
	require.NoError(t, err)
	pending := snapshot(old, oldTurn, oldHandle)
	require.NotZero(t, pending.Revision)
	require.NotEmpty(t, pending.CapsuleJSON)
	require.NotEmpty(t, pending.SourceJSON)
	require.NotNil(t, pending.PendingInjection)
	require.Equal(t, boundary, pending.PendingInjection.BoundaryKey)
	require.Nil(t, pending.LastReleasedInjection)
	require.Empty(t, pending.PendingJobID)

	// All callbacks above returned. No caller here can admit another mutation
	// through the old pair, and no background job was submitted by the plan-only input.
	next := open()
	require.NotSame(t, old.coordinator, next.coordinator)
	nextHandle, err := next.parent.CaptureMeta(newTurn, meta)
	require.NoError(t, err)
	_, err = next.parent.Snapshot(newTurn, oldHandle)
	require.ErrorIs(t, err, compactionstate.ErrStaleBranchCapture)
	require.Equal(t, pending, snapshot(next, newTurn, nextHandle))

	// Missing terminal authority is no permission to capture even a new branch.
	missingMeta := meta
	missingMeta.ALegID = "no-prior-turn"
	missing := turnContext(missingMeta, "missing-turn")
	require.NoError(t, next.terminal.AfterResponseRelease(missing, finished, missingMeta, services))
	missingKey, err := compactionstate.NewBranchKey(meta.SessionID, missingMeta.ALegID, "")
	require.NoError(t, err)
	_, exists, err := next.coordinator.Snapshot(ctx, missingKey)
	require.NoError(t, err)
	require.False(t, exists)

	// A stale completion cannot claim the same branch or replace the pending target.
	require.NoError(t, next.terminal.AfterResponseRelease(oldTurn, finished, meta, services))
	stalePreview := completed
	stalePreview.TransactionID = "stale-boundary"
	observeCompletion(next, oldTurn, stalePreview)
	require.Equal(t, pending, snapshot(next, newTurn, nextHandle))

	newCall := planInput("call-2")
	newItems := aipapi.CloneCall(newCall).Items
	require.NoError(t, next.callbacks.BeforeRequest(newTurn, &newCall, prepared, previewMeta, services))
	require.Len(t, newCall.Items, len(newItems)+1)
	require.Equal(t, newItems, newCall.Items[:len(newItems)])
	require.Equal(t, aipapi.RoleDeveloper, newCall.Items[len(newCall.Items)-1].Role)
	require.NoError(t, next.callbacks.RequestOpened(newTurn, newCall, opened, meta, services))
	observeCompletion(next, newTurn, completed)
	beforeRelease := snapshot(next, newTurn, nextHandle)
	require.NotNil(t, beforeRelease.PendingInjection)
	require.Nil(t, beforeRelease.LastReleasedInjection)

	// Same trace, same A-leg, same boundary, distinct trusted TurnIDs.
	require.NoError(t, next.terminal.AfterResponseRelease(oldTurn, finished, meta, services))
	require.Equal(t, beforeRelease, snapshot(next, newTurn, nextHandle), "stale TurnID consumed prepared injection")
	require.NoError(t, next.terminal.AfterResponseRelease(newTurn, finished, meta, services))
	released := snapshot(next, newTurn, nextHandle)
	require.Nil(t, released.PendingInjection)
	require.NotNil(t, released.LastReleasedInjection)
	require.Equal(t, nextHandle.Binding, released.LastReleasedInjection.BranchBinding)
	require.Equal(t, boundary, released.LastReleasedInjection.BoundaryKey)
	require.Equal(t, beforeRelease.PendingInjection.CapsuleRevision, released.LastReleasedInjection.CapsuleRevision)
	require.Equal(t, beforeRelease.Revision, released.Revision)
	require.Equal(t, beforeRelease.CapsuleJSON, released.CapsuleJSON)
	require.NoError(t, next.terminal.AfterResponseRelease(newTurn, finished, meta, services))
	require.Equal(t, released, snapshot(next, newTurn, nextHandle))

	// The stock pre-request hook observes every turn, even without a preview.
	// With no qualifying open event, this turn first captures at the response.
	responseTurn := turnContext(meta, "response-first-turn")
	neutralCall := seedInput()
	require.NoError(t, next.callbacks.BeforeRequest(responseTurn, &neutralCall, sdkcompaction.RequestPreview{Kind: sdkcompaction.PreviewNone}, previewMeta, services))
	require.NoError(t, next.callbacks.RequestOpened(responseTurn, neutralCall, nil, meta, services))
	responsePreview := completed
	responsePreview.TransactionID = "response-only-boundary"
	observeCompletion(next, responseTurn, responsePreview)
	responseOnly := snapshot(next, responseTurn, nextHandle)
	require.NotNil(t, responseOnly.PendingInjection)
	require.Equal(t, responsePreview.TransactionID, responseOnly.PendingInjection.BoundaryKey)
	require.Equal(t, released.LastReleasedInjection, responseOnly.LastReleasedInjection)
	require.EqualValues(t, 0, runner.calls.Load())
}

type stockCallbackUnexpectedRunner struct {
	calls atomic.Int32
}

func (r *stockCallbackUnexpectedRunner) Execute(context.Context, *aipapi.Call) (aipapi.EventStream, error) {
	r.calls.Add(1)
	return nil, errors.New("plan-only stock callback unexpectedly submitted extraction")
}
