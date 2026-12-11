package runtimebundle

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/internal/infra/runtimehost"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/compaction"
	"github.com/stretchr/testify/require"
)

func TestCompactionObservationEpochAcrossPublications(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	ps := newCompactionPortTestProcess(t)
	rejected := errors.New("publication rejected")
	var reject bool
	manager := runtimehost.NewGuardedManager(8, func(context.Context, runtimehost.PublishedRequestPlane) error {
		if reject {
			return rejected
		}
		return nil
	}, nil)
	t.Cleanup(func() { require.NoError(t, manager.ShutdownDetached(ctx)) })
	compiler := GenerationCompiler{Process: ps, Compose: stubHandlerComposer, manager: manager}
	compile := func(enabled bool) (*runtimehost.Generation, runtime.CompactionDetector) {
		t.Helper()
		cfg := *ps.cfg
		cfg.Plugins.Features = []config.PluginConfig{{
			ID: "compaction-continuity", Enabled: enabled, Config: compactionContinuityConfigNode(t),
		}}
		bundle, err := compiler.Compile(ctx, &cfg, nil)
		require.NoError(t, err)
		compiled, ok := bundle.(*GenerationBundle)
		require.True(t, ok)
		return manager.PrepareRequestPlane("test", bundle), compiled.execution.executor.CompactionDetector
	}
	publish := func(enabled bool) runtime.CompactionDetector {
		t.Helper()
		gen, detector := compile(enabled)
		require.NoError(t, manager.Publish(gen))
		return detector
	}

	// A rejected first publication leaves the bootstrap detector available.
	reject = true
	rejectedInitial, bootstrap := compile(true)
	require.ErrorIs(t, manager.Publish(rejectedInitial), rejected)
	require.Same(t, bootstrap, ps.StandardFeatures.CompactionDetector())
	reject = false

	initial, old := compile(true)
	require.NotNil(t, old)
	require.Same(t, old, ps.StandardFeatures.CompactionDetector())
	require.NoError(t, manager.Publish(initial))
	require.Nil(t, ps.StandardFeatures.CompactionDetector(), "publication must transfer the initial detector reference to the generation")
	lease, ok := manager.Acquire()
	require.True(t, ok)
	t.Cleanup(lease.Release)

	meta := compaction.PreservationMeta{ALegID: "leg", TraceID: "trace"}
	call := aipapi.Call{
		ID:         "compact",
		Invocation: aipapi.Invocation{Operation: aipapi.OperationContextCompaction},
		Items:      []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "synthetic"}}}},
	}
	terminal := aipapi.Event{Kind: aipapi.EventResponseFinished, ResponseStatus: "completed"}
	starts := old.RequestOpened(meta, call)
	require.Len(t, starts, 1)
	require.Equal(t, compaction.PhaseStarted, starts[0].Phase)

	// Rejecting a disabled candidate must not break the observed history.
	reject = true
	disabled, detector := compile(false)
	require.Nil(t, detector)
	require.ErrorIs(t, manager.Publish(disabled), rejected)
	reject = false
	peer := publish(true)
	require.Same(t, old, peer)
	preview := peer.PreviewResponse(meta, terminal)
	require.Equal(t, starts[0].TransactionID, preview.TransactionID)

	// A published disabled interval cuts history even while old requests
	// retain an observing generation.
	require.Nil(t, publish(false))
	reject = true
	failed, failedDetector := compile(true)
	require.NotSame(t, old, failedDetector)
	require.ErrorIs(t, manager.Publish(failed), rejected)
	reject = false
	fresh := publish(true)
	require.NotSame(t, old, fresh)
	require.NotSame(t, failedDetector, fresh)
	require.Equal(t, compaction.PreviewNone, fresh.PreviewResponse(meta, terminal).Kind)

	// A late observation from the pinned old generation completes its own
	// transaction, not the new epoch's transaction.
	completions := old.ResponseReleased(meta, terminal)
	require.Len(t, completions, 1)
	require.Equal(t, starts[0].TransactionID, completions[0].TransactionID)
	require.Empty(t, fresh.ResponseReleased(meta, terminal))
	lateMeta := compaction.PreservationMeta{ALegID: meta.ALegID, TraceID: "late-old-request"}
	require.Len(t, old.RequestOpened(lateMeta, call), 1)
	require.Equal(t, compaction.PreviewNone, fresh.PreviewResponse(lateMeta, terminal).Kind)
	require.Len(t, fresh.RequestOpened(meta, call), 1)
	require.Same(t, fresh, publish(true))
	require.Len(t, fresh.ResponseReleased(meta, terminal), 1)

	lease.Release()
	require.Eventually(t, func() bool {
		return initial.Lifecycle() == runtimehost.GenClosed
	}, 5*time.Second, time.Millisecond)
	require.Nil(t, initial.RequestPlane(), "retirement must release the initial generation's detector reference")
	require.Nil(t, ps.StandardFeatures.CompactionDetector(), "retired history must not be retained by the process")
}
