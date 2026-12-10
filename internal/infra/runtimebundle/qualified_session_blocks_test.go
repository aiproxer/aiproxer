package runtimebundle

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/infra/adminblocks"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

func TestQualifiedSessionMutation_CommitBarrierSelectsOriginalExecutions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Unix(500, 0)
		c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{Now: func() time.Time { return now }})
		q := scope.Qualifier{Tenant: scope.Known("a"), Department: scope.Known("dept")}
		key := leglifecycle.SessionBlockKey{ALegID: "shared", Qualifier: q}
		own := leglifecycle.LiveFacts{Tenant: "a", TenantKnown: true, Department: "dept", DepartmentKnown: true, Credential: "one"}
		foreign := own
		foreign.Tenant = "b"
		foreign.Credential = "foreign"
		sibling := own
		sibling.Department = "sibling"
		sibling.Credential = "sibling"
		unknown := own
		unknown.TenantKnown = false
		unrelated := c.StartObservedALeg("shared", false, foreign)
		defer unrelated.End()
		otherDept := c.StartObservedALeg("shared", false, sibling)
		defer otherDept.End()
		unknownLeg := c.StartObservedALeg("shared", false, unknown)
		defer unknownLeg.End()
		entered, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		resume := func() { once.Do(func() { close(release) }) }
		repo := &identityRepository{put: func(_ context.Context, _ string, rule adminblocks.Rule, _ time.Time) (adminblocks.Snapshot, error) {
			if rule.Key != key.ALegID || rule.Qualifier != q || rule.Reason != "provided" || !rule.ExpiresAt.Equal(now.Add(time.Minute)) {
				return adminblocks.Snapshot{}, fmt.Errorf("lost trusted key or deadline: %+v", rule)
			}
			close(entered)
			<-release
			return adminblocks.Snapshot{Kind: adminblocks.Session, Revision: 1, Rules: []adminblocks.Rule{rule}}, nil
		}}
		host := &Host{process: &ProcessServices{ALegLifecycle: c, AdminBlocks: &adminBlockMutations{repository: repo, scope: "fleet"}}}
		if result, err := host.TerminateSessionQualified(t.Context(), key, "", 0); err != nil || result.Scopes != 0 || repo.writes != 0 {
			t.Fatal("foreign/unknown observations authorized persistence", result, err)
		}
		first := c.StartObservedALeg("shared", false, own)
		defer first.End()
		second := c.StartObservedALeg("shared", false, own)
		defer second.End()
		done := make(chan error, 1)
		exited := make(chan struct{})
		go func() {
			defer close(exited)
			result, err := host.TerminateSessionQualified(t.Context(), key, "raw secret", time.Minute)
			if err == nil && result.Scopes != 3 {
				err = fmt.Errorf("accepted %d executions, want 3", result.Scopes)
			}
			done <- err
		}()
		defer func() { resume(); <-exited }()
		<-entered
		if first.Err() != nil || c.SessionBlockedFor("shared", scope.PrincipalScopeView{TenantID: q.Tenant, DepartmentID: q.Department}) {
			t.Fatal("provisional withdrawal or admission rule")
		}
		late := c.StartObservedALeg("shared", false, own)
		if late == nil {
			t.Fatal("registration held during SQL")
		}
		defer late.End()
		foreignCtx, permit, err := unrelated.BeginBLegLaunch(t.Context(), "foreign-launch")
		if err != nil {
			t.Fatal(err)
		}
		defer permit.Abort()
		resume()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		for _, leg := range []*leglifecycle.ALeg{first, second, late} {
			if !errors.Is(leg.Err(), leglifecycle.ErrOperatorTerminated) {
				t.Fatal("matching registered execution survived commit")
			}
		}
		for _, leg := range []*leglifecycle.ALeg{unrelated, otherDept, unknownLeg} {
			if leg.Err() != nil {
				t.Fatal("foreign/sibling/unknown shared lifecycle canceled")
			}
		}
		if foreignCtx.Err() != nil || c.SessionBlocked("shared") || c.StartObservedALeg("shared", true, own) != nil || repo.reads != 0 {
			t.Fatal("qualified publication lost atomicity or namespace")
		}
		allowed := c.StartObservedALeg("shared", true, sibling)
		if allowed == nil {
			t.Fatal("sibling credential admission refused")
		}
		allowed.End()
	})
}

func TestQualifiedSessionMutation_ReservationsAreFullKeysAndFailureReleasesOnlyItsKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
		a := scope.Qualifier{Tenant: scope.Known("a")}
		b := scope.Qualifier{Tenant: scope.Known("b")}
		key := leglifecycle.SessionBlockKey{ALegID: "shared", Qualifier: a}
		first := c.StartObservedALeg("shared", false, leglifecycle.LiveFacts{Tenant: "a", TenantKnown: true})
		defer first.End()
		foreign := c.StartObservedALeg("shared", false, leglifecycle.LiveFacts{Tenant: "b", TenantKnown: true})
		defer foreign.End()
		entered, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		resume := func() { once.Do(func() { close(release) }) }
		fail := true
		var committedB adminblocks.Rule
		repo := &identityRepository{put: func(_ context.Context, _ string, rule adminblocks.Rule, _ time.Time) (adminblocks.Snapshot, error) {
			if rule.Qualifier == a && fail {
				close(entered)
				<-release
				return adminblocks.Snapshot{}, context.DeadlineExceeded
			}
			if rule.Qualifier == b {
				committedB = rule
				return adminblocks.Snapshot{Kind: adminblocks.Session, Revision: 1, Rules: []adminblocks.Rule{rule}}, nil
			}
			return adminblocks.Snapshot{Kind: adminblocks.Session, Revision: 3, Rules: []adminblocks.Rule{committedB, rule}}, nil
		}, del: func(_ context.Context, _ string, _ adminblocks.Kind, _ string, q scope.Qualifier, _ time.Time) (adminblocks.DeleteResult, error) {
			if q != (scope.Qualifier{}) {
				return adminblocks.DeleteResult{}, errors.New("legacy delete did not select global key")
			}
			return adminblocks.DeleteResult{Snapshot: adminblocks.Snapshot{Kind: adminblocks.Session, Revision: 2, Rules: []adminblocks.Rule{committedB}}}, nil
		}}
		host := &Host{process: &ProcessServices{ALegLifecycle: c, AdminBlocks: &adminBlockMutations{repository: repo, scope: "fleet"}}}
		done, exited := make(chan error, 1), make(chan struct{})
		go func() {
			defer close(exited)
			_, err := host.TerminateSessionQualified(t.Context(), key, "", 0)
			done <- err
		}()
		defer func() { resume(); <-exited }()
		<-entered
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		competing := make(chan error, 1)
		go func() { _, err := host.TerminateSessionQualified(ctx, key, "", 0); competing <- err }()
		synctest.Wait()
		if repo.writes != 1 {
			t.Fatal("same-key operation entered SQL")
		}
		cancel()
		if err := <-competing; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if result, err := host.TerminateSessionQualified(t.Context(), leglifecycle.SessionBlockKey{ALegID: "shared", Qualifier: b}, "", 0); err != nil || result.Scopes != 1 {
			t.Fatal("foreign key serialized behind pending owner", result, err)
		}
		if found, err := host.DeleteSessionBlock(t.Context(), "shared"); err != nil || found {
			t.Fatal("global key serialized or selected qualified rule", found, err)
		}
		if first.Err() != nil || foreign.Err() == nil || len(host.SessionBlocks()) != 1 {
			t.Fatal("overlapping operations lost owner isolation")
		}
		resume()
		if err := <-done; !errors.Is(err, leglifecycle.ErrSessionBlockUnavailable) {
			t.Fatal(err)
		}
		if first.Err() != nil || len(host.SessionBlocks()) != 1 {
			t.Fatal("failed pending commit withdrew work or erased newer foreign rule")
		}
		fail = false
		if result, err := host.TerminateSessionQualified(t.Context(), key, "", 0); err != nil || result.Scopes != 1 || len(host.SessionBlocks()) != 2 {
			t.Fatal("failed reservation not reusable or lost foreign snapshot", result, err)
		}
	})
}

func TestQualifiedSessionMutation_AcceptanceSurvivesNaturalCompletionWithoutLineageDedup(t *testing.T) {
	c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	q := scope.Qualifier{Tenant: scope.Known("a")}
	facts := leglifecycle.LiveFacts{Tenant: "a", TenantKnown: true}
	a := c.StartObservedALeg("shared", false, facts)
	b := c.StartObservedALeg("shared", false, facts)
	foreign := c.StartObservedALeg("shared", false, leglifecycle.LiveFacts{Tenant: "b", TenantKnown: true})
	defer foreign.End()
	repo := &identityRepository{put: func(_ context.Context, _ string, rule adminblocks.Rule, _ time.Time) (adminblocks.Snapshot, error) {
		a.End()
		b.End()
		return adminblocks.Snapshot{Kind: adminblocks.Session, Revision: 1, Rules: []adminblocks.Rule{rule}}, nil
	}}
	host := &Host{process: &ProcessServices{ALegLifecycle: c, AdminBlocks: &adminBlockMutations{repository: repo, scope: "fleet"}}}
	result, err := host.TerminateSessionQualified(t.Context(), leglifecycle.SessionBlockKey{ALegID: "shared", Qualifier: q}, "", 0)
	if err != nil || result.Scopes != 2 || foreign.Err() != nil || repo.writes != 1 {
		t.Fatalf("reserved wrong units: %+v %v", result, err)
	}
}

func TestQualifiedSessionMutation_SQLiteUnknownCommitRefreshReopenAndExactRemoval(t *testing.T) {
	path := filepath.Join(t.TempDir(), "continuity.db")
	ps := adminProcess(t.Context(), t, path, testkit.DiscardLogger())
	if err := ps.AdminBlocks.Close(); err != nil {
		t.Fatal(err)
	}
	binding := &adminBlockMutations{repository: lostBlockAcknowledgement{ps.AdminBlocks.repository}, scope: "fleet", identity: ps.IdentityBlocks, address: ps.IPBlocks, session: ps.ALegLifecycle}
	host := &Host{process: &ProcessServices{ALegLifecycle: ps.ALegLifecycle, AdminBlocks: binding}}
	q := scope.Qualifier{Tenant: scope.Known("a"), Department: scope.Known("dept")}
	own := leglifecycle.LiveFacts{Tenant: "a", TenantKnown: true, Department: "dept", DepartmentKnown: true}
	live := ps.ALegLifecycle.StartObservedALeg("shared", false, own)
	defer live.End()
	key := leglifecycle.SessionBlockKey{ALegID: "shared", Qualifier: q}
	result, err := host.TerminateSessionQualified(t.Context(), key, "secret", time.Minute)
	if !errors.Is(err, leglifecycle.ErrSessionBlockUnavailable) || result.Scopes != 0 || live.Err() != nil || len(host.SessionBlocks()) != 0 {
		t.Fatal("unknown commit canceled or installed provisional snapshot", result, err)
	}
	if err := binding.refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	blocks := host.SessionBlocks()
	if len(blocks) != 1 || blocks[0].Qualifier != q || blocks[0].ExpiresAt == nil || live.Err() != nil || ps.ALegLifecycle.SessionBlocked("shared") {
		t.Fatal("refresh lost ownership/expiry or replayed withdrawal", blocks)
	}
	expired, err := ps.AdminBlocks.repository.Snapshot(t.Context(), "fleet", adminblocks.Session, *blocks[0].ExpiresAt)
	if err != nil || len(expired.Rules) != 0 {
		t.Fatal("original absolute deadline renewed", expired, err)
	}
	second := adminProcess(t.Context(), t, path, testkit.DiscardLogger())
	if !reflect.DeepEqual(blocks, second.ALegLifecycle.SessionBlocks()) {
		t.Fatal("reopen changed ownership or absolute expiry")
	}
	if second.ALegLifecycle.StartObservedALeg("shared", true, own) != nil {
		t.Fatal("reopened rule not enforced")
	}
	foreign := second.ALegLifecycle.StartObservedALeg("shared", false, leglifecycle.LiveFacts{Tenant: "b", TenantKnown: true})
	if foreign == nil {
		t.Fatal("reopen broadened owner")
	}
	defer foreign.End()
	other := &Host{process: second}
	for _, owner := range []scope.Qualifier{{Tenant: scope.Known("b")}, {Tenant: scope.Known("a")}, {}} {
		facts := leglifecycle.LiveFacts{Tenant: owner.Tenant.Value, TenantKnown: owner.Tenant.Known}
		seed := second.ALegLifecycle.StartObservedALeg("shared", true, facts)
		if seed == nil {
			t.Fatal("independent owner already blocked")
		}
		defer seed.End()
		if _, err := other.TerminateSessionQualified(t.Context(), leglifecycle.SessionBlockKey{ALegID: "shared", Qualifier: owner}, "", time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	if len(other.SessionBlocks()) != 4 {
		t.Fatal("Host did not retain all four overlapping owners", other.SessionBlocks())
	}
	// The global operation withdrew its local observations, but exact deletion cannot remove the qualified key.
	if found, err := other.DeleteSessionBlock(t.Context(), "shared"); err != nil || !found {
		t.Fatal(found, err)
	}
	if found, err := other.DeleteSessionBlockQualified(t.Context(), key); err != nil || !found {
		t.Fatal(found, err)
	}
	if found, err := other.DeleteSessionBlockQualified(t.Context(), key); err != nil || found {
		t.Fatal("repeated full-key deletion touched a sibling", found, err)
	}
	if err := binding.refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(host.SessionBlocks(), other.SessionBlocks()) || live.Err() != nil {
		t.Fatal("refresh removal replayed cancellation or diverged")
	}
}

func TestQualifiedSessionMutation_StaleResponsesKeepNewerForeignAndManualGlobalRules(t *testing.T) {
	c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	q := scope.Qualifier{Tenant: scope.Known("a")}
	key := leglifecycle.SessionBlockKey{ALegID: "shared", Qualifier: q}
	current := []leglifecycle.SessionBlock{{ALegID: "shared", Qualifier: q}, {ALegID: "shared", Qualifier: scope.Qualifier{Tenant: scope.Known("b")}}, {ALegID: "manual"}}
	repo := &identityRepository{del: func(_ context.Context, _ string, _ adminblocks.Kind, id string, got scope.Qualifier, _ time.Time) (adminblocks.DeleteResult, error) {
		if id != key.ALegID || got != q {
			return adminblocks.DeleteResult{}, errors.New("lost owned delete key")
		}
		if err := c.ApplySessionSnapshot(3, current); err != nil {
			return adminblocks.DeleteResult{}, err
		}
		return adminblocks.DeleteResult{Found: true, Snapshot: adminblocks.Snapshot{Kind: adminblocks.Session, Revision: 2}}, nil
	}}
	host := &Host{process: &ProcessServices{ALegLifecycle: c, AdminBlocks: &adminBlockMutations{repository: repo, scope: "fleet"}}}
	if found, err := host.DeleteSessionBlockQualified(t.Context(), key); err != nil || !found || len(c.SessionBlocks()) != 3 || !c.SessionBlocked("manual") {
		t.Fatal("stale delete erased latest snapshot", found, err)
	}
	live := c.StartObservedALeg("new", true, leglifecycle.LiveFacts{Tenant: "a", TenantKnown: true})
	defer live.End()
	repo.put = func(_ context.Context, _ string, rule adminblocks.Rule, _ time.Time) (adminblocks.Snapshot, error) {
		return adminblocks.Snapshot{Kind: adminblocks.Session, Revision: 1, Rules: []adminblocks.Rule{rule}}, nil
	}
	if _, err := host.TerminateSessionQualified(t.Context(), leglifecycle.SessionBlockKey{ALegID: "new", Qualifier: q}, "", 0); err != nil || len(c.SessionBlocks()) != 3 {
		t.Fatal("stale put erased newer/foreign/manual snapshot", err)
	}
}
