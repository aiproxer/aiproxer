package compaction

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/auxreq"
	"github.com/aiproxer/aiproxer/internal/core/execctx"
	corestate "github.com/aiproxer/aiproxer/internal/core/state"
	featurecontinuity "github.com/aiproxer/aiproxer/internal/plugins/features/compactioncontinuity"
	"github.com/aiproxer/aiproxer/internal/plugins/features/compactioncontinuity/state"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/auxiliary"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/compaction"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/session"
	aipstate "github.com/aiproxer/aiproxer/pkg/aipsdk/state"
)

func TestCapturedParentRetirementDuringAwaitKeepsSuccessorJob(t *testing.T) {
	ctx := capturedJobContext(t.Context(), "principal")
	now := func() time.Time { return time.Unix(1_700_000_000, 0).UTC() }
	store := corestate.NewMem(now)
	cfg := state.Config{Store: store, Now: now, MaxEntries: 1}
	readSelector := func(ctx context.Context, out any) (bool, time.Time, error) {
		return corestate.GetMemWithDeadline(ctx, store, aipstate.ScopeGlobal, "aip.compaction-continuity/branch-coordinator/v1", "process", out)
	}
	open := func() (*state.BranchCoordinator, *ParentPort, *featurecontinuity.Plugin) {
		t.Helper()
		coordinator, err := state.NewV2BranchCoordinator(ctx, cfg, readSelector)
		if err != nil {
			t.Fatal(err)
		}
		port, err := NewParentPort(coordinator)
		if err != nil {
			t.Fatal(err)
		}
		plugin, err := featurecontinuity.New(featurecontinuity.Config{
			Extractor: featurecontinuity.ExtractorConfig{Enabled: true, Route: "extractor/model"},
			Barrier:   featurecontinuity.BarrierConfig{Timeout: 5 * time.Second},
		}, port)
		if err != nil {
			t.Fatal(err)
		}
		return coordinator, port, plugin
	}
	coordinator, port, plugin := open()
	meta := compaction.PreservationMeta{TraceID: "retained-old-turn", SessionID: "session", ALegID: "parent-a", BLegID: "primary-b"}
	background := &retainedJobFixture{entered: make(chan struct{}), released: make(chan struct{})}
	release := sync.OnceFunc(func() { close(background.released) })
	t.Cleanup(release)
	services := compaction.Services{BackgroundAux: background}
	call := aipapi.Call{Items: []aipapi.Item{
		{Kind: aipapi.ItemKindMessage, ID: "msg-0", Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "Plan: retain the bounded continuity state before the next turn."}}},
		{Kind: aipapi.ItemKindMessage, ID: "msg-1", Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "I choose the bounded mode and require continuity."}}},
	}}
	if err := plugin.RequestOpened(ctx, call, []compaction.Event{{
		Phase: compaction.PhaseStarted, TransactionID: "transaction", BLegID: "primary-b",
	}}, meta, services); err != nil {
		t.Fatal(err)
	}
	old, err := port.CaptureMeta(ctx, meta)
	if err != nil {
		t.Fatal(err)
	}
	initial, err := port.ValidatePendingJob(ctx, old, retainedJobID)
	if err != nil || initial.Revision != 1 || background.submits != 1 {
		t.Fatalf("pending fixture: revision=%d submits=%d err=%v", initial.Revision, background.submits, err)
	}
	preview := compaction.ResponsePreview{Kind: compaction.PreviewCompletionCandidate, TransactionID: "transaction"}
	event := aipapi.Event{Kind: aipapi.EventResponseFinished, Opaque: []byte(`{"opaque":"exact"}`)}
	observed := event
	done := make(chan error, 1)
	go func() { done <- plugin.BeforeResponseRelease(ctx, &observed, preview, meta, services) }()
	select {
	case <-background.entered:
	case err := <-done:
		t.Fatalf("old response never reached Await: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("old response never reached Await")
	}

	key, err := state.NewBranchKey(meta.SessionID, meta.ALegID, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := coordinator.Retire(ctx, key); err != nil {
		t.Fatal(err)
	}
	successor, err := port.CaptureMeta(ctx, meta)
	if err != nil || successor.Binding != old.Binding {
		t.Fatalf("stable binding was not reused: %v", err)
	}
	if _, err := port.CommitCapsule(ctx, successor, 0, initial.CapsuleJSON, initial.CapsuleDigest, initial.SourceHighWatermark); err != nil {
		t.Fatal(err)
	}
	if _, err := port.CommitSource(ctx, successor, 1, initial.SourceJSON, initial.SourceHighWatermark); err != nil {
		t.Fatal(err)
	}
	if _, err := port.RecordPendingJob(ctx, successor, retainedJobID, 1); err != nil {
		t.Fatal(err)
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(observed, event) || background.awaits != 1 || len(background.forgotten) != 0 {
		t.Fatalf("stale completion affected event or result: awaits=%d forgotten=%v", background.awaits, background.forgotten)
	}
	if _, err := port.ValidatePendingJob(ctx, old, retainedJobID); !errors.Is(err, state.ErrStaleBranchCapture) {
		t.Fatalf("retired capture authorized successor work: %v", err)
	}
	if state, err := port.ValidatePendingJob(ctx, successor, retainedJobID); err != nil || state.Revision != 1 || state.PendingInjection != nil {
		t.Fatalf("successor state changed: revision=%d injection=%v err=%v", state.Revision, state.PendingInjection, err)
	}

	_, newPort, newPlugin := open()
	fresh, err := newPort.CaptureMeta(ctx, meta)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := newPort.ValidatePendingJob(ctx, successor, retainedJobID); !errors.Is(err, state.ErrStaleBranchCapture) {
		t.Fatalf("old port handle crossed reconstruction: %v", err)
	}
	if _, err := newPort.ValidatePendingJob(capturedJobContext(ctx, "other-principal"), fresh, retainedJobID); !errors.Is(err, state.ErrStaleBranchCapture) {
		t.Fatalf("wrong scope authorized pending work: %v", err)
	}
	wrongLeg := execctx.WithViews(ctx, execctx.Views{
		Scope:   scope.PrincipalScopeView{PrincipalID: scope.Known("principal")},
		Session: session.SessionView{AuthoritativeSessionID: meta.SessionID, ALegID: "other-a-leg"},
	})
	if _, err := newPort.ValidatePendingJob(wrongLeg, fresh, retainedJobID); !errors.Is(err, state.ErrStaleBranchCapture) {
		t.Fatalf("wrong A-leg authorized pending work: %v", err)
	}
	meta.TraceID = "retained-fresh-turn"
	if err := newPlugin.BeforeRequest(ctx, &call, compaction.RequestPreview{}, meta, services); err != nil {
		t.Fatal(err)
	}
	meta.AttemptSeq = 1
	if err := newPlugin.BeforeResponseRelease(ctx, &observed, preview, meta, services); err != nil {
		t.Fatal(err)
	}
	final, err := newPort.Snapshot(ctx, fresh)
	if err != nil || final.Revision != 2 || final.PendingJobID != "" {
		t.Fatalf("fresh owner did not merge retained result: revision=%d job=%q err=%v", final.Revision, final.PendingJobID, err)
	}
	if background.submits != 1 || background.awaits != 2 || !reflect.DeepEqual(background.forgotten, []auxiliary.JobID{retainedJobID}) ||
		!reflect.DeepEqual(observed, event) {
		t.Fatalf("consumption submitted or forgot incorrectly: submits=%d awaits=%d forgotten=%v", background.submits, background.awaits, background.forgotten)
	}
	expired := auxiliary.JobID("expired-result")
	before, err := newPort.RecordPendingJob(ctx, fresh, expired, 2)
	if err != nil {
		t.Fatal(err)
	}
	if err := newPlugin.BeforeResponseRelease(ctx, &observed, preview, meta, services); err != nil {
		t.Fatal(err)
	}
	after, err := newPort.Snapshot(ctx, fresh)
	if err != nil || !reflect.DeepEqual(before, after) || background.submits != 1 || background.awaits != 3 ||
		!reflect.DeepEqual(background.forgotten, []auxiliary.JobID{retainedJobID, expired}) ||
		!reflect.DeepEqual(observed, event) {
		t.Fatalf("expired job changed successor state or disposition: submits=%d awaits=%d forgotten=%v err=%v",
			background.submits, background.awaits, background.forgotten, err)
	}
}

func TestCapturedParentRefusesOtherFallbackTenant(t *testing.T) {
	port := newTestPort(t)
	ctxForTenant := func(id string) context.Context {
		return execctx.WithViews(t.Context(), execctx.Views{
			Scope:   scope.PrincipalScopeView{TenantID: scope.Known(id)},
			Session: session.SessionView{ALegID: "parent-a"},
		})
	}
	owner := ctxForTenant("tenant-a")
	parent, err := port.CaptureMeta(owner, compaction.PreservationMeta{ALegID: "parent-a"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := port.RecordPendingJob(owner, parent, retainedJobID, 0); err != nil {
		t.Fatal(err)
	}
	foreign := ctxForTenant("tenant-b")
	if _, err := port.ValidatePendingJob(foreign, parent, retainedJobID); !errors.Is(err, state.ErrStaleBranchCapture) {
		t.Fatalf("other fallback tenant authorized pending work: %v", err)
	}
	if _, err := port.ValidatePendingJob(owner, parent, retainedJobID); err != nil {
		t.Fatalf("original fallback tenant lost pending work: %v", err)
	}
}

const retainedJobID auxiliary.JobID = "same-retained-job"

type retainedJobFixture struct {
	entered, released chan struct{}
	submits, awaits   int
	forgotten         []auxiliary.JobID
}

func (f *retainedJobFixture) SubmitCollect(context.Context, auxiliary.Request, auxiliary.SubmitOptions) (auxiliary.JobID, error) {
	f.submits++
	return retainedJobID, nil
}

func (f *retainedJobFixture) Await(ctx context.Context, id auxiliary.JobID) (aipapi.Collected, error) {
	f.awaits++
	if id != retainedJobID {
		return aipapi.Collected{}, auxreq.ErrJobNotFound
	}
	if f.awaits == 1 {
		close(f.entered)
		select {
		case <-f.released:
		case <-ctx.Done():
			return aipapi.Collected{}, ctx.Err()
		}
	}
	var out aipapi.Collected
	out.Text.WriteString(`{"schema_version":1,"base_revision":1,"facts":[],"plan_updates":[],"decision_updates":[{"id":"decision-ready","conflict_key":"runtime.mode","supersedes":[],"statement":"Use bounded mode.","status":"active","rationale":"explicit","source_ref":"msg-1"}],"remove_or_supersede":[]}`)
	return out, nil
}

func (f *retainedJobFixture) Forget(id auxiliary.JobID) { f.forgotten = append(f.forgotten, id) }

func capturedJobContext(ctx context.Context, principal string) context.Context {
	return execctx.WithViews(ctx, execctx.Views{
		Scope:   scope.PrincipalScopeView{PrincipalID: scope.Known(principal)},
		Session: session.SessionView{AuthoritativeSessionID: "session", ALegID: "parent-a"},
	})
}
