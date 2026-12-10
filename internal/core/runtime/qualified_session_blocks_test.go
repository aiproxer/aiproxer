package runtime

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execctx"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/localturn"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

type sessionBlockFetch struct {
	b2bua.Store
	fetched func(string) error
}

func (s sessionBlockFetch) FetchALeg(ctx context.Context, id string) (b2bua.ALegRecord, error) {
	a, err := s.Store.FetchALeg(ctx, id)
	if err == nil {
		err = s.fetched(a.ALegID)
	}
	return a, err
}

type sessionBlockSubmit struct {
	coordinator *leglifecycle.Coordinator
	qualifier   scope.Qualifier
	automatic   bool
	calls       int
}

func (*sessionBlockSubmit) ID() string                        { return "session-block-before-registration" }
func (*sessionBlockSubmit) Order() int                        { return 0 }
func (*sessionBlockSubmit) FailureMode() sdkhooks.FailureMode { return sdkhooks.FailClosed }
func (s *sessionBlockSubmit) Handle(_ context.Context, call *aipapi.Call, _ *sdkhooks.SubmitMeta) (sdkhooks.SubmitDecision, error) {
	s.calls++
	err := installQualifiedSessionBlock(s.coordinator, call.Session.ALegID, s.qualifier, s.automatic)
	return sdkhooks.SubmitDecision{}, err
}

func qualifiedSessionView(tenant, department scope.Value) scope.PrincipalScopeView {
	return scope.PrincipalScopeView{Origin: scope.OriginClient, SubjectKind: scope.SubjectHuman, PrincipalID: scope.Known("user"), CredentialID: scope.Known("credential"), TenantID: tenant, DepartmentID: department, AuthMethod: scope.Known("test")}
}

func installQualifiedSessionBlock(c *leglifecycle.Coordinator, id string, q scope.Qualifier, automatic bool) error {
	if !automatic {
		return c.ApplySessionSnapshot(1, []leglifecycle.SessionBlock{{ALegID: id, Qualifier: q}})
	}
	prepared, err := leglifecycle.PrepareAutomaticSessionBlocks([]leglifecycle.AutomaticSessionBlock{{SessionBlockKey: leglifecycle.SessionBlockKey{ALegID: id, Qualifier: q}, ExpiresAt: time.Now().Add(time.Hour)}})
	if err != nil {
		return err
	}
	c.InstallAutomaticSessionBlocks(prepared)
	return nil
}

func TestQualifiedSessionAdmission_ExecutorPostFetchBeforeProvider(t *testing.T) {
	for _, automatic := range []bool{false, true} {
		t.Run(map[bool]string{false: "manual", true: "automatic"}[automatic], func(t *testing.T) {
			testQualifiedSessionPostFetch(t, automatic)
		})
	}
}

func testQualifiedSessionPostFetch(t *testing.T, automatic bool) {
	q := scope.Qualifier{Tenant: scope.Known("a"), Department: scope.Known("dept")}
	for _, detached := range []bool{false, true} {
		for _, tc := range []struct {
			name               string
			tenant, department scope.Value
			denied             bool
		}{
			{"own", q.Tenant, q.Department, true},
			{"foreign", scope.Known("b"), q.Department, false},
			{"sibling", q.Tenant, scope.Known("other"), false},
			{"unknown", scope.Unknown(), scope.Unknown(), false},
			{"known-empty", scope.Known(""), scope.Known(""), false},
		} {
			t.Run(tc.name+map[bool]string{true: "-detached", false: "-secure"}[detached], func(t *testing.T) {
				h := newFreezeHarness(t, nil)
				submits := &atomic.Int32{}
				h.ex.Bus = hooks.New(hooks.Config{SubmitHooks: []sdkhooks.SubmitHook{&countSubmitHook{n: submits}}})
				called := 0
				h.ex.Store = sessionBlockFetch{Store: h.ex.Store, fetched: func(id string) error {
					called++
					return installQualifiedSessionBlock(h.ex.lifecycleCoordinator(), id, q, automatic)
				}}
				ctx := scope.WithScope(t.Context(), qualifiedSessionView(tc.tenant, tc.department))
				call := freezeCall("ok:m", "a")
				call.Session.Metadata = map[string]string{"tenant": "a", "department": "dept"}
				if detached {
					ctx = execctx.WithDetachedSession(ctx, execctx.DetachedSession{})
					seed, err := h.cont.CreateALeg(ctx, "")
					if err != nil {
						t.Fatal(err)
					}
					call.Session.ALegID = seed.ALegID
				}
				stream, err := h.ex.Execute(ctx, call)
				if stream != nil {
					defer func() { _ = stream.Close() }()
				}
				if called != 1 {
					t.Fatal("post-fetch witness missing", called, err)
				}
				if tc.denied {
					if !errors.Is(err, leglifecycle.ErrSessionBlocked) || !aipapi.IsPolicyDenied(err) || h.backendN.Load() != 0 || submits.Load() != 0 {
						t.Fatal("post-fetch denial occurred after submit/provider work", err, h.backendN.Load(), submits.Load())
					}
				} else {
					if err != nil {
						t.Fatal("qualified rule broadened to foreign/sibling/unknown request", err)
					}
					freezeCollect(t, stream)
					if h.backendN.Load() != 1 || submits.Load() != 1 {
						t.Fatal("allowed provider witness missing")
					}
				}
			})
		}
	}
}

func TestQualifiedSessionAdmission_AtomicRegistrationAfterEarlierRecheck(t *testing.T) {
	for _, automatic := range []bool{false, true} {
		t.Run(map[bool]string{false: "manual", true: "automatic"}[automatic], func(t *testing.T) {
			testQualifiedSessionRegistration(t, automatic)
		})
	}
}

func testQualifiedSessionRegistration(t *testing.T, automatic bool) {
	q := scope.Qualifier{Tenant: scope.Known("a"), Department: scope.Known("dept")}
	for _, mode := range []string{"secure", "detached", "local"} {
		for _, foreign := range []bool{false, true} {
			t.Run(mode+map[bool]string{true: "-foreign", false: "-own"}[foreign], func(t *testing.T) {
				h := newFreezeHarness(t, nil)
				ex := h.ex
				var local *fakeHandler
				if mode == "local" {
					local = &fakeHandler{id: "qualified-local", mode: sdkhooks.FailClosed, matchFn: func(context.Context, aipapi.Call, localturn.Meta) (localturn.MatchResult, error) {
						return localturn.MatchResult{Claimed: true, Indexes: []int{0}, Reason: "test_reason"}, nil
					}}
					ex, _, _ = newLocalExecutor(t, newFakeTagger(), []localturn.Handler{local})
				}
				hook := &sessionBlockSubmit{coordinator: ex.lifecycleCoordinator(), qualifier: q, automatic: automatic}
				ex.Bus = hooks.New(hooks.Config{SubmitHooks: []sdkhooks.SubmitHook{hook}})
				tenant := q.Tenant
				if foreign {
					tenant = scope.Known("b")
				}
				ctx := scope.WithScope(t.Context(), qualifiedSessionView(tenant, q.Department))
				if mode != "secure" {
					ctx = execctx.WithDetachedSession(ctx, execctx.DetachedSession{ParentALegID: "a", ParentSessionID: "dept"})
				}
				call := freezeCall("ok:m", "a")
				if local != nil {
					call.Items = aipapi.NormalizedItems(*call)
					call.Messages = nil
				}
				call.Session.Metadata = map[string]string{"tenant": "a", "department": "dept"}
				stream, err := ex.Execute(ctx, call)
				if stream != nil {
					defer func() { _ = stream.Close() }()
				}
				if hook.calls != 1 {
					t.Fatal("earlier post-fetch check did not pass to controlled submit witness", hook.calls, err)
				}
				if !foreign {
					if !errors.Is(err, leglifecycle.ErrSessionBlocked) || !aipapi.IsPolicyDenied(err) || h.backendN.Load() != 0 {
						t.Fatal("registration fence lost race", err, h.backendN.Load())
					}
					if local != nil && local.handleCalls.Load() != 0 {
						t.Fatal("blocked local Handle executed")
					}
					if len(ex.lifecycleCoordinator().Snapshot()) != 0 {
						t.Fatal("blocked execution published")
					}
				} else {
					if err != nil {
						t.Fatal("foreign admission blocked", err)
					}
					freezeCollect(t, stream)
					if local != nil {
						if local.handleCalls.Load() != 1 {
							t.Fatal("allowed local witness missing")
						}
					} else if h.backendN.Load() != 1 {
						t.Fatal("allowed provider witness missing")
					}
				}
			})
		}
	}
}

func TestQualifiedSessionAdmission_ResolveALegUsesFrozenPreparationScope(t *testing.T) {
	for _, automatic := range []bool{false, true} {
		t.Run(map[bool]string{false: "manual", true: "automatic"}[automatic], func(t *testing.T) {
			testQualifiedSessionFrozenScope(t, automatic)
		})
	}
}

func testQualifiedSessionFrozenScope(t *testing.T, automatic bool) {
	q := scope.Qualifier{Tenant: scope.Known("a")}
	for _, owned := range []bool{false, true} {
		h := newFreezeHarness(t, nil)
		tenant := scope.Known("b")
		replacement := q.Tenant
		if owned {
			tenant, replacement = q.Tenant, tenant
		}
		ctx := scope.WithScope(t.Context(), qualifiedSessionView(tenant, scope.Unknown()))
		prep, err := h.ex.PrepareSecureSession(ctx, SecureSessionPrepInput{TraceID: "frozen"})
		if err != nil {
			t.Fatal(err)
		}
		seed, err := h.cont.CreateALeg(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := installQualifiedSessionBlock(h.ex.lifecycleCoordinator(), seed.ALegID, q, automatic); err != nil {
			t.Fatal(err)
		}
		_, _, err = prep.ResolveALeg(scope.WithScope(t.Context(), qualifiedSessionView(replacement, scope.Unknown())), seed.ALegID)
		if errors.Is(err, leglifecycle.ErrSessionBlocked) != owned {
			t.Fatal("caller context replaced frozen trusted scope", owned, err)
		}
		if !owned && err != nil {
			t.Fatal(err)
		}
	}
}
