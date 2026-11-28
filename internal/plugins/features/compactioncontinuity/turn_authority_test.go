package compactioncontinuity

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/plugins/features/compactioncontinuity/observability"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/compaction"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/session"
)

func TestV2PreparedReleaseRequiresCapturedIncarnation(t *testing.T) {
	_, base, background := openFixture(t)
	port := &turnAuthorityPort{openParentFake: base}
	plugin, err := New(openConfig(t), port)
	if err != nil {
		t.Fatal(err)
	}
	seedPlaintextBoundaryState(t, base)
	meta := openMeta()
	const boundary = "same-boundary"
	preview := compaction.RequestPreview{Kind: compaction.PreviewCompletionCandidate, BoundaryFingerprint: boundary}
	services := compaction.Services{BackgroundAux: background}
	old := testTurnContext(t.Context(), meta, "turn-old")
	next := testTurnContext(t.Context(), meta, "turn-next")

	base.branch.Authority = testTurnAuthority{binding: base.branch.Binding, incarnation: 1}
	caller := openCall()
	if err := plugin.BeforeRequest(old, &caller, preview, meta, services); err != nil || base.state.PendingInjection == nil {
		t.Fatalf("old turn did not prepare injection: %v", err)
	}

	base.state = ParentState{}
	seedPlaintextBoundaryState(t, base)
	base.branch.Authority = testTurnAuthority{binding: base.branch.Binding, incarnation: 2}
	caller = openCall()
	if err := plugin.BeforeRequest(next, &caller, preview, meta, services); err != nil || base.state.PendingInjection == nil {
		t.Fatalf("independent next turn with identical trace did not prepare injection: %v", err)
	}
	meta.AttemptSeq, meta.TransactionID = 1, boundary
	events := []compaction.Event{{Phase: compaction.PhaseStarted, TransactionID: boundary}}
	terminal := aipapi.Event{Kind: aipapi.EventResponseFinished}
	before := cloneOpenState(base.state)
	calls := len(base.order)
	if err := plugin.RequestOpened(old, caller, events, meta, services); err != nil {
		t.Fatal(err)
	}
	if err := plugin.AfterResponseRelease(old, terminal, meta, services); err != nil {
		t.Fatal(err)
	}
	if port.stale != 2 || len(base.order) != calls || !reflect.DeepEqual(before, base.state) {
		t.Fatalf("old Open or release recaptured or changed successor state: stale=%d calls=%v", port.stale, base.order[calls:])
	}

	if err := plugin.AfterResponseRelease(next, terminal, meta, services); err != nil {
		t.Fatal(err)
	}
	if base.state.PendingInjection != nil || base.state.LastReleasedInjection == nil || base.state.LastReleasedInjection.BoundaryKey != boundary {
		t.Fatal("matching next-turn proof did not release the pending target")
	}
	calls = len(base.order)
	if err := plugin.AfterResponseRelease(next, terminal, meta, services); err != nil || len(base.order) != calls {
		t.Fatalf("consumed release proof contacted the port: %v, calls=%v", err, base.order[calls:])
	}
}

func TestV2MissingTurnProofRefusesStockContinuation(t *testing.T) {
	for _, loss := range []string{"expired", "evicted", "open_failed", "reconstructed"} {
		t.Run(loss, func(t *testing.T) {
			plugin, parent, background := openFixture(t)
			seedPlaintextBoundaryState(t, parent)
			meta := openMeta()
			ctx := testTurnContext(t.Context(), meta, "turn-before-loss")
			call := openCall()
			services := compaction.Services{BackgroundAux: background}
			if err := plugin.BeforeRequest(ctx, &call, compaction.RequestPreview{
				Kind: compaction.PreviewCompletionCandidate, BoundaryFingerprint: "boundary",
			}, meta, services); err != nil || parent.state.PendingInjection == nil {
				t.Fatalf("setup did not prepare the target: %v", err)
			}

			switch loss {
			case "expired":
				plugin.turns[turnIdentity(ctx, meta)].expiresAt = time.Now().Add(-time.Second)
			case "evicted":
				recorder := observability.NewRecorder(8)
				plugin.obs = recorder
				for i := range maxCorrelatedTurns {
					newTurn := testTurnContext(t.Context(), meta, "churn-"+strconv.Itoa(i))
					if err := plugin.BeforeRequest(newTurn, &call, compaction.RequestPreview{}, meta, services); err != nil {
						t.Fatal(err)
					}
				}
				if len(plugin.turns) != maxCorrelatedTurns || plugin.turns[turnIdentity(ctx, meta)] != nil {
					t.Fatalf("bounded correlation did not displace its oldest turn: %d", len(plugin.turns))
				}
				if !hasObservation(recorder.Snapshot(), observability.StageCallback, observability.OutcomeSaturated) {
					t.Fatal("active turn displacement was silent")
				}
			case "open_failed":
				if err := plugin.RequestOpenFailed(ctx, meta, services); err != nil {
					t.Fatal(err)
				}
			case "reconstructed":
				var err error
				plugin, err = New(openConfig(t), parent)
				if err != nil {
					t.Fatal(err)
				}
			}

			before := cloneOpenState(parent.state)
			calls, jobs := len(parent.order), len(background.submits)
			meta.AttemptSeq, meta.TransactionID = 1, "boundary"
			event := aipapi.Event{Kind: aipapi.EventResponseFinished, Opaque: []byte("exact")}
			delivered := event
			if err := plugin.RequestOpened(ctx, call, []compaction.Event{{Phase: compaction.PhaseStarted, TransactionID: "boundary"}}, meta, services); err != nil {
				t.Fatal(err)
			}
			if err := plugin.BeforeResponseRelease(ctx, &delivered, compaction.ResponsePreview{
				Kind: compaction.PreviewCompletionCandidate, TransactionID: "boundary",
			}, meta, services); err != nil {
				t.Fatal(err)
			}
			if err := plugin.AfterResponseRelease(ctx, delivered, meta, services); err != nil {
				t.Fatal(err)
			}
			if len(parent.order) != calls || len(background.submits) != jobs || !reflect.DeepEqual(parent.state, before) || !reflect.DeepEqual(event, delivered) {
				t.Fatalf("unavailable turn proof authorized work: calls=%v", parent.order[calls:])
			}
		})
	}
}

func TestV2CompletedTurnChurnKeepsActivePreparedAuthority(t *testing.T) {
	plugin, parent, _ := openFixture(t)
	seedPlaintextBoundaryState(t, parent)
	meta := openMeta()
	call := openCall()
	active := testTurnContext(t.Context(), meta, "held-turn")
	if err := plugin.BeforeRequest(active, &call, compaction.RequestPreview{
		Kind: compaction.PreviewCompletionCandidate, BoundaryFingerprint: "held",
	}, meta, compaction.Services{}); err != nil || parent.state.PendingInjection == nil {
		t.Fatalf("held turn did not prepare the target: %v", err)
	}
	calls := len(parent.order)
	meta.AttemptSeq = 1
	terminal := aipapi.Event{Kind: aipapi.EventResponseFinished}
	for i := range maxCorrelatedTurns + 1 {
		other := testTurnContext(t.Context(), meta, "completed-"+strconv.Itoa(i))
		prerequest := meta
		prerequest.AttemptSeq = 0
		if err := plugin.BeforeRequest(other, &call, compaction.RequestPreview{}, prerequest, compaction.Services{}); err != nil {
			t.Fatal(err)
		}
		if err := plugin.AfterResponseRelease(other, terminal, meta, compaction.Services{}); err != nil {
			t.Fatal(err)
		}
	}
	if len(plugin.turns) != 1 || plugin.turns[turnIdentity(active, meta)] == nil || len(parent.order) != calls {
		t.Fatalf("completed turns displaced active authority or touched the port: records=%d calls=%v", len(plugin.turns), parent.order[calls:])
	}
	meta.TransactionID = "held"
	if err := plugin.AfterResponseRelease(active, terminal, meta, compaction.Services{}); err != nil {
		t.Fatal(err)
	}
	if parent.state.LastReleasedInjection == nil || parent.state.LastReleasedInjection.BoundaryKey != "held" || len(plugin.turns) != 0 {
		t.Fatal("surviving active preparation did not release its exact target")
	}
}

func TestV2UnclaimedTurnAllowsFirstResponseOnlyCapture(t *testing.T) {
	plugin, parent, background := openFixture(t)
	seedPlaintextBoundaryState(t, parent)
	meta := openMeta()
	ctx := testTurnContext(t.Context(), meta, "response-only")
	call := openCall()
	services := compaction.Services{BackgroundAux: background}
	if err := plugin.BeforeRequest(ctx, &call, compaction.RequestPreview{}, meta, services); err != nil {
		t.Fatal(err)
	}
	if len(parent.order) != 0 {
		t.Fatalf("a noncandidate request captured authority: %v", parent.order)
	}
	meta.AttemptSeq, meta.TransactionID = 1, "response-boundary"
	if err := plugin.RequestOpened(ctx, call, nil, meta, services); err != nil {
		t.Fatal(err)
	}
	event := aipapi.Event{Kind: aipapi.EventResponseFinished, Opaque: []byte("exact")}
	delivered := event
	if err := plugin.BeforeResponseRelease(ctx, &delivered, compaction.ResponsePreview{
		Kind: compaction.PreviewCompletionCandidate, TransactionID: meta.TransactionID,
	}, meta, services); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(parent.order, []string{"capture-meta", "snapshot", "injection-set"}) ||
		parent.state.PendingInjection == nil || parent.state.PendingInjection.BoundaryKey != meta.TransactionID {
		t.Fatalf("first response-only callback did not claim the observed turn: %v", parent.order)
	}
	before := len(parent.order)
	if err := plugin.AfterResponseRelease(ctx, delivered, meta, services); err != nil {
		t.Fatal(err)
	}
	if len(parent.order) != before || parent.state.PendingInjection == nil || parent.state.LastReleasedInjection != nil || !reflect.DeepEqual(event, delivered) {
		t.Fatal("response-only capture without a prepared injection released a watermark or changed the event")
	}
}

func testTurnContext(ctx context.Context, meta compaction.PreservationMeta, turn string) context.Context {
	return session.WithSessionView(ctx, session.SessionView{
		AuthoritativeSessionID: meta.SessionID, ALegID: meta.ALegID, TurnID: turn,
	})
}

type testTurnAuthority struct {
	binding     string
	incarnation uint64
}

func (a testTurnAuthority) Binding() string { return a.binding }

type turnAuthorityPort struct {
	*openParentFake
	stale int
}

func (p *turnAuthorityPort) Snapshot(ctx context.Context, branch ParentBranch) (ParentState, error) {
	if branch.Authority != p.branch.Authority {
		p.stale++
		return ParentState{}, errors.New("retired captured incarnation")
	}
	return p.openParentFake.Snapshot(ctx, branch)
}
