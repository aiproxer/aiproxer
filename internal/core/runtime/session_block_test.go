package runtime

import (
	"context"
	"errors"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/core/securesession/domain"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/execview"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/localturn"
)

func TestSessionBlock_DeniesRealResumeButNotFreshSession(t *testing.T) {
	h := newFreezeHarness(t, nil)
	ctx := execview.WithPrincipal(t.Context(), execview.PrincipalView{ID: "freeze-user-block"})
	first := freezeCall("ok:m", "freeze-hint-block")
	stream, err := h.ex.Execute(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	id := first.Session.ALegID
	if first.Session.ResumeToken == "" || id == "" {
		t.Fatal("missing server-owned session carrier")
	}
	result, err := h.ex.lifecycleCoordinator().TerminateSession(ctx, id, "provided", 0)
	if err != nil || result.Scopes != 1 {
		t.Fatalf("termination: %+v %v", result, err)
	}
	if _, err := stream.Recv(ctx); !errors.Is(err, leglifecycle.ErrALegCanceled) {
		t.Fatalf("withdrawn call: %v", err)
	}
	_ = stream.Close()
	resume := func() *aipapi.Call {
		return &aipapi.Call{Session: aipapi.SessionRef{
			ClientSessionID: "freeze-hint-block", AuthoritativeSessionID: first.Session.AuthoritativeSessionID,
			ALegID: id, ResumeToken: first.Session.ResumeToken,
		}, Route: first.Route, Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("resume")}}}}
	}
	failedTurns := func() int {
		t.Helper()
		items, err := h.innerSecure.Audit(ctx, domain.SessionID(first.Session.AuthoritativeSessionID), domain.ReadOptions{})
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, item := range items {
			if item.Action == "turn_outcome" && item.Result == "surfaced_failure" {
				n++
			}
		}
		return n
	}
	beforeDenied := failedTurns()
	if _, err := h.ex.Execute(ctx, resume()); !errors.Is(err, leglifecycle.ErrSessionBlocked) || !aipapi.IsPolicyDenied(err) {
		t.Fatalf("same-lineage resume returned %v", err)
	}
	if got := failedTurns(); got != beforeDenied+1 {
		t.Fatalf("blocked turn was not finished exactly once: failure outcomes %d -> %d", beforeDenied, got)
	}
	if got := h.backendN.Load(); got != 1 {
		t.Fatalf("blocked resume opened provider: %d", got)
	}
	fresh := freezeCall("ok:m", "fresh-hint")
	newStream, err := h.ex.Execute(ctx, fresh)
	if err != nil {
		t.Fatal(err)
	}
	freezeCollect(t, newStream)
	if fresh.Session.ALegID == id {
		t.Fatal("fresh session reused blocked lineage")
	}
	if !h.ex.lifecycleCoordinator().RemoveSessionBlock(id) {
		t.Fatal("remove block failed")
	}
	resumed, err := h.ex.Execute(ctx, resume())
	if err != nil {
		t.Fatal(err)
	}
	freezeCollect(t, resumed)
	if got := h.backendN.Load(); got != 3 {
		t.Fatalf("provider opens = %d, want 3", got)
	}
}

func TestSessionBlock_LocalHandlerRunsWithLiveObservation(t *testing.T) {
	tagger := newFakeTagger()
	var ex *Executor
	handler := &fakeHandler{
		id:   "local-observation",
		mode: sdkhooks.FailClosed,
		matchFn: func(context.Context, aipapi.Call, localturn.Meta) (localturn.MatchResult, error) {
			return localturn.MatchResult{Claimed: true, Indexes: []int{0}, Reason: "test_reason"}, nil
		},
		handleFn: func(context.Context, localturn.HandleInput) (localturn.Reply, error) {
			rows := ex.lifecycleCoordinator().Snapshot()
			if len(rows) != 1 || rows[0].ALegID == "" || len(rows[0].BLegs) != 0 {
				t.Fatalf("local execution was not admitted before Handle: %+v", rows)
			}
			return localturn.Reply{Text: "local reply"}, nil
		},
	}
	ex, _, _ = newLocalExecutor(t, tagger, []localturn.Handler{handler})
	stream, err := executeDetached(t, ex, &aipapi.Call{
		Route: aipapi.RouteIntent{Selector: "openai:gpt-4"},
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	if len(ex.lifecycleCoordinator().Snapshot()) != 0 {
		t.Fatal("local observation retained after close")
	}
}
