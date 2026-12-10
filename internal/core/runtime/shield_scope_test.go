package runtime

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execctx"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/routeoverride"
	"github.com/aiproxer/aiproxer/internal/core/securesession/adapters/memory"
	"github.com/aiproxer/aiproxer/internal/core/securesession/domain"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/execview"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/toolcatalog"
)

func TestResolveRequestScope_AuxiliaryOriginAfterAttribution(t *testing.T) {
	e := &Executor{}
	root := context.Background()
	legacy := execview.WithPrincipal(root, execview.PrincipalView{ID: "legacy"})
	trusted := scope.WithScope(legacy, scope.PrincipalScopeView{Origin: scope.OriginClient, PrincipalID: scope.Known("trusted")})
	for _, tc := range []struct {
		name string
		ctx  context.Context
		id   string
	}{
		{"unknown", root, ""}, {"legacy", legacy, "legacy"}, {"scope", trusted, "trusted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, p, ok := e.resolveRequestScope(execctx.WithAuxiliaryDepth(tc.ctx, 1))
			// ok reports scope presence, not identity presence: an unattributed
			// auxiliary turn still gets the internal origin so Shield leaves it
			// ungoverned.
			if !ok {
				t.Fatal("auxiliary turn did not report scope presence")
			}
			if s.Origin != scope.OriginInternal || s.PrincipalID.String() != tc.id || p.ID != tc.id {
				t.Fatalf("got origin=%q principal=%q/%q; want internal and %q", s.Origin, s.PrincipalID.String(), p.ID, tc.id)
			}
		})
	}
}

type captureCatalogTurn struct {
	prepare func(*policydecision.Turn)
	handle  func(*aipapi.Call)
}

func (captureCatalogTurn) ID() string                        { return "turn-capture" }
func (captureCatalogTurn) Order() int                        { return 0 }
func (captureCatalogTurn) FailureMode() sdkhooks.FailureMode { return sdkhooks.FailClosed }
func (f captureCatalogTurn) PrepareStage(ctx context.Context) sdkhooks.StagePreparation {
	f.prepare(policydecision.TurnFromContext(ctx))
	return sdkhooks.StagePreparation{FailureMode: sdkhooks.FailClosed}
}

func (captureCatalogTurn) StageUnavailable(context.Context, policydecision.Context, sdkhooks.FailureMode) (*policydecision.Record, error) {
	return nil, nil
}

func (f captureCatalogTurn) Handle(_ context.Context, call *aipapi.Call, _ toolcatalog.CatalogMeta, _ toolcatalog.Services) error {
	f.handle(call)
	return nil
}

func TestPolicyTurn_FactsPrecedeCatalogAndSurviveReplacement(t *testing.T) {
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ex := TestExecutor()
	ex.Store = store
	ex.Bus = hooks.New(hooks.Config{})
	secureStore := memory.New(memory.Options{SimulateDurable: true})
	ex.SecureSession = testSecureManager(t, secureStore, store)
	override := &detachedRouteOverrideReader{state: routeoverride.State{Active: true, Selector: "operator:model"}}
	ex.RouteOverrideReader = override
	var captures []*policydecision.Turn
	filter := captureCatalogTurn{
		prepare: func(turn *policydecision.Turn) { captures = append(captures, turn) },
		handle: func(call *aipapi.Call) {
			if call.Route.Selector != "client-alias" {
				t.Fatalf("catalog saw changed mutable route %q", call.Route.Selector)
			}
			call.Route.Selector = "hook:model"
		},
	}
	ex.RuntimeSnapshot = extensions.NewRequestRuntimeSnapshot(ex.Bus, extensions.SnapshotOptions{FeaturePlanes: freezeBundle(testFeatureBundle{ToolCatalogFilters: []toolcatalog.Filter{filter}})})
	clientScope := scope.PrincipalScopeView{
		Origin: scope.OriginClient, SubjectKind: scope.SubjectHuman,
		TenantID: scope.Known("t"), PrincipalID: scope.Known("p"), WorkspaceID: scope.Known("auth-workspace"),
		SafeClaims: map[string]string{"issuer": "test-issuer"},
	}
	ctx := scope.WithScope(t.Context(), clientScope)
	makeCall := func() *aipapi.Call {
		return &aipapi.Call{Session: aipapi.SessionRef{ClientSessionID: "untrusted-session"}, Route: aipapi.RouteIntent{Selector: "client-alias"}, Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hi")}}}}
	}
	prep, _, cleanup, err := ex.prepareRequest(ctx, makeCall())
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	call := prep.call
	if len(captures) != 1 || captures[0] == nil {
		t.Fatalf("captures=%v", captures)
	}
	bound := captures[0]
	f := bound.Facts()
	if f.LogicalRoute != "operator:model" || f.RouteProvenance != policydecision.RouteAuthorizedALegOverride || !f.SessionKnown || f.SessionID == "" || f.SessionID == "untrusted-session" || f.SessionTenant != "t" || f.SessionIssuer != "test-issuer" || call.Route.Selector != "operator:model" || override.called != 1 {
		t.Fatalf("facts=%+v route=%q snapshots=%d", f, call.Route.Selector, override.called)
	}
	record, err := secureStore.LoadByID(ctx, domain.SessionID(call.Session.AuthoritativeSessionID))
	if err != nil {
		t.Fatal(err)
	}
	if f.Scope.WorkspaceID != clientScope.WorkspaceID || record.Workspace.ID != "" ||
		f.SessionWorkspace != record.Workspace.ID || f.SessionID != string(record.SessionID) ||
		f.SessionTenant != record.Owner.Tenant || f.SessionIssuer != record.Owner.Issuer || f.SessionPrincipal != record.Owner.ID {
		t.Fatalf("turn must keep the auth workspace and exact persisted session namespace separate: facts=%+v record workspace=%q owner=%+v", f, record.Workspace.ID, record.Owner)
	}
	facts := prep.recvTurnFacts
	fresh := context.Background()
	if got := policydecision.TurnFromContext(facts.projectContext(fresh, nil)); got != bound {
		t.Fatal("fresh receive lost turn binding")
	}
	if got := policydecision.TurnFromContext(facts.terminalFacts().toRecvTurnFacts(fresh).projectContext(fresh, nil)); got != bound {
		t.Fatal("replacement reconstruction lost turn binding")
	}

	detached := execctx.WithDetachedSession(execctx.WithAuxiliaryDepth(policydecision.WithTurn(ctx, bound), 1), execctx.DetachedSession{})
	_, _, detachedCtx, err := ex.prepareIdentity(detached, ex.Bus, makeCall(), nil)
	if err != nil {
		t.Fatal(err)
	}
	child := policydecision.TurnFromContext(detachedCtx)
	if len(captures) != 1 || child == nil || child == bound {
		t.Fatalf("detached auxiliary must bind a separate turn and skip catalog: %v", captures)
	}
	d := child.Facts()
	if !d.SessionKnown || d.SessionID != "" || d.RouteProvenance != policydecision.RouteUnverified || override.called != 1 || d.Scope.Origin != scope.OriginInternal {
		t.Fatalf("detached inherited parent authority: %+v", d)
	}
}
