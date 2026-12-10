package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/compactionfacts"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	compactiondetect "github.com/aiproxer/aiproxer/internal/infra/compactiondetect"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/compaction"
	aipfeature "github.com/aiproxer/aiproxer/pkg/aipsdk/feature"
	"github.com/stretchr/testify/require"
)

// featureOnExecutor builds a second executor through the real NewExecutor
// constructor over the fixture's owners, with the counting compaction
// detector and feature planes installed before eligibility is frozen. This
// mirrors immutable-generation construction: no eligibility is computed
// before the feature-on composition exists.
func featureOnExecutor(t *testing.T, f *prefixFixture, counting *memoCountingDetector, observer *compactionMemoObserver, preserver *noopCompactionPreserver) *Executor {
	t.Helper()
	cs := aipfeature.NewContributionSet()
	require.NoError(t, aipfeature.Contribute(cs, aipfeature.PlaneCompactionObservers, "derived-eligibility-test", []compaction.Observer{observer}))
	if preserver != nil {
		require.NoError(t, aipfeature.Contribute(cs, aipfeature.PlaneCompactionPreservers, "derived-eligibility-test", []compaction.Preserver{preserver}))
	}
	snap := extensions.NewRequestRuntimeSnapshot(f.e.Bus, extensions.SnapshotOptions{
		Generation:    7,
		FeaturePlanes: cs.Freeze(),
	})
	core := f.e.CoreRuntime
	core.CompactionDetector = counting
	e2 := NewExecutor(ExecutorConfig{
		Core:      core,
		Routing:   f.e.RoutingRuntime,
		Security:  f.e.SecurityRuntime,
		Extension: ExtensionRuntime{Bus: f.e.Bus, RuntimeSnapshot: snap},
	})
	require.False(t, e2.canProbePrefixReuse(), "feature-on composition must stay ineligible for wire decoder resume")
	return e2
}

func featureOnStore(t *testing.T, e2 *Executor, f *prefixFixture) (*prefixreuse.Store, func(context.Context, string, string, aipapi.SessionRef, string) (context.Context, prefixreuse.ProbeInput, bool)) {
	t.Helper()
	budget, err := prefixreuse.NewBudget(1<<20, 8)
	require.NoError(t, err)
	cfg := prefixreuse.Config{Generation: 1, Bytes: 1 << 20, Entries: 8, IdleTTL: time.Minute, Now: func() time.Time { return f.now }}
	store, bind, err := e2.NewPrefixReuseStore(budget, cfg, func(_ context.Context) bool { return true })
	require.NoError(t, err)
	require.NotNil(t, store, "feature-on composition must construct the scoped store for post-decode derived values")
	require.NotNil(t, bind, "feature-on composition must yield a binding")
	require.True(t, store.Start(t.Context()))
	t.Cleanup(store.Close)
	return store, bind
}

func derivedEligibilityStage(ctx context.Context, t *testing.T, store *prefixreuse.Store, f *prefixFixture, epochFmt, text string) {
	t.Helper()
	collect := compactionfacts.NewItemMemo(ctx, nil, epochFmt, true)
	_, err := compactionfacts.ReadDetectorFactsWithMemo(*compactionMemoCall(f.session, text), collect)
	require.NoError(t, err)
	items := collect.DerivedItems()
	require.NotEmpty(t, items)
	stored := make([]prefixreuse.DerivedItem, len(items))
	for i, item := range items {
		stored[i].Format = epochFmt
		stored[i].Exact = item.Frame
		if item.HasFacts {
			facts := item.Facts
			stored[i].Values = prefixreuse.ItemValues{
				Compaction: prefixreuse.CompactionValue{
					Hash: facts.Hash, RuneCount: facts.RuneCount,
					ToolCallCount: facts.ToolCallCount, StartMarkerMask: facts.StartMarkerMask,
				},
				HasCompaction: true,
			}
		}
	}
	cand, ok := prefixRequest(ctx).stageDerivedItems(ctx, stored)
	require.True(t, ok, "post-decode compaction staging refused after actual-scope confirmation")
	require.True(t, store.Publish(ctx, cand), "post-decode compaction publication refused")
}

// A feature-on composition (detector installed at construction) is
// ineligible for wire decoder resume, yet must construct the scoped store
// and hit post-decode derived reuse on the next turn.
func TestPrefixReuseDerivedOnly_FeatureOnConstructionHitsPostDecode(t *testing.T) {
	f := newPrefixFixture(t, time.Minute, 2*time.Minute)
	det := compactiondetect.New(compactiondetect.Config{Now: func() time.Time { return f.now }})
	counting := &memoCountingDetector{inner: det}
	observer := &compactionMemoObserver{}
	e2 := featureOnExecutor(t, f, counting, observer, nil)
	store, bind := featureOnStore(t, e2, f)

	view := det.ForTurn(f.session.ALegID, true)
	require.NotNil(t, view)
	formatter, ok := view.(interface{ CompactionMemoFormat() string })
	require.True(t, ok)
	epochFmt := formatter.CompactionMemoFormat()
	require.NotEmpty(t, epochFmt)

	const markerText = "CONTEXT CHECKPOINT COMPACTION\ncompact now"
	execute := func() context.Context {
		ctx, _, bound := bind(f.ctx, "legacy-instance", "chat.completions", f.session, prefixReferenceSelector)
		require.True(t, bound, "bind refused for feature-on composition")
		stream, err := e2.Execute(ctx, compactionMemoCall(f.session, markerText))
		require.NoError(t, err)
		_, err = aipapi.Collect(ctx, stream)
		require.NoError(t, err)
		return ctx
	}

	ctx1 := execute()
	require.Equal(t, []string{"started|codex.local_checkpoint.v1|signature_strict"}, projectedEvents(observer.snapshot()))
	require.Equal(t, int32(1), counting.memoOpens.Load(), "collect-only seeding must open through the memo boundary")

	derivedEligibilityStage(ctx1, t, store, f, epochFmt, markerText)
	require.Equal(t, 1, store.Stats().Entries, "post-decode entry must publish under actual-scope receipt")

	// Before the turn's authoritative Begin/route barrier, the bound
	// request must not authorize decode acquisition: post-decode-only
	// eligibility never becomes wire decoder authorization.
	ctx2, in2, bound := bind(f.ctx, "legacy-instance", "chat.completions", f.session, prefixReferenceSelector)
	require.True(t, bound)
	lease, acquired := store.Acquire(ctx2, in2)
	require.False(t, acquired, "pre-barrier acquire must not authorize decoder resume for feature-on composition")
	require.Nil(t, lease)

	observer.reset()
	counting.memoOpens.Store(0)
	counting.coldOpens.Store(0)
	stream, err := e2.Execute(ctx2, compactionMemoCall(f.session, markerText))
	require.NoError(t, err)
	_, err = aipapi.Collect(ctx2, stream)
	require.NoError(t, err)
	require.Equal(t, int32(1), counting.memoOpens.Load(), "staged turn must hit through the memo open")
	require.Zero(t, counting.coldOpens.Load(), "memo open must not fall back to cold RequestOpened")
	require.Positive(t, store.Stats().Hits, "turn 2 must acquire the published entry through actual-scope proof, not merely collect cold")
	require.Equal(t, []string{"started|codex.local_checkpoint.v1|signature_strict"}, projectedEvents(observer.snapshot()))
	require.Zero(t, store.Stats().VerifiedResumes, "derived-only reuse must never record a wire decoder resume")
}

// With a preserver bound at construction the store still constructs and
// publishes, while the pre-open preview path stays cold exactly as today.
func TestPrefixReuseDerivedOnly_FeatureOnPreserverConstruction(t *testing.T) {
	f := newPrefixFixture(t, time.Minute, 2*time.Minute)
	det := compactiondetect.New(compactiondetect.Config{Now: func() time.Time { return f.now }})
	counting := &memoCountingDetector{inner: det}
	observer := &compactionMemoObserver{}
	preserver := &noopCompactionPreserver{}
	e2 := featureOnExecutor(t, f, counting, observer, preserver)
	store, bind := featureOnStore(t, e2, f)

	view := det.ForTurn(f.session.ALegID, true)
	require.NotNil(t, view)
	formatter, ok := view.(interface{ CompactionMemoFormat() string })
	require.True(t, ok)
	epochFmt := formatter.CompactionMemoFormat()
	require.NotEmpty(t, epochFmt)

	const text = "ordinary turn history"
	execute := func() context.Context {
		ctx, _, bound := bind(f.ctx, "legacy-instance", "chat.completions", f.session, prefixReferenceSelector)
		require.True(t, bound, "bind refused for feature-on composition")
		stream, err := e2.Execute(ctx, compactionMemoCall(f.session, text))
		require.NoError(t, err)
		_, err = aipapi.Collect(ctx, stream)
		require.NoError(t, err)
		return ctx
	}

	ctx1 := execute()
	derivedEligibilityStage(ctx1, t, store, f, epochFmt, text)
	require.Equal(t, 1, store.Stats().Entries, "post-decode entry must publish under actual-scope receipt")

	observer.reset()
	counting.memoOpens.Store(0)
	before := preserver.before.Load()
	execute()
	require.Greater(t, preserver.before.Load(), before, "preserver preview path must run")
	require.Zero(t, counting.memoOpens.Load(), "pre-open preview turns must never take the memo open")
	require.Zero(t, store.Stats().VerifiedResumes, "derived-only reuse must never record a wire decoder resume")
}
