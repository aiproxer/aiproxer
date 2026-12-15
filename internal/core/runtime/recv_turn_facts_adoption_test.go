package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execctx"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/securesession/adapters/memory"
	"github.com/aiproxer/aiproxer/internal/core/workspace"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	aipworkspace "github.com/aiproxer/aiproxer/pkg/aipsdk/workspace"
)

type retainingSubmitHook struct {
	captured **aipapi.Call
}

func (h retainingSubmitHook) ID() string                        { return "retaining-submit" }
func (h retainingSubmitHook) Order() int                        { return 0 }
func (h retainingSubmitHook) FailureMode() sdkhooks.FailureMode { return sdkhooks.FailOpen }
func (h retainingSubmitHook) Handle(_ context.Context, call *aipapi.Call, _ *sdkhooks.SubmitMeta) (sdkhooks.SubmitDecision, error) {
	*h.captured = call
	return sdkhooks.SubmitDecision{}, nil
}

func firstItemText(t *testing.T, call *aipapi.Call) string {
	t.Helper()
	if call == nil || len(call.Items) == 0 || len(call.Items[0].Content) == 0 {
		t.Fatalf("call has no first item text: %+v", call)
	}
	return call.Items[0].Content[0].Text
}

func assertTurnFactsText(t *testing.T, prep *preparedRequest, want string) {
	t.Helper()
	if got := firstItemText(t, &prep.baseline); got != want {
		t.Fatalf("baseline text = %q, want %q", got, want)
	}
	if got := firstItemText(t, &prep.recvTurnFacts.conversationFilteredBaseline); got != want {
		t.Fatalf("filtered baseline text = %q, want %q", got, want)
	}
	if got := firstItemText(t, &prep.ingressCall); got != want {
		t.Fatalf("ingress text = %q, want %q", got, want)
	}
}

func detachedAdoptionPrep(t *testing.T) (*preparedRequest, **aipapi.Call) {
	t.Helper()
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var captured *aipapi.Call
	ex := TestExecutor()
	ex.Store = store
	ex.Bus = hooks.New(hooks.Config{SubmitHooks: []sdkhooks.SubmitHook{retainingSubmitHook{captured: &captured}}})
	ex.Now = func() time.Time { return time.Unix(3200, 0) }

	ctx := execctx.WithDetachedSession(context.Background(), execctx.DetachedSession{})
	call := &aipapi.Call{Items: []aipapi.Item{textMessageItem(aipapi.RoleUser, "extract")}}
	prep, _, cleanup, err := ex.prepareRequest(ctx, call)
	if err != nil {
		t.Fatalf("prepareRequest detached: %v", err)
	}
	t.Cleanup(cleanup)
	t.Cleanup(func() { ex.lifecycleCoordinator().EndALeg(prep.identity.aLeg.ALegID) })
	if captured == nil {
		t.Fatal("submit hook did not capture the working call")
	}
	return prep, &captured
}

func TestPrepareRequestDetached_RetainedSubmitCallCannotMutateTurnFacts(t *testing.T) {
	t.Parallel()

	prep, captured := detachedAdoptionPrep(t)

	(*captured).Items[0].Content[0].Text = "hook-mutated"

	if got := firstItemText(t, prep.call); got != "extract" {
		t.Fatalf("prepared call text = %q, want %q", got, "extract")
	}
	assertTurnFactsText(t, prep, "extract")
}

func TestPrepareRequestDetached_PreparedCallCannotMutateFilteredBaseline(t *testing.T) {
	t.Parallel()

	prep, _ := detachedAdoptionPrep(t)

	prep.call.Items[0].Content[0].Text = "call-mutated"

	assertTurnFactsText(t, prep, "extract")
}

func secureAdoptionPrep(t *testing.T) (*preparedRequest, **aipapi.Call) {
	t.Helper()
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	secureStore := memory.New(memory.Options{SimulateDurable: true})
	mgr := testSecureManager(t, secureStore, store)
	var captured *aipapi.Call
	ex := TestExecutor()
	ex.Store = store
	ex.Bus = hooks.New(hooks.Config{SubmitHooks: []sdkhooks.SubmitHook{retainingSubmitHook{captured: &captured}}})
	ex.SecureSession = mgr
	ex.SyntheticLocalPrincipal = true
	ex.Now = func() time.Time { return time.Unix(3200, 0) }
	ex.RuntimeSnapshot = extensions.NewRequestRuntimeSnapshot(ex.Bus, extensions.SnapshotOptions{
		Workspace: workspace.NewResolverChain([]aipworkspace.Resolver{voidWS{}}),
	})
	setSecureSessionDenialMapper(ex)

	call := &aipapi.Call{Items: []aipapi.Item{textMessageItem(aipapi.RoleUser, "extract")}}
	prep, _, cleanup, err := ex.prepareRequest(context.Background(), call)
	if err != nil {
		t.Fatalf("prepareRequest secure: %v", err)
	}
	t.Cleanup(cleanup)
	t.Cleanup(func() { ex.lifecycleCoordinator().EndALeg(prep.identity.aLeg.ALegID) })
	if captured == nil {
		t.Fatal("submit hook did not capture the working call")
	}
	return prep, &captured
}

func TestPrepareRequestSecure_PreparedAndSubmitCallsCannotMutateTurnFacts(t *testing.T) {
	t.Parallel()

	prep, captured := secureAdoptionPrep(t)

	(*captured).Items[0].Content[0].Text = "hook-mutated"
	if got := firstItemText(t, prep.call); got != "extract" {
		t.Fatalf("prepared call text = %q, want %q", got, "extract")
	}
	assertTurnFactsText(t, prep, "extract")

	prep.call.Items[0].Content[0].Text = "call-mutated"
	assertTurnFactsText(t, prep, "extract")
}

func TestEnsureRecvTurnFacts_ClonesAliasedIdentityCalls(t *testing.T) {
	t.Parallel()

	base := aipapi.Call{ID: "ensure-facts", Items: []aipapi.Item{textMessageItem(aipapi.RoleUser, "original")}}
	ingress := base
	filtered := base
	identity := &identityBoundTurn{
		traceID:                      "trace",
		aLeg:                         b2bua.ALegRecord{ALegID: "a-leg"},
		ingressCall:                  &ingress,
		conversationFilteredBaseline: &filtered,
	}
	prep := &preparedRequest{identity: identity, call: &base}

	prep.ensureRecvTurnFacts(context.Background())

	base.Items[0].Content[0].Text = "mutated"
	assertTurnFactsText(t, prep, "original")
}
