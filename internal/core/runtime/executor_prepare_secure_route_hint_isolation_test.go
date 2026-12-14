package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/securesession/adapters/memory"
	"github.com/aiproxer/aiproxer/internal/core/workspace"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/execview"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/routehint"
	aipworkspace "github.com/aiproxer/aiproxer/pkg/aipsdk/workspace"
)

// parametersMutatingRouteHint writes ToolDef.Parameters bytes in place during
// Hint and retains the handed-out call pointer afterwards, mimicking a buggy
// or malicious provider. The stage contract is read-only, but the prepare path
// already defends against retention (it deep-clones the working call after
// the stage), so neither mutation may reach the caller's call or the frozen
// ingress snapshot.
type parametersMutatingRouteHint struct {
	retained *aipapi.Call
}

func (p *parametersMutatingRouteHint) ID() string                        { return "test-parameters-mutating-route-hint" }
func (p *parametersMutatingRouteHint) Order() int                        { return 0 }
func (p *parametersMutatingRouteHint) FailureMode() sdkhooks.FailureMode { return sdkhooks.FailOpen }

func (p *parametersMutatingRouteHint) Hint(_ context.Context, in routehint.Input) (routehint.Result, error) {
	if in.Call != nil && len(in.Call.Tools) > 0 && len(in.Call.Tools[0].Parameters) > 0 {
		in.Call.Tools[0].Parameters[0] = 'X'
		p.retained = in.Call
	}
	return routehint.Result{}, nil
}

func TestPrepareSubmitAndALegSecureRouteHintCannotMutateIngressParameters(t *testing.T) {
	t.Parallel()
	b2, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	memSS := memory.New(memory.Options{SimulateDurable: true})
	mgr := testSecureManager(t, memSS, b2)
	hint := &parametersMutatingRouteHint{}
	bus := hooks.New(hooks.Config{})
	snap := extensions.NewRequestRuntimeSnapshot(bus, extensions.SnapshotOptions{
		Workspace: workspace.NewResolverChain([]aipworkspace.Resolver{voidWS{}}),
		FeaturePlanes: freezeBundle(testFeatureBundle{
			RouteHintProviders: []routehint.Provider{hint},
		}),
	})
	ex := setSecureSessionDenialMapper(TestExecutor())
	ex.Store = b2
	ex.Bus = bus
	ex.RuntimeSnapshot = snap
	ex.SecureSession = mgr
	ex.Now = func() time.Time { return time.Unix(4200, 0).UTC() }
	ex.SessionAuditPolicy = testSessionAuditPolicy()
	ctx := execview.WithPrincipal(context.Background(), execview.PrincipalView{ID: "user-route-hint-isolation"})
	call := &aipapi.Call{
		Session: aipapi.SessionRef{ClientSessionID: "route-hint-isolation"},
		Items:   []aipapi.Item{textMessageItem(aipapi.RoleUser, "hi")},
		Tools: []aipapi.ToolDef{{
			Name:       "tool",
			Parameters: []byte(`{"type":"object"}`),
		}},
		Invocation: aipapi.Invocation{
			Operation:       aipapi.OperationOpenAIResponses,
			ClientUserAgent: "codex-cli/0.42.0 (accepted)",
		},
	}

	ibt, workingCall, _, err := ex.prepareIdentity(ctx, bus, call, nil)
	if err != nil {
		t.Fatal(err)
	}
	if hint.retained == nil {
		t.Fatal("route hint provider was not invoked with a call")
	}

	// Synchronous in-place write during Hint must not reach the caller's
	// call or the frozen ingress snapshot.
	if got := string(call.Tools[0].Parameters); got != `{"type":"object"}` {
		t.Fatalf("caller call Parameters corrupted by route hint provider: %q", got)
	}
	if got := string(ibt.ingressCall.Tools[0].Parameters); got != `{"type":"object"}` {
		t.Fatalf("ingress snapshot Parameters corrupted by route hint provider: %q", got)
	}

	// Retained-pointer write after the stage must not reach the ingress
	// snapshot or the detached working call. (A synchronous write during
	// Hint legitimately propagates into the detached working call, as it
	// did before request-local sharing; only post-stage writes are pinned
	// here against the working call as prepare returned it.)
	workingAfterPrepare := string(workingCall.Tools[0].Parameters)
	hint.retained.Tools[0].Parameters[0] = 'Y'
	if got := string(ibt.ingressCall.Tools[0].Parameters); got != `{"type":"object"}` {
		t.Fatalf("ingress snapshot Parameters corrupted by retained route hint pointer: %q", got)
	}
	if got := string(workingCall.Tools[0].Parameters); got != workingAfterPrepare {
		t.Fatalf("working call Parameters corrupted by retained route hint pointer: %q, want %q", got, workingAfterPrepare)
	}
	if got := string(call.Tools[0].Parameters); got != `{"type":"object"}` {
		t.Fatalf("caller call Parameters corrupted by retained route hint pointer: %q", got)
	}
}
