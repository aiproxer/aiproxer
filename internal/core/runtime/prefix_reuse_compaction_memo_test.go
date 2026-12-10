package runtime

import (
	"context"
	"sync"
	"sync/atomic"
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

// memoCountingDetector wraps the real detector and its turn views, counting
// cold opens and memo opens so tests can prove which boundary the executor
// actually took.
type memoCountingDetector struct {
	inner     *compactiondetect.Detector
	coldOpens atomic.Int32
	memoOpens atomic.Int32
	forTurns  atomic.Int32
}

func (d *memoCountingDetector) ForTurn(aLegID string, active bool) any {
	d.forTurns.Add(1)
	view := d.inner.ForTurn(aLegID, active)
	if view == nil {
		return nil
	}
	return &memoCountingView{inner: view, owner: d}
}

func (d *memoCountingDetector) PreviewRequest(meta compaction.PreservationMeta, call aipapi.Call) compaction.RequestPreview {
	return d.inner.PreviewRequest(meta, call)
}

func (d *memoCountingDetector) RequestOpened(meta compaction.PreservationMeta, call aipapi.Call) []compaction.Event {
	d.coldOpens.Add(1)
	return d.inner.RequestOpened(meta, call)
}

func (d *memoCountingDetector) PreviewResponse(meta compaction.PreservationMeta, ev aipapi.Event) compaction.ResponsePreview {
	return d.inner.PreviewResponse(meta, ev)
}

func (d *memoCountingDetector) ResponseReleased(meta compaction.PreservationMeta, ev aipapi.Event) []compaction.Event {
	return d.inner.ResponseReleased(meta, ev)
}

type memoCountingView struct {
	inner any
	owner *memoCountingDetector
}

type turnViewMethods interface {
	PreviewRequest(compaction.PreservationMeta, aipapi.Call) compaction.RequestPreview
	RequestOpened(compaction.PreservationMeta, aipapi.Call) []compaction.Event
	PreviewResponse(compaction.PreservationMeta, aipapi.Event) compaction.ResponsePreview
	ResponseReleased(compaction.PreservationMeta, aipapi.Event) []compaction.Event
}

func (v *memoCountingView) methods() turnViewMethods {
	methods, ok := v.inner.(turnViewMethods)
	if !ok {
		panic("memoCountingView inner does not implement turnViewMethods")
	}
	return methods
}

func (v *memoCountingView) PreviewRequest(meta compaction.PreservationMeta, call aipapi.Call) compaction.RequestPreview {
	return v.methods().PreviewRequest(meta, call)
}

func (v *memoCountingView) RequestOpened(meta compaction.PreservationMeta, call aipapi.Call) []compaction.Event {
	v.owner.coldOpens.Add(1)
	return v.methods().RequestOpened(meta, call)
}

func (v *memoCountingView) PreviewResponse(meta compaction.PreservationMeta, ev aipapi.Event) compaction.ResponsePreview {
	return v.methods().PreviewResponse(meta, ev)
}

func (v *memoCountingView) ResponseReleased(meta compaction.PreservationMeta, ev aipapi.Event) []compaction.Event {
	return v.methods().ResponseReleased(meta, ev)
}

func (v *memoCountingView) PreviewRequestWithReuse(meta compaction.PreservationMeta, call aipapi.Call) (compaction.RequestPreview, func(compaction.PreservationMeta, aipapi.Call) []compaction.Event) {
	withReuse, ok := v.inner.(interface {
		PreviewRequestWithReuse(compaction.PreservationMeta, aipapi.Call) (compaction.RequestPreview, func(compaction.PreservationMeta, aipapi.Call) []compaction.Event)
	})
	if !ok {
		panic("memoCountingView inner does not implement PreviewRequestWithReuse")
	}
	return withReuse.PreviewRequestWithReuse(meta, call)
}

func (v *memoCountingView) CompactionMemoFormat() string {
	formatter, ok := v.inner.(interface{ CompactionMemoFormat() string })
	if !ok {
		panic("memoCountingView inner does not implement CompactionMemoFormat")
	}
	return formatter.CompactionMemoFormat()
}

func (v *memoCountingView) RequestOpenedWithMemo(meta compaction.PreservationMeta, call aipapi.Call, memo *compactionfacts.ItemMemo) []compaction.Event {
	v.owner.memoOpens.Add(1)
	withMemo, ok := v.inner.(interface {
		RequestOpenedWithMemo(compaction.PreservationMeta, aipapi.Call, *compactionfacts.ItemMemo) []compaction.Event
	})
	if !ok {
		panic("memoCountingView inner does not implement RequestOpenedWithMemo")
	}
	return withMemo.RequestOpenedWithMemo(meta, call, memo)
}

type compactionMemoObserver struct {
	mu     sync.Mutex
	events []compaction.Event
}

func (o *compactionMemoObserver) OnCompaction(_ context.Context, ev compaction.Event) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.events = append(o.events, ev)
	return nil
}

func (o *compactionMemoObserver) snapshot() []compaction.Event {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]compaction.Event(nil), o.events...)
}

func (o *compactionMemoObserver) reset() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.events = nil
}

type noopCompactionPreserver struct{ before atomic.Int32 }

func (p *noopCompactionPreserver) ID() string { return "noop-compaction-preserver" }

func (p *noopCompactionPreserver) BeforeRequest(context.Context, *aipapi.Call, compaction.RequestPreview, compaction.PreservationMeta, compaction.Services) error {
	p.before.Add(1)
	return nil
}

func (p *noopCompactionPreserver) RequestOpened(context.Context, aipapi.Call, []compaction.Event, compaction.PreservationMeta, compaction.Services) error {
	return nil
}

func (p *noopCompactionPreserver) BeforeResponseRelease(context.Context, *aipapi.Event, compaction.ResponsePreview, compaction.PreservationMeta, compaction.Services) error {
	return nil
}

type compactionMemoFixture struct {
	f         *prefixFixture
	store     *prefixreuse.Store
	bind      func(context.Context, string, string, aipapi.SessionRef, string) (context.Context, prefixreuse.ProbeInput, bool)
	detector  *compactiondetect.Detector
	counting  *memoCountingDetector
	observer  *compactionMemoObserver
	preserver *noopCompactionPreserver
	epochFmt  string
}

func newCompactionMemoFixture(t *testing.T, withPreserver bool) *compactionMemoFixture {
	t.Helper()
	f := newPrefixFixture(t, time.Minute, 2*time.Minute)
	det := compactiondetect.New(compactiondetect.Config{Now: func() time.Time { return f.now }})
	cf := &compactionMemoFixture{
		f: f, detector: det,
		counting:  &memoCountingDetector{inner: det},
		observer:  &compactionMemoObserver{},
		preserver: &noopCompactionPreserver{},
	}
	cs := aipfeature.NewContributionSet()
	require.NoError(t, aipfeature.Contribute(cs, aipfeature.PlaneCompactionObservers, "compaction-memo-test", []compaction.Observer{cf.observer}))
	if withPreserver {
		require.NoError(t, aipfeature.Contribute(cs, aipfeature.PlaneCompactionPreservers, "compaction-memo-test", []compaction.Preserver{cf.preserver}))
	}
	f.e.RuntimeSnapshot = extensions.NewRequestRuntimeSnapshot(f.e.Bus, extensions.SnapshotOptions{
		Generation:    7,
		FeaturePlanes: cs.Freeze(),
	})
	f.e.CompactionDetector = cf.counting
	// Freeze eligibility exactly as immutable-generation construction does,
	// after the feature-on composition is installed: strict wire-resume
	// eligibility must be false here, derived-only eligibility true.
	f.e.prefixReuseEligible = f.e.canProbePrefixReuse()
	f.e.prefixReuseDerivedEligible = f.e.canDerivePrefixReuse()
	require.False(t, f.e.prefixReuseEligible, "fixture must be ineligible for wire decoder resume")
	require.True(t, f.e.prefixReuseDerivedEligible, "fixture must remain eligible for post-decode derived reuse")
	cf.store, cf.bind = leafMemoStoreFor(t, f)
	view := det.ForTurn(f.session.ALegID, true)
	require.NotNil(t, view)
	formatter, ok := view.(interface{ CompactionMemoFormat() string })
	require.True(t, ok, "turn view must expose CompactionMemoFormat")
	cf.epochFmt = formatter.CompactionMemoFormat()
	require.NotEmpty(t, cf.epochFmt)
	return cf
}

func compactionMemoCall(s aipapi.SessionRef, text string) *aipapi.Call {
	return &aipapi.Call{
		Session: s, Route: aipapi.RouteIntent{Selector: prefixReferenceSelector},
		Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart(text)}}},
	}
}

func (cf *compactionMemoFixture) execute(t *testing.T, text string) context.Context {
	t.Helper()
	ctx, _, ok := cf.bind(cf.f.ctx, "legacy-instance", "chat.completions", cf.f.session, prefixReferenceSelector)
	require.True(t, ok, "bind refused")
	stream, err := cf.f.e.Execute(ctx, compactionMemoCall(cf.f.session, text))
	require.NoError(t, err)
	_, err = aipapi.Collect(ctx, stream)
	require.NoError(t, err)
	return ctx
}

// stage collects the call's per-item compaction facts under the given epoch
// format (optionally poisoning item 0's marker mask) and stages+publishes
// them through the real leaf-1 post-decode APIs.
func (cf *compactionMemoFixture) stage(ctx context.Context, t *testing.T, text string, poison bool) {
	t.Helper()
	collect := compactionfacts.NewItemMemo(ctx, nil, cf.epochFmt, true)
	_, err := compactionfacts.ReadDetectorFactsWithMemo(*compactionMemoCall(cf.f.session, text), collect)
	require.NoError(t, err)
	items := collect.DerivedItems()
	require.NotEmpty(t, items)
	stored := make([]prefixreuse.DerivedItem, len(items))
	for i, item := range items {
		stored[i].Format = cf.epochFmt
		stored[i].Exact = item.Frame
		if item.HasFacts {
			facts := item.Facts
			if poison && i == 0 {
				bit, found := compactionfacts.StartMarkerBit(compactionfacts.MarkerCodexCheckpoint)
				require.True(t, found)
				facts.StartMarkerMask |= bit
			}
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
	require.True(t, cf.store.Publish(ctx, cand), "post-decode compaction publication refused")
}

func projectedEvents(events []compaction.Event) []string {
	out := make([]string, 0, len(events))
	for _, ev := range events {
		out = append(out, string(ev.Phase)+"|"+string(ev.RuleID)+"|"+string(ev.Evidence))
	}
	return out
}

// The executor must thread the request memo into the observer-only open
// (post-open, route confirmed), producing compaction events identical to
// the cold open while actually consulting the memo boundary.
func TestPrefixReuse_CompactionMemoObserverOnlyHitMatchesCold(t *testing.T) {
	cf := newCompactionMemoFixture(t, false)
	const markerText = "CONTEXT CHECKPOINT COMPACTION\ncompact now"

	ctx1 := cf.execute(t, markerText)
	coldEvents := projectedEvents(cf.observer.snapshot())
	require.Equal(t, []string{"started|codex.local_checkpoint.v1|signature_strict"}, coldEvents)
	// First turn: no verified entry exists to acquire a memo lease from, so
	// the open takes the collect-only memo boundary (leaf 3 seeding): a nil
	// lookup resolves every fact through the ordinary cold computation
	// while recording them for attachment at publish. No staged fact can
	// be consumed, and the events stay bit-identical to the cold open.
	require.Equal(t, int32(1), cf.counting.memoOpens.Load(), "collect-only seeding must open through the memo boundary")
	require.Zero(t, cf.counting.coldOpens.Load(), "collect-only memo open must not fall back to cold RequestOpened")

	cf.stage(ctx1, t, markerText, false)

	cf.observer.reset()
	cf.counting.memoOpens.Store(0)
	cf.counting.coldOpens.Store(0)
	cf.execute(t, markerText)
	require.Equal(t, int32(1), cf.counting.memoOpens.Load(), "staged turn must hit through the memo open")
	require.Zero(t, cf.counting.coldOpens.Load(), "memo open must not fall back to cold RequestOpened")
	require.Equal(t, coldEvents, projectedEvents(cf.observer.snapshot()), "memo-hit events must equal cold events")
}

// A staged fact from a prior observation epoch must never be consumed
// after a disabled-to-enabled gap: the same poisoned slot that fires in
// the staging epoch is invisible after the gap.
func TestPrefixReuse_CompactionMemoEpochGapRejectsStagedFacts(t *testing.T) {
	cf := newCompactionMemoFixture(t, false)
	const ordinaryText = "ordinary turn history"

	ctx1 := cf.execute(t, ordinaryText)
	require.Empty(t, cf.observer.snapshot())
	cf.stage(ctx1, t, ordinaryText, true)

	// Same epoch: the poisoned staged mask reaches the transaction.
	cf.execute(t, ordinaryText)
	require.Equal(t, []string{"started|codex.local_checkpoint.v1|signature_strict"},
		projectedEvents(cf.observer.snapshot()), "same-epoch poisoned fact must be consumed")

	// Disabled-to-enabled gap: fresh epoch, staged facts unreachable.
	cf.observer.reset()
	cf.detector.ForTurn(cf.f.session.ALegID, false)
	cf.execute(t, ordinaryText)
	require.Empty(t, cf.observer.snapshot(), "cross-epoch staged facts must never be reused")
}

// With a preserver bound, the pre-open preview (and its existing
// request-local open reuse) stays cold: the memo boundary is never taken
// and staged facts, poisoned or not, cannot influence the turn.
func TestPrefixReuse_CompactionMemoPreserverPreviewStaysCold(t *testing.T) {
	cf := newCompactionMemoFixture(t, true)
	const ordinaryText = "ordinary turn history"

	ctx1 := cf.execute(t, ordinaryText)
	cf.stage(ctx1, t, ordinaryText, true)

	cf.observer.reset()
	cf.counting.memoOpens.Store(0)
	before := cf.preserver.before.Load()
	cf.execute(t, ordinaryText)
	require.Greater(t, cf.preserver.before.Load(), before, "preserver preview path must run")
	require.Zero(t, cf.counting.memoOpens.Load(), "pre-open preview turns must never take the memo open")
	require.Empty(t, cf.observer.snapshot(), "poisoned staged facts must not leak into a preview turn")
}

// With no compaction consumer bound (legacy detector-only binding) the
// executor performs no memo work at all: the cold detector observation
// runs, the memo boundary is never taken, and nothing is staged.
func TestPrefixReuse_CompactionMemoZeroConsumerNoMemoWork(t *testing.T) {
	f := newPrefixFixture(t, time.Minute, 2*time.Minute)
	_, bind := leafMemoStoreFor(t, f)
	det := compactiondetect.New(compactiondetect.Config{Now: func() time.Time { return f.now }})
	counting := &memoCountingDetector{inner: det}
	f.e.CompactionDetector = counting

	ctx, _, ok := bind(f.ctx, "legacy-instance", "chat.completions", f.session, prefixReferenceSelector)
	require.True(t, ok)
	stream, err := f.e.Execute(ctx, compactionMemoCall(f.session, "CONTEXT CHECKPOINT COMPACTION"))
	require.NoError(t, err)
	_, err = aipapi.Collect(ctx, stream)
	require.NoError(t, err)
	require.Positive(t, counting.coldOpens.Load(), "control: legacy binding must reach cold RequestOpened")
	require.Zero(t, counting.memoOpens.Load(), "no consumer bound: memo boundary must never be taken")
	require.Zero(t, counting.forTurns.Load(), "no consumer bound: no turn epoch may be pinned for memo work")
}
