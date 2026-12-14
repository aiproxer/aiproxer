package runtimebundle

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/core/policy"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	b "github.com/aiproxer/aiproxer/internal/infra/backendoverrides"
	"github.com/aiproxer/aiproxer/internal/infra/db"
	"github.com/aiproxer/aiproxer/internal/infra/runtimehost"
	management "github.com/aiproxer/aiproxer/internal/stdhttp/admin/configreload"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	reload "github.com/aiproxer/aiproxer/pkg/aipsdk/configreload"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/stretchr/testify/require"
)

type scopedBackendFixture struct {
	host   *Host
	state  *backendAdminState
	refuse bool
	audit  bytes.Buffer
}

func newScopedBackendFixture(t *testing.T) *scopedBackendFixture {
	t.Helper()
	return newScopedBackendFixtureMode(t, nil, "")
}

func newScopedBackendFixtureMode(t *testing.T, repo b.Repository, instance string) *scopedBackendFixture {
	t.Helper()
	f := &scopedBackendFixture{}
	log := slog.New(slog.NewTextHandler(&f.audit, nil))
	process := &ProcessServices{sharedMutable: &sharedMutableRuntime{}, Logger: log}
	if repo != nil {
		r, err := newBackendRuntime(t.Context(), repo, &process.sharedMutable.backendAdmin, log, &config.BackendOverridesConfig{Scope: "inference", InstanceID: instance})
		require.NoError(t, err)
		process.backendRuntime = r
		process.closers = []func() error{r.Close}
	}
	manager := runtimehost.NewGuardedManager(4, func(context.Context, runtimehost.PublishedRequestPlane) error {
		if f.refuse {
			return errors.New("test publication refused")
		}
		return nil
	}, backendAdminAcceptance(process))
	f.host = &Host{manager: manager, process: process, logger: log}
	f.state = &process.sharedMutable.backendAdmin
	if process.backendRuntime != nil {
		process.backendRuntime.manager = manager
	}
	t.Cleanup(func() { require.NoError(t, f.host.Close(context.Background())) })
	return f
}

func (f *scopedBackendFixture) publish(t *testing.T, regs ...aipsdk.Registration) *GenerationBundle {
	t.Helper()
	var ids []string
	kinds := make(map[string]string)
	for _, r := range regs {
		if r.Enabled && r.Kind == aipsdk.PluginKindBackend {
			ids = append(ids, r.ID)
			kinds[r.ID] = r.RegistryFactoryKey()
		}
	}
	executor := &runtime.Executor{}
	executor.CandidateHealth = policy.StaticUnhealthy{"a:breaker": {}}
	bundle := newGenerationBundle(generationBundleInput{
		backendIDs: ids, backendKinds: kinds, registrations: regs, executor: executor,
	})
	err := f.host.manager.Publish(f.host.manager.PrepareRequestPlane("scoped-test", bundle))
	if (err != nil) != f.refuse {
		t.Fatalf("publish: %v", err)
	}
	return bundle
}

func scopedBackend(id, kind string) aipsdk.Registration {
	return aipsdk.Registration{ID: id, FactoryKind: kind, Kind: aipsdk.PluginKindBackend, Enabled: true}
}

func (f *scopedBackendFixture) set(t *testing.T, rule management.BackendExclusionRule, disabled bool) management.BackendExclusionList {
	t.Helper()
	list, found, err := f.host.SetBackendExclusion(t.Context(), rule, disabled, "bearer")
	wantDurability := "process-local"
	if f.host.process.backendRuntime != nil {
		wantDurability = "durable"
	}
	if err != nil || !found || list.Durability != wantDurability || list.Rules == nil {
		t.Fatalf("set %+v disabled=%v: list=%+v found=%v err=%v", rule, disabled, list, found, err)
	}
	fresh, err := f.host.BackendExclusions(t.Context())
	if err != nil || !reflect.DeepEqual(list, fresh) {
		t.Fatalf("mutation snapshot %+v differs from list %+v: %v", list, fresh, err)
	}
	return list
}

func TestBackendAdmin_AutomaticPreparation(t *testing.T) {
	t.Parallel()
	deadline := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	t.Run("complete-validation", func(t *testing.T) {
		for _, bad := range []routing.AutomaticBackendExclusion{
			{ExpiresAt: deadline},
			{Backend: "a"},
			{Backend: strings.Repeat("a", 257), ExpiresAt: deadline},
			{Backend: "bad\n", ExpiresAt: deadline},
			{Backend: "\xff", ExpiresAt: deadline},
			{Backend: "Bearer token", ExpiresAt: deadline},
		} {
			_, err := prepareAutomaticBackendExclusions([]routing.AutomaticBackendExclusion{{Backend: "a", ExpiresAt: deadline}, bad})
			require.ErrorIs(t, err, routing.ErrInvalidAutomaticBackend)
		}
	})
	t.Run("capacity-and-immutable-maximum", func(t *testing.T) {
		rules := make([]routing.AutomaticBackendExclusion, 256)
		for i := range rules {
			rules[i] = routing.AutomaticBackendExclusion{Backend: fmt.Sprint(i), ExpiresAt: deadline}
		}
		rules = append(rules, routing.AutomaticBackendExclusion{Backend: "0", ExpiresAt: deadline.Add(time.Hour)}, routing.AutomaticBackendExclusion{Backend: "0", ExpiresAt: deadline.Add(-time.Hour)})
		prepared, err := routing.PrepareAutomaticBackendExclusions(rules)
		require.NoError(t, err)
		rules[0].Backend = "mutated"
		rules[256].ExpiresAt = deadline
		got := prepared.Deadlines()
		require.Len(t, got, 256)
		require.Equal(t, deadline.Add(time.Hour), got["0"])
		delete(got, "0")
		require.Equal(t, deadline.Add(time.Hour), prepared.Deadlines()["0"])
		rules[0].Backend = "0"
		_, err = routing.PrepareAutomaticBackendExclusions(append(rules, routing.AutomaticBackendExclusion{Backend: "overflow", ExpiresAt: deadline}))
		require.ErrorIs(t, err, routing.ErrAutomaticBackendsFull)
		boundary, err := routing.PrepareAutomaticBackendExclusions([]routing.AutomaticBackendExclusion{{Backend: strings.Repeat("b", 256), ExpiresAt: deadline}, {Backend: "A/exact:id", ExpiresAt: deadline}})
		require.NoError(t, err)
		require.Len(t, boundary.Deadlines(), 2)
	})
}

func TestBackendAdmin_AutomaticManualComposition(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newScopedBackendFixture(t)
		bundle := publishSynced(t, f, scopedBackend("a", "factory"), scopedBackend("b", "factory"), scopedBackend("c", "other"))
		deadline := time.Now().Add(time.Hour)
		prepared, err := routing.PrepareAutomaticBackendExclusions([]routing.AutomaticBackendExclusion{{Backend: "a", ExpiresAt: deadline}, {Backend: "b", ExpiresAt: deadline}})
		require.NoError(t, err)
		found, err := f.host.SetBackendDisabled(t.Context(), "a", true, "manual-before", "test")
		require.NoError(t, err)
		require.True(t, found)
		f.state.installAutomatic(prepared)
		found, err = f.host.SetBackendDisabled(t.Context(), "b", false, "", "test")
		require.NoError(t, err)
		require.True(t, found)
		require.True(t, f.state.exclusions(bundle.execution.backendKinds).Excludes("b", "m"), "manual enable cannot erase automatic")
		found, err = f.host.SetBackendDisabled(t.Context(), "c", true, "manual-after", "test")
		require.NoError(t, err)
		require.True(t, found)
		pair := management.BackendExclusionRule{Backend: "a", Model: "m", Reason: "scoped"}
		f.set(t, pair, true)
		rows, err := f.host.BackendStates(t.Context())
		require.NoError(t, err)
		require.Equal(t, "disabled", rows[0].AdminState)
		require.Equal(t, "manual-before", rows[0].Reason)
		require.Equal(t, []string{"a:breaker"}, rows[0].BreakerExcluded)
		require.True(t, rows[0].PolicyExcluded)
		require.Equal(t, &deadline, rows[0].PolicyExpiresAt)
		require.Equal(t, "enabled", rows[1].AdminState)
		require.Empty(t, rows[1].Reason)
		require.True(t, rows[1].PolicyExcluded)
		require.False(t, rows[2].PolicyExcluded)
		f.state.installAutomatic(routing.PreparedBackendExclusions{})
		current := f.state.exclusions(bundle.execution.backendKinds)
		require.True(t, current.Excludes("a", "other"))
		require.True(t, current.Excludes("c", "m"))
		require.False(t, current.Excludes("b", "m"))
		f.state.installAutomatic(prepared)
		found, err = f.host.SetBackendDisabled(t.Context(), "a", false, "", "test")
		require.NoError(t, err)
		require.True(t, found)
		<-time.NewTimer(time.Hour).C
		current = f.state.exclusions(bundle.execution.backendKinds)
		require.True(t, current.Excludes("a", "m"), "exact automatic expiry cannot erase scoped manual")
		require.False(t, current.Excludes("a", "other"))
		require.False(t, current.Excludes("b", "m"), "automatic deadline is end-exclusive")
		require.True(t, current.Excludes("c", "m"))
		rows, err = f.host.BackendStates(t.Context())
		require.NoError(t, err)
		require.False(t, rows[0].PolicyExcluded)
		require.Nil(t, rows[0].PolicyExpiresAt)
		view, err := f.host.BackendPolicyExclusions(t.Context())
		require.NoError(t, err)
		require.Empty(t, view)
		list, err := f.host.BackendExclusions(t.Context())
		require.NoError(t, err)
		require.Equal(t, []management.BackendExclusionRule{pair}, list.Rules)
	})
}

func TestBackendAdmin_AutomaticPublicationAndRefresh(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newScopedBackendFixture(t)
		old := publishSynced(t, f, scopedBackend("a", "old-kind"))
		lease, ok := f.host.manager.Acquire()
		require.True(t, ok)
		defer lease.Release()
		deadline := time.Now().Add(time.Hour)
		prepared, err := routing.PrepareAutomaticBackendExclusions([]routing.AutomaticBackendExclusion{{Backend: "a", ExpiresAt: deadline}, {Backend: "future", ExpiresAt: deadline}})
		require.NoError(t, err)
		f.state.installAutomatic(prepared)
		assertView := func(a, future bool) {
			t.Helper()
			view, err := f.host.BackendPolicyExclusions(t.Context())
			require.NoError(t, err)
			require.Equal(t, []management.BackendPolicyExclusion{{ID: "a", ExpiresAt: deadline, Present: a}, {ID: "future", ExpiresAt: deadline, Present: future}}, view)
			view[0].ID = "caller-mutated"
		}
		assertView(true, false)
		require.Empty(t, f.state.Incarnations, "local presence must not be inferred from durable incarnations")
		f.set(t, management.BackendExclusionRule{Backend: "a", Model: "m"}, true)
		f.refuse = true
		publishSynced(t, f, scopedBackend("future", "new-kind"))
		assertView(true, false)
		require.True(t, f.state.exclusions(old.execution.backendKinds).Excludes("a", "other"))
		f.refuse = false
		removed := publishSynced(t, f)
		assertView(false, false)
		require.False(t, f.state.exclusions(removed.execution.backendKinds).Excludes("a", "m"), "absent declarative ID cannot be projected as present")
		require.True(t, f.state.exclusions(old.execution.backendKinds).Excludes("a", "other"), "retained caller uses its own immutable mapping")
		current := publishSynced(t, f, scopedBackend("a", "new-kind"), scopedBackend("future", "other"), scopedBackend("A", "other"))
		assertView(true, true)
		require.False(t, f.state.exclusions(current.execution.backendKinds).Excludes("A", "m"), "backend IDs are exact, not folded")
		require.True(t, f.state.exclusions(current.execution.backendKinds).Excludes("a", "other"))
		list, err := f.host.BackendExclusions(t.Context())
		require.NoError(t, err)
		require.Empty(t, list.Rules, "manual removed backend rule must not resurrect")
		fence := b.InventoryFence{Scope: "durable", Instance: "slot", WriterEpoch: 1, InventoryRevision: 2}
		manual := b.Snapshot{Fence: fence, Revision: 5, Incarnations: map[string]int64{"a": 3}, Disabled: map[string]string{"a": "refreshed"}}
		f.state.installBackendProjection(manual)()
		assertView(true, true)
		for _, stale := range []b.Snapshot{
			{Fence: b.InventoryFence{Scope: "foreign"}, Revision: 100, Incarnations: manual.Incarnations},
			{Fence: fence, Revision: 100, Incarnations: map[string]int64{"a": 1}},
			{Fence: fence, Revision: 5, Incarnations: manual.Incarnations},
		} {
			f.state.applyBackendProjection(stale)
			require.Equal(t, "refreshed", f.state.Disabled["a"])
		}
		f.state.applyBackendProjection(b.Snapshot{Fence: fence, Revision: 6, Incarnations: manual.Incarnations})
		require.Empty(t, f.state.Disabled)
		require.Equal(t, int64(6), f.state.Revision)
		require.True(t, f.state.exclusions(current.execution.backendKinds).Excludes("a", "m"), "newer manual enable cannot clear automatic")
		assertView(true, true)
		f.state.installAutomatic(routing.PreparedBackendExclusions{})
		require.False(t, f.state.exclusions(current.execution.backendKinds).Excludes("a", "m"))
		require.Equal(t, int64(6), f.state.Revision)
		f.state.installAutomatic(prepared)
		assertView(true, true)
	})
}

func TestBackendAdmin_AutomaticUnknownPublication(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newScopedBackendFixture(t)
		delegate := backendAdminAcceptance(f.host.process)
		var unknown bool
		var pending runtimehost.PublicationReceipt
		f.host.manager = runtimehost.NewGuardedManager(4, nil, diagnosticAcceptanceProbe{
			accept: func(ctx context.Context, req runtimehost.PublicationRequest) (runtimehost.PublicationReceipt, error) {
				receipt, err := delegate.Accept(ctx, req)
				if unknown {
					pending = receipt
					receipt.Outcome = runtimehost.PublicationUnknown
				}
				return receipt, err
			},
			resolve: func(context.Context, string) (runtimehost.PublicationReceipt, error) { return pending, nil },
		})
		old := publishSynced(t, f, scopedBackend("a", "factory"))
		prepared, err := routing.PrepareAutomaticBackendExclusions([]routing.AutomaticBackendExclusion{{Backend: "a", ExpiresAt: time.Now().Add(time.Hour)}, {Backend: "future", ExpiresAt: time.Now().Add(time.Hour)}})
		require.NoError(t, err)
		f.state.installAutomatic(prepared)
		prior := f.host.manager.Active()
		unknown = true
		next := newGenerationBundle(generationBundleInput{backendIDs: []string{"future"}, backendKinds: map[string]string{"future": "factory"}})
		candidate := f.host.manager.PrepareRequestPlane("unknown", next)
		require.ErrorIs(t, f.host.manager.Publish(candidate), runtimehost.ErrPublicationUnknown)
		require.Same(t, prior, f.host.manager.Active())
		require.True(t, f.state.exclusions(old.execution.backendKinds).Excludes("a", "m"))
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		view, err := f.host.BackendPolicyExclusions(ctx)
		require.ErrorIs(t, err, context.DeadlineExceeded, "unresolved publication retains the existing admission gate")
		require.Empty(t, view, "unknown candidate must not be reported as accepted inventory")
		require.NoError(t, f.host.manager.ResolvePublication(t.Context()))
		view, err = f.host.BackendPolicyExclusions(t.Context())
		require.NoError(t, err)
		require.Len(t, view, 2)
		require.False(t, view[0].Present)
		require.True(t, view[1].Present)
		require.True(t, f.state.exclusions(next.execution.backendKinds).Excludes("future", "m"))
		require.False(t, f.state.exclusions(next.execution.backendKinds).Excludes("a", "m"))
		require.Len(t, f.state.automatic, 2, "resolution must not prune declarative intent")
	})
}

func TestBackendAdmin_AutomaticPlannerFinalOpenAndDrain(t *testing.T) {
	t.Parallel()
	f := newScopedBackendFixture(t)
	bundle := f.publish(t, scopedBackend("stub", "fake"))
	ex := testkit.NewStubExecutor(t, aipapi.NewBackendCaps(aipapi.CapabilityStreaming), "held-stream", nil)
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	ex.ALegLifecycle = coord
	ex.AdminExclusions = func() routing.AdminExclusions { return f.state.exclusions(bundle.execution.backendKinds) }
	breaker := policy.NewCircuitBreakerPolicy(policy.NewCircuitBreakerState(policy.CircuitBreakerStateOptions{}), policy.CircuitBreakerOptions{FailureThreshold: 1, OpenDuration: time.Hour})
	ex.CandidateHealth = breaker
	var opens atomic.Int32
	be := ex.Backends["stub"]
	open := be.Open
	be.Open = func(ctx context.Context, call aipapi.Call, candidate routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
		opens.Add(1)
		return open(ctx, call, candidate)
	}
	ex.Backends["stub"] = be
	call := func() *aipapi.Call {
		return &aipapi.Call{Route: aipapi.RouteIntent{Selector: "stub:m"}, Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}}}}}
	}
	held, err := ex.Execute(t.Context(), call())
	require.NoError(t, err)
	require.NotNil(t, held)
	defer func() { require.NoError(t, held.Close()) }()
	live := coord.Snapshot()
	require.Len(t, live, 1)
	require.Len(t, live[0].BLegs, 1)
	require.Equal(t, "bridged", live[0].BLegs[0].State)
	prepared, err := routing.PrepareAutomaticBackendExclusions([]routing.AutomaticBackendExclusion{{Backend: "stub", ExpiresAt: time.Now().Add(time.Hour)}})
	require.NoError(t, err)
	f.state.installAutomatic(prepared)
	var hookCalls atomic.Int32
	boundary := admissionBoundaryProbe{requestHook: func(*aipapi.Call) {
		hookCalls.Add(1)
		f.state.installAutomatic(prepared)
	}}
	ex.Bus = hooks.New(hooks.Config{RequestPartHooks: []sdkhooks.RequestPartHook{boundary}})
	denied, err := ex.Execute(t.Context(), call())
	if denied != nil {
		_ = denied.Close()
	}
	require.ErrorIs(t, err, routing.ErrNoEligibleCandidate)
	require.Nil(t, denied)
	require.Zero(t, hookCalls.Load(), "planner must reject before request hook")
	require.Equal(t, int32(1), opens.Load())
	require.Equal(t, live, coord.Snapshot(), "automatic exclusion must not withdraw accepted bridge")
	f.state.installAutomatic(routing.PreparedBackendExclusions{})
	denied, err = ex.Execute(t.Context(), call())
	if denied != nil {
		_ = denied.Close()
	}
	require.ErrorIs(t, err, routing.ErrNoEligibleCandidate)
	require.Nil(t, denied)
	require.Equal(t, int32(1), hookCalls.Load(), "hook must install after eligible planning")
	require.Equal(t, int32(1), opens.Load(), "final provider-open check must prevent I/O after hook")
	require.Empty(t, breaker.UnhealthyCandidateKeys())
	collected, err := aipapi.Collect(t.Context(), held)
	require.NoError(t, err)
	require.True(t, collected.FinishReceived)
	require.Equal(t, "held-stream", collected.Text.String())
	ex.Bus = hooks.New(hooks.Config{})
	f.state.installAutomatic(routing.PreparedBackendExclusions{})
	resumed, err := ex.Execute(t.Context(), call())
	require.NoError(t, err)
	require.NotNil(t, resumed)
	defer func() { require.NoError(t, resumed.Close()) }()
	collected, err = aipapi.Collect(t.Context(), resumed)
	require.NoError(t, err)
	require.True(t, collected.FinishReceived)
	require.Equal(t, int32(2), opens.Load())
}

func TestBackendRuntime_AutomaticDurableRefresh(t *testing.T) {
	t.Parallel()
	repository := backendTestStore(t)
	a := newScopedBackendFixtureMode(t, repository, "automatic-a")
	other := newScopedBackendFixtureMode(t, repository, "automatic-b")
	regs := []aipsdk.Registration{scopedBackend("a", "factory"), scopedBackend("b", "other")}
	bundle := a.publish(t, regs...)
	other.publish(t, regs...)
	found, err := a.host.SetBackendDisabled(t.Context(), "a", true, "manual", "test")
	require.NoError(t, err)
	require.True(t, found)
	prepared, err := routing.PrepareAutomaticBackendExclusions([]routing.AutomaticBackendExclusion{{Backend: "a", ExpiresAt: time.Now().Add(time.Hour)}})
	require.NoError(t, err)
	a.state.installAutomatic(prepared)
	a.state.mu.RLock()
	before := a.state.Revision
	a.state.mu.RUnlock()
	found, err = other.host.SetBackendDisabled(t.Context(), "a", false, "", "test")
	require.NoError(t, err)
	require.True(t, found)
	require.NoError(t, a.host.process.backendRuntime.poll(t.Context()))
	a.state.mu.RLock()
	revision, disabled := a.state.Revision, len(a.state.Disabled)
	a.state.mu.RUnlock()
	require.Greater(t, revision, before)
	require.Zero(t, disabled)
	require.True(t, a.state.exclusions(bundle.execution.backendKinds).Excludes("a", "m"))
	pair := management.BackendExclusionRule{Backend: "a", Model: "m"}
	a.set(t, pair, true)
	a.state.installAutomatic(routing.PreparedBackendExclusions{})
	require.True(t, a.state.exclusions(bundle.execution.backendKinds).Excludes("a", "m"))
	require.False(t, a.state.exclusions(bundle.execution.backendKinds).Excludes("a", "other"))
	a.state.installAutomatic(prepared)
	require.NoError(t, a.host.Close(t.Context()))
	restarted := newScopedBackendFixtureMode(t, repository, "automatic-a")
	reopened := restarted.publish(t, regs...)
	require.True(t, restarted.state.exclusions(reopened.execution.backendKinds).Excludes("a", "m"))
	require.False(t, restarted.state.exclusions(reopened.execution.backendKinds).Excludes("a", "other"), "restart does not retain automatic contributions")
}

func TestBackendAdmin_ScopedLayers(t *testing.T) {
	t.Parallel()
	f := newScopedBackendFixture(t)
	bundle := f.publish(t, scopedBackend("a", "factory"), scopedBackend("b", "factory"), scopedBackend("c", "other"))
	pair := management.BackendExclusionRule{Backend: "a", Model: "logical", Reason: "maintenance-note"}
	kind := management.BackendExclusionRule{FactoryKind: "factory"}
	f.set(t, kind, true)
	list := f.set(t, pair, true)
	want := []management.BackendExclusionRule{pair, kind}
	if !reflect.DeepEqual(list.Rules, want) {
		t.Fatalf("sorted rules = %+v, want %+v", list.Rules, want)
	}
	if found, err := f.host.SetBackendDisabled(t.Context(), "a", true, "instance", "bearer"); !found || err != nil {
		t.Fatalf("instance disable: found=%v err=%v", found, err)
	}
	f.set(t, management.BackendExclusionRule{Backend: "a", Model: "logical"}, false)
	if !f.state.exclusions(bundle.execution.backendKinds).Excludes("b", "logical") {
		t.Fatal("model enable cleared independent factory policy")
	}
	f.set(t, pair, true)
	f.set(t, kind, false)
	snapshot := f.state.exclusions(bundle.execution.backendKinds)
	if !snapshot.Excludes("a", "other") || snapshot.Excludes("b", "logical") || snapshot.Excludes("c", "logical") {
		t.Fatalf("instance/factory layering = %+v", snapshot)
	}
	if found, err := f.host.SetBackendDisabled(t.Context(), "a", false, "", "bearer"); !found || err != nil {
		t.Fatalf("instance enable: found=%v err=%v", found, err)
	}
	snapshot = f.state.exclusions(bundle.execution.backendKinds)
	timeout := time.Second
	primary := routing.Primary{Backend: "a", Model: "logical", NativeModel: "wire", Params: url.Values{"temperature": {"0.7"}}, TTFTTimeout: &timeout}
	if !snapshot.Excludes(primary.Backend, primary.Model) || snapshot.Excludes("a", primary.WireModel()) || snapshot.Excludes("a", "logical?temperature=0.7") || snapshot.Excludes("a", "other") || snapshot.Excludes("b", "logical") {
		t.Fatalf("logical identity was confused with route/native keys: %+v", snapshot)
	}
	rows, err := f.host.BackendStates(t.Context())
	if err != nil || rows[0].AdminState != "enabled" || !reflect.DeepEqual(rows[0].BreakerExcluded, []string{"a:breaker"}) {
		t.Fatalf("scopes changed instance/breaker list: %+v %v", rows, err)
	}
	list.Rules[0].Reason = "caller-mutated"
	snapshot.BackendModels[routing.BackendModel{Backend: "b", Model: "logical"}] = struct{}{}
	snapshot.Backends["c"] = struct{}{}
	fresh, err := f.host.BackendExclusions(t.Context())
	if err != nil || len(fresh.Rules) != 1 || fresh.Rules[0] != pair || f.state.exclusions(bundle.execution.backendKinds).Excludes("c", "logical") {
		t.Fatalf("snapshot aliases owner: %+v %v", fresh, err)
	}
	f.set(t, management.BackendExclusionRule{Backend: "a", Model: "logical"}, false)
	if !snapshot.Excludes("a", "logical") || f.state.exclusions(bundle.execution.backendKinds).Excludes("a", "logical") {
		t.Fatal("snapshot was not coherent and independently owned")
	}
	if strings.Contains(f.audit.String(), "maintenance-note") || !strings.Contains(f.audit.String(), "admin_backend_exclusion") || !strings.Contains(f.audit.String(), "auth_mode=bearer") {
		t.Fatalf("unsafe or missing audit: %s", f.audit.String())
	}
}

func TestBackendAdmin_ScopedTargetsAndValidation(t *testing.T) {
	t.Parallel()
	f := newScopedBackendFixture(t)
	f.publish(t, scopedBackend("a", "configured"), scopedBackend("fallback", ""),
		aipsdk.Registration{ID: "front", Kind: aipsdk.PluginKindFrontend, FactoryKind: "front-kind", Enabled: true},
		aipsdk.Registration{ID: "feature", Kind: aipsdk.PluginKindFeature, FactoryKind: "feature-kind", Enabled: true},
		aipsdk.Registration{ID: "off", Kind: aipsdk.PluginKindBackend, FactoryKind: "off-kind"})
	for _, rule := range []management.BackendExclusionRule{
		{Backend: "missing", Model: "logical"},
		{FactoryKind: "missing"},
		{FactoryKind: "front-kind"},
		{FactoryKind: "feature-kind"},
		{FactoryKind: "off-kind"},
		{FactoryKind: "a"},
	} {
		for _, disabled := range []bool{false, true} {
			_, found, err := f.host.SetBackendExclusion(t.Context(), rule, disabled, "bearer")
			if err != nil || found {
				t.Fatalf("unknown target %+v disabled=%v: found=%v err=%v", rule, disabled, found, err)
			}
		}
	}
	f.set(t, management.BackendExclusionRule{Backend: "a", Model: "not-catalogued"}, false)
	f.set(t, management.BackendExclusionRule{FactoryKind: "configured"}, false)
	f.set(t, management.BackendExclusionRule{FactoryKind: "fallback"}, true)
	snapshot := f.state.exclusions(map[string]string{"fallback": "fallback", "a": "configured"})
	if !snapshot.Excludes("fallback", "m") || snapshot.Excludes("a", "m") {
		t.Fatalf("factory ID fallback changed exact kind scope: %+v", snapshot)
	}
	f.set(t, management.BackendExclusionRule{Backend: "a", Model: strings.Repeat("m", 512), Reason: strings.Repeat("r", 256)}, true)
	f.set(t, management.BackendExclusionRule{Backend: "a", Model: "literal:with?parameters=not-a-selector"}, true)
	before, err := f.host.BackendExclusions(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, rule := range []management.BackendExclusionRule{
		{},
		{Backend: "a"},
		{Model: "m"},
		{Backend: "a", Model: "m", FactoryKind: "configured"},
		{Backend: strings.Repeat("b", 257), Model: "m"},
		{FactoryKind: strings.Repeat("k", 257)},
		{Backend: "a", Model: strings.Repeat("m", 513)},
		{Backend: "a", Model: strings.Repeat("é", 257)},
		{Backend: "a\n", Model: "m"},
		{FactoryKind: "bad\x00"},
		{Backend: "a", Model: "bad\t"},
		{Backend: "a", Model: "Bearer token"},
		{Backend: "a", Model: "\xff"},
		{Backend: "a", Model: "m", Reason: strings.Repeat("r", 257)},
		{Backend: "a", Model: "m", Reason: "bad\n"},
		{Backend: "a", Model: "m", Reason: "api_key=secret"},
	} {
		if _, _, err := f.host.SetBackendExclusion(t.Context(), rule, true, "bearer"); !errors.Is(err, management.ErrInvalidBackendExclusion) {
			t.Fatalf("invalid target %+v: %v", rule, err)
		}
	}
	if _, _, err := f.host.SetBackendExclusion(t.Context(), management.BackendExclusionRule{FactoryKind: "fallback", Reason: "forbidden"}, false, "bearer"); !errors.Is(err, management.ErrInvalidBackendExclusion) {
		t.Fatalf("enable accepted reason: %v", err)
	}
	after, err := f.host.BackendExclusions(t.Context())
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("invalid mutation changed state: before=%+v after=%+v err=%v", before, after, err)
	}
	if strings.Contains(f.audit.String(), "secret") || strings.Contains(f.audit.String(), "Bearer token") {
		t.Fatal("rejected target/reason leaked into audit")
	}
	boundary := newScopedBackendFixture(t)
	boundary.publish(t, scopedBackend(strings.Repeat("b", 256), strings.Repeat("k", 256)))
	boundary.set(t, management.BackendExclusionRule{FactoryKind: strings.Repeat("k", 256)}, true)
	boundary.set(t, management.BackendExclusionRule{Backend: strings.Repeat("b", 256), Model: "m"}, true)
}

func TestBackendAdmin_ScopedCapacity(t *testing.T) {
	if testing.Short() {
		t.Skip("skipped in short mode (slow); run without -short for full coverage")
	}
	t.Parallel()
	f := newScopedBackendFixture(t)
	bundle := f.publish(t, scopedBackend("a", "factory"), scopedBackend("b", "other"))
	prepared, err := routing.PrepareAutomaticBackendExclusions([]routing.AutomaticBackendExclusion{{Backend: "b", ExpiresAt: time.Now().Add(time.Hour)}})
	require.NoError(t, err)
	f.state.installAutomatic(prepared)
	f.set(t, management.BackendExclusionRule{FactoryKind: "factory"}, true)
	for i := range 4095 {
		_, found, err := f.host.SetBackendExclusion(t.Context(), management.BackendExclusionRule{Backend: "a", Model: fmt.Sprint(i)}, true, "bearer")
		if !found || err != nil {
			t.Fatalf("install %d: found=%v err=%v", i, found, err)
		}
	}
	before, err := f.host.BackendExclusions(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	require.Len(t, before.Rules, 4096, "automatic exclusions cannot spend manual scoped capacity")
	require.True(t, f.state.exclusions(bundle.execution.backendKinds).Excludes("b", "m"))
	for _, rule := range []management.BackendExclusionRule{{Backend: "a", Model: "overflow"}, {FactoryKind: "other"}} {
		if _, _, err := f.host.SetBackendExclusion(t.Context(), rule, true, "bearer"); !errors.Is(err, management.ErrBackendExclusionsFull) {
			t.Fatalf("combined capacity accepted %+v: %v", rule, err)
		}
	}
	after, err := f.host.BackendExclusions(t.Context())
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("capacity rejection evicted or changed accepted rules")
	}
	list := f.set(t, management.BackendExclusionRule{Backend: "a", Model: "0", Reason: "replacement"}, true)
	if len(list.Rules) != 4096 || list.Rules[0].Reason != "replacement" {
		t.Fatalf("replacement at capacity: len=%d first=%+v", len(list.Rules), list.Rules[0])
	}
	f.set(t, management.BackendExclusionRule{FactoryKind: "factory", Reason: "replacement"}, true)
	f.set(t, management.BackendExclusionRule{Backend: "a", Model: "never-disabled"}, false)
	f.set(t, management.BackendExclusionRule{FactoryKind: "factory"}, false)
	list = f.set(t, management.BackendExclusionRule{FactoryKind: "other"}, true)
	if len(list.Rules) != 4096 {
		t.Fatalf("capacity slot not reused: %d", len(list.Rules))
	}
}

func TestBackendAdmin_ScopedPublication(t *testing.T) {
	t.Parallel()
	synctest.Test(t, testBackendAdminScopedPublication)
}

// publishSynced publishes one generation inside the synctest bubble and waits
// for the manager's async post-publish retirement of the replaced generation
// to finish before the next publication. The old-generation lease stays
// pinned, so only unpinned predecessors can close; the wait merely lets their
// already-scheduled closes run and free the finite retained-generation
// budget. No sleeps, no budget change, no assertion change.
func publishSynced(t *testing.T, f *scopedBackendFixture, regs ...aipsdk.Registration) *GenerationBundle {
	t.Helper()
	bundle := f.publish(t, regs...)
	synctest.Wait()
	return bundle
}

func testBackendAdminScopedPublication(t *testing.T) {
	f := newScopedBackendFixture(t)
	old := publishSynced(t, f, scopedBackend("a", "old-kind"))
	lease, ok := f.host.manager.Acquire()
	if !ok {
		t.Fatal("no active plane")
	}
	defer lease.Release()
	f.set(t, management.BackendExclusionRule{Backend: "a", Model: "logical"}, true)
	f.set(t, management.BackendExclusionRule{FactoryKind: "old-kind"}, true)
	if found, err := f.host.SetBackendDisabled(t.Context(), "a", true, "", "bearer"); !found || err != nil {
		t.Fatalf("instance disable: %v %v", found, err)
	}
	f.refuse = true
	publishSynced(t, f)
	retained, err := f.host.BackendExclusions(t.Context())
	if err != nil || len(retained.Rules) != 2 || !f.state.exclusions(old.execution.backendKinds).Excludes("a", "other") {
		t.Fatalf("rejected generation changed rules: %+v %v", retained, err)
	}
	f.refuse = false
	current := publishSynced(t, f, scopedBackend("a", "new-kind"))
	if found, err := f.host.SetBackendDisabled(t.Context(), "a", false, "", "bearer"); !found || err != nil {
		t.Fatalf("instance enable: %v %v", found, err)
	}
	pinned, ok := lease.RequestPlane().(*GenerationBundle)
	if !ok {
		t.Fatal("admitted plane is not a generation bundle")
	}
	if !f.state.exclusions(pinned.execution.backendKinds).Excludes("a", "other") || f.state.exclusions(current.execution.backendKinds).Excludes("a", "other") || !f.state.exclusions(current.execution.backendKinds).Excludes("a", "logical") {
		t.Fatal("projection did not use each admitted generation's frozen mapping or lost model rule")
	}
	regs := old.Registrations()
	regs[0].FactoryKind = "caller-mutated"
	if !f.state.exclusions(pinned.execution.backendKinds).Excludes("a", "other") || f.state.exclusions(current.execution.backendKinds).Excludes("a", "other") {
		t.Fatal("returned registrations rebound a published generation")
	}
	if found, err := f.host.SetBackendDisabled(t.Context(), "a", true, "", "bearer"); !found || err != nil {
		t.Fatalf("instance disable before removal: %v %v", found, err)
	}
	publishSynced(t, f)
	list, err := f.host.BackendExclusions(t.Context())
	if err != nil || len(list.Rules) != 1 || list.Rules[0].FactoryKind != "old-kind" {
		t.Fatalf("backend removal did not clear only model scope: %+v %v", list, err)
	}
	if _, found, err := f.host.SetBackendExclusion(t.Context(), management.BackendExclusionRule{FactoryKind: "old-kind"}, true, "bearer"); found || err != nil {
		t.Fatalf("disable requires a current configured member: found=%v err=%v", found, err)
	}
	f.set(t, management.BackendExclusionRule{FactoryKind: "old-kind"}, false)
	if f.state.exclusions(pinned.execution.backendKinds).Excludes("a", "other") {
		t.Fatal("absent factory enable did not clear retained rule")
	}
	publishSynced(t, f, scopedBackend("a", "old-kind"))
	f.set(t, management.BackendExclusionRule{FactoryKind: "old-kind"}, true)
	publishSynced(t, f)
	readded := publishSynced(t, f, scopedBackend("a", "old-kind"), scopedBackend("new-member", "old-kind"))
	snapshot := f.state.exclusions(readded.execution.backendKinds)
	rows, err := f.host.BackendStates(t.Context())
	if err != nil || rows[0].AdminState != "enabled" || !snapshot.Excludes("a", "logical") || !snapshot.Excludes("new-member", "m") {
		t.Fatalf("re-add changed instance/factory lifetime: %+v %+v %v", snapshot, rows, err)
	}
	f.set(t, management.BackendExclusionRule{FactoryKind: "old-kind"}, false)
	if f.state.exclusions(readded.execution.backendKinds).Excludes("a", "logical") {
		t.Fatal("removed model rule resurrected")
	}
	f.set(t, management.BackendExclusionRule{FactoryKind: "old-kind"}, false)
}

func TestBackendAdmin_ScopedRemovalSerializesWithoutOptionalCheck(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newScopedBackendFixture(t)
		f.host.manager = runtimehost.NewGuardedManager(4, nil, backendAdminAcceptance(f.host.process))
		f.publish(t, scopedBackend("a", "factory"))
		first := f.host.manager.Active()
		entered, resume := make(chan struct{}), make(chan struct{})
		f.host.manager.SetAfterRetainHook(func(*runtimehost.Generation) {
			close(entered)
			<-resume
		})
		mutated := make(chan error, 1)
		go func() {
			list, found, err := f.host.SetBackendExclusion(t.Context(), management.BackendExclusionRule{Backend: "a", Model: "logical"}, true, "bearer")
			if err == nil && (!found || len(list.Rules) != 1) {
				err = fmt.Errorf("mutation did not install the validated model rule: found=%v list=%+v", found, list)
			}
			mutated <- err
		}()
		<-entered
		removed := make(chan error, 1)
		candidate := f.host.manager.PrepareRequestPlane("remove", newGenerationBundle(generationBundleInput{}))
		go func() { removed <- f.host.manager.PublishContext(t.Context(), candidate) }()
		synctest.Wait()
		if f.host.manager.Active() != first {
			t.Error("backend removal published while the scoped Host admission held the gate")
		}
		f.host.manager.SetAfterRetainHook(nil)
		close(resume)
		if err := <-mutated; err != nil {
			t.Fatalf("scoped mutation: %v", err)
		}
		if err := <-removed; err != nil {
			t.Fatalf("backend removal: %v", err)
		}
		list, err := f.host.BackendExclusions(t.Context())
		if err != nil || len(list.Rules) != 0 {
			t.Fatalf("successful removal retained a model rule: %+v %v", list, err)
		}
		readded := f.publish(t, scopedBackend("a", "factory"))
		list, err = f.host.BackendExclusions(t.Context())
		if err != nil || len(list.Rules) != 0 || f.state.exclusions(readded.execution.backendKinds).Excludes("a", "logical") {
			t.Fatalf("backend re-add inherited a removed model rule: %+v %v", list, err)
		}
	})
}

func TestBackendAdmin_ScopedUnavailable(t *testing.T) {
	t.Parallel()
	f := newScopedBackendFixture(t)
	if _, err := f.host.BackendPolicyExclusions(t.Context()); err == nil {
		t.Fatal("policy view silently succeeded without accepted inventory")
	}
	if _, err := f.host.BackendExclusions(t.Context()); err == nil {
		t.Fatal("list silently succeeded without publication")
	}
	if _, found, err := f.host.SetBackendExclusion(t.Context(), management.BackendExclusionRule{Backend: "a", Model: "m"}, true, "bearer"); err == nil || found {
		t.Fatalf("write without publication: found=%v err=%v", found, err)
	}
	f.publish(t, scopedBackend("a", "factory"))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := f.host.SetBackendExclusion(ctx, management.BackendExclusionRule{FactoryKind: "factory"}, true, "bearer"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled mutation: %v", err)
	}
	list, err := f.host.BackendExclusions(t.Context())
	if err != nil || len(list.Rules) != 0 {
		t.Fatalf("unavailable mutation changed state: %+v %v", list, err)
	}
}

func TestBackendBridgeMatchesOnlySelectedLeg(t *testing.T) {
	t.Parallel()
	call := leglifecycle.LiveCall{BLegs: []leglifecycle.LiveBLeg{{Backend: "a", State: "opened"}, {Backend: "b", State: "bridged"}, {Backend: "c", State: "launching"}}}
	if backendBridgeMatches(call, "a") || !backendBridgeMatches(call, "b") || backendBridgeMatches(call, "c") {
		t.Fatal("predicate must match the selected bridge only")
	}
	call.BLegs[1].State = "opened"
	call.BLegs[0].State = "bridged"
	if !backendBridgeMatches(call, "a") || backendBridgeMatches(call, "b") {
		t.Fatal("replacement bridge must be revalidated at acceptance")
	}
}

type backendRepoProbe struct {
	b.Repository
	calls             atomic.Int32
	accepts           atomic.Int32
	failed            atomic.Bool
	panicRead         atomic.Bool
	mutationBudget    atomic.Int64
	lostAck           atomic.Bool
	lostMutationAck   atomic.Bool
	rejectMutation    atomic.Bool
	unknownResolution atomic.Bool
	mutationEntered   chan struct{}
	mutationRelease   chan struct{}
}

func (p *backendRepoProbe) Snapshot(ctx context.Context, f b.InventoryFence) (b.Snapshot, error) {
	p.calls.Add(1)
	if p.panicRead.Load() {
		panic("sensitive worker panic")
	}
	if p.failed.Load() {
		return b.Snapshot{}, errors.New("offline")
	}
	return p.Repository.Snapshot(ctx, f)
}

func (p *backendRepoProbe) AcceptInventory(ctx context.Context, c b.InventoryChange) (b.InventoryReceipt, error) {
	p.calls.Add(1)
	p.accepts.Add(1)
	if p.failed.Load() {
		return b.InventoryReceipt{Outcome: b.RolledBack}, errors.New("offline")
	}
	v, err := p.Repository.AcceptInventory(ctx, c)
	if err == nil && p.lostAck.Load() {
		return b.InventoryReceipt{Outcome: b.Unknown}, errors.New("lost acknowledgement")
	}
	return v, err
}

func (p *backendRepoProbe) ResolveInventory(ctx context.Context, f b.InventoryFence, op string) (b.InventoryReceipt, error) {
	p.calls.Add(1)
	if p.unknownResolution.Load() {
		return b.InventoryReceipt{Outcome: b.Unknown}, errors.New("offline")
	}
	return p.Repository.ResolveInventory(ctx, f, op)
}

func (p *backendRepoProbe) Mutate(ctx context.Context, m b.Mutation) (b.MutationResult, error) {
	p.calls.Add(1)
	if deadline, ok := ctx.Deadline(); ok {
		p.mutationBudget.Store(int64(time.Until(deadline)))
	}
	if p.mutationEntered != nil {
		close(p.mutationEntered)
		select {
		case <-p.mutationRelease:
		case <-ctx.Done():
			return b.MutationResult{Outcome: b.RolledBack}, ctx.Err()
		}
	}
	if p.failed.Load() {
		return b.MutationResult{Outcome: b.Unknown}, errors.New("offline")
	}
	if p.rejectMutation.Load() {
		return b.MutationResult{Outcome: b.RolledBack}, errors.New("rejected mutation")
	}
	v, err := p.Repository.Mutate(ctx, m)
	if err == nil && p.lostMutationAck.Load() {
		return b.MutationResult{Outcome: b.Unknown}, errors.New("lost mutation acknowledgement")
	}
	return v, err
}

func backendTestStore(t *testing.T) b.Repository {
	t.Helper()
	handle, err := db.OpenSQLiteBun(t.Context(), filepath.Join(t.TempDir(), "backends.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, handle.Close()) })
	require.NoError(t, b.Migrate(t.Context(), handle))
	return b.New(handle)
}

func backendTestHost(t *testing.T, repo b.Repository, instance string, ids ...string) *Host {
	t.Helper()
	return backendTestHostContext(t.Context(), t, repo, instance, ids...)
}

func backendTestHostContext(ctx context.Context, t *testing.T, repo b.Repository, instance string, ids ...string) *Host {
	t.Helper()
	ps := &ProcessServices{sharedMutable: &sharedMutableRuntime{}}
	r, err := newBackendRuntime(ctx, repo, &ps.sharedMutable.backendAdmin, nil, &config.BackendOverridesConfig{Scope: "inference", InstanceID: instance})
	require.NoError(t, err)
	ps.backendRuntime = r
	ps.closers = []func() error{r.Close}
	m := runtimehost.NewGuardedManager(8, nil, backendAdminAcceptance(ps))
	r.manager = m
	require.NoError(t, m.Publish(m.PrepareRequestPlane("startup", backendTestPlane(ids...))))
	h := &Host{manager: m, process: ps}
	t.Cleanup(func() { require.NoError(t, h.Close(context.Background())) })
	return h
}

type backendRemovalLog struct {
	slog.Handler
	state   *backendAdminState
	manager *runtimehost.Manager
	removed int
	locked  bool
	active  *runtimehost.Generation
	panics  bool
}

func (l *backendRemovalLog) Handle(ctx context.Context, record slog.Record) error {
	if record.Message == "admin_backend_override_removed" {
		l.removed++
		l.active = l.manager.Active()
		if l.state.mu.TryLock() {
			l.state.mu.Unlock()
		} else {
			l.locked = true
		}
		if l.panics {
			panic("diagnostic failed")
		}
	}
	return l.Handler.Handle(ctx, record)
}

func TestLocalBackendAcceptance_RemovalPreservesRejectedStateAndLogsUnlocked(t *testing.T) {
	t.Parallel()
	ps := &ProcessServices{sharedMutable: &sharedMutableRuntime{}}
	state := &ps.sharedMutable.backendAdmin
	log := &backendRemovalLog{Handler: slog.NewTextHandler(&bytes.Buffer{}, nil), state: state}
	ps.Logger = slog.New(log)
	var reject bool
	m := runtimehost.NewGuardedManager(8, func(context.Context, runtimehost.PublishedRequestPlane) error {
		if reject {
			return errors.New("refused")
		}
		return nil
	}, backendAdminAcceptance(ps))
	log.manager = m
	h := &Host{manager: m, process: ps}
	t.Cleanup(func() { require.NoError(t, h.Close(context.Background())) })
	backendTestPublish(t, h, "a", "b")
	found, err := h.SetBackendDisabled(t.Context(), "a", true, "operator", "test")
	require.NoError(t, err)
	require.True(t, found)
	reject = true
	require.Error(t, m.Publish(m.PrepareRequestPlane("refused", backendTestPlane("b"))))
	require.True(t, backendDisabled(t, h, "a"))
	require.Zero(t, log.removed)
	reject = false
	log.panics = true
	removed := backendTestPublish(t, h, "b")
	require.Equal(t, 1, log.removed)
	require.False(t, log.locked)
	require.Same(t, removed, log.active)
	backendTestPublish(t, h, "a", "b")
	require.False(t, backendDisabled(t, h, "a"))
}

func backendTestPlane(ids ...string) *GenerationBundle {
	return newGenerationBundle(generationBundleInput{backendIDs: ids, handler: http.NotFoundHandler()})
}

func backendTestPublish(t *testing.T, h *Host, ids ...string) *runtimehost.Generation {
	t.Helper()
	g := h.manager.PrepareRequestPlane("next", backendTestPlane(ids...))
	require.NoError(t, h.manager.Publish(g))
	return g
}

func backendDisabled(t *testing.T, h *Host, id string) bool {
	t.Helper()
	_, disabled := h.process.sharedMutable.backendAdmin.exclusions(nil).Backends[id]
	return disabled
}

func TestBackendRuntime_StartupSchemaHydrationAndBorrowedOwnership(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"sqlite", "direct_verify", "pooled_verify", "missing_schema", "corrupt_schema", "unavailable"} {
		t.Run(mode, func(t *testing.T) {
			cfg := &config.Config{BackendOverrides: &config.BackendOverridesConfig{Scope: "inference", InstanceID: "a"}, Continuity: config.ContinuityConfig{Store: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "continuity.db")}}
			continuity, closeDB, err := openContinuityStore(t.Context(), cfg, nil, nil)
			require.NoError(t, err)
			defer func() { require.NoError(t, closeDB()) }()
			handle := borrowContinuityDB(continuity)
			switch mode {
			case "direct_verify", "pooled_verify", "missing_schema":
				cfg.Continuity.Store = "postgres"
				cfg.Database.SchemaMode = config.DatabaseSchemaModeVerifyOnly
				if mode == "pooled_verify" {
					cfg.Database.ConnectionMode = config.DatabaseConnectionModeTransactionPool
				}
				if mode != "missing_schema" {
					require.NoError(t, b.Migrate(t.Context(), handle))
				}
			case "corrupt_schema":
				_, err = handle.ExecContext(t.Context(), "CREATE TABLE backend_override_scopes (invalid INTEGER)")
				require.NoError(t, err)
			case "unavailable":
				require.NoError(t, closeDB())
			}
			var logs bytes.Buffer
			ps := &ProcessServices{cfg: cfg, Continuity: continuity, Logger: slog.New(slog.NewTextHandler(&logs, nil)), sharedMutable: &sharedMutableRuntime{}}
			r, err := buildBackendRuntime(t.Context(), ps)
			if mode == "missing_schema" || mode == "corrupt_schema" || mode == "unavailable" {
				require.Error(t, err)
				require.Nil(t, r)
				return
			}
			require.NoError(t, err)
			require.Equal(t, int64(1), ps.sharedMutable.backendAdmin.Fence.WriterEpoch)
			require.NoError(t, r.Close())
			require.NoError(t, handle.PingContext(t.Context()), "runtime must never close its borrowed database")
		})
	}
	var logs bytes.Buffer
	ps := &ProcessServices{cfg: &config.Config{}, Logger: slog.New(slog.NewTextHandler(&logs, nil))}
	r, err := buildBackendRuntime(t.Context(), ps)
	require.NoError(t, err)
	require.Nil(t, r)
	require.Equal(t, 1, strings.Count(logs.String(), "process-local"))
	ps.cfg.BackendOverrides = &config.BackendOverridesConfig{Scope: "inference", InstanceID: "a"}
	_, err = buildBackendRuntime(t.Context(), ps)
	require.ErrorContains(t, err, "durable continuity")
}

func TestBackendRuntime_StartupUnknownMustResolveBeforeServing(t *testing.T) {
	t.Parallel()
	for _, unresolved := range []bool{false, true} {
		t.Run(map[bool]string{false: "resolved", true: "failed_closed"}[unresolved], func(t *testing.T) {
			probe := &backendRepoProbe{Repository: backendTestStore(t)}
			probe.lostAck.Store(true)
			probe.unknownResolution.Store(unresolved)
			ps := &ProcessServices{sharedMutable: &sharedMutableRuntime{}}
			r, err := newBackendRuntime(t.Context(), probe, &ps.sharedMutable.backendAdmin, nil, &config.BackendOverridesConfig{Scope: "inference", InstanceID: "a"})
			require.NoError(t, err)
			ps.backendRuntime = r
			defer func() { require.NoError(t, r.Close()) }()
			manager, gen, err := publishStartupGenerationOp(t.Context(), initialPublishInput{Process: ps, Bundle: backendTestPlane("x")})
			require.Equal(t, int32(1), probe.accepts.Load(), "startup must not replay acceptance")
			if unresolved {
				require.ErrorIs(t, err, runtimehost.ErrPublicationUnknown)
				require.Nil(t, manager)
				require.Nil(t, gen)
				require.Nil(t, r.done, "failed startup must not start worker")
			} else {
				require.NoError(t, err)
				require.Equal(t, int64(1), gen.ID())
				require.Equal(t, int64(1), r.state.Fence.InventoryRevision)
				require.NoError(t, r.Close())
				require.NoError(t, manager.ShutdownDetached(t.Context()))
			}
			restarted := backendTestHost(t, probe.Repository, "a", "x")
			require.False(t, backendDisabled(t, restarted, "x"))
		})
	}
}

func TestBackendRuntime_ScopedFailureConvergenceAndPublication(t *testing.T) {
	t.Parallel()
	probe := &backendRepoProbe{Repository: backendTestStore(t)}
	a := newScopedBackendFixtureMode(t, probe, "a")
	bb := newScopedBackendFixtureMode(t, probe.Repository, "b")
	regs := []aipsdk.Registration{scopedBackend("x", "factory"), scopedBackend("y", "other")}
	a.publish(t, regs...)
	bb.publish(t, regs...)
	model := management.BackendExclusionRule{Backend: "x", Model: "m", Reason: "maintenance"}
	factory := management.BackendExclusionRule{FactoryKind: "factory"}
	a.set(t, model, true)
	a.set(t, factory, true)
	before := probe.calls.Load()
	_, err := a.host.BackendExclusions(t.Context())
	require.NoError(t, err)
	require.True(t, a.state.exclusions(map[string]string{"x": "factory"}).Excludes("x", "another"))
	require.Equal(t, before, probe.calls.Load(), "list and eligibility never query SQL")
	require.NoError(t, bb.host.process.backendRuntime.poll(t.Context()))
	list, err := bb.host.BackendExclusions(t.Context())
	require.NoError(t, err)
	require.Equal(t, []management.BackendExclusionRule{model, factory}, list.Rules)
	for _, unknown := range []bool{false, true} {
		probe.rejectMutation.Store(!unknown)
		probe.lostMutationAck.Store(unknown)
		mgmt, err := management.NewHandler(management.Options{Address: "127.0.0.1:0", AuthMode: management.AuthModeLocalTrust}, a.host)
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPut, "/backends/exclusions", strings.NewReader(`{"factory_kind":"factory","disabled":false}`))
		req.RemoteAddr = "127.0.0.1:1234"
		res := httptest.NewRecorder()
		mgmt.Mux().ServeHTTP(res, req)
		require.Equal(t, 503, res.Code)
		require.True(t, a.state.exclusions(map[string]string{"x": "factory"}).Excludes("x", "another"), "failed/unknown mutation retains prior projection")
	}
	probe.rejectMutation.Store(false)
	probe.lostMutationAck.Store(false)
	require.NoError(t, a.host.process.backendRuntime.poll(t.Context()))
	require.False(t, a.state.exclusions(map[string]string{"x": "factory"}).Excludes("x", "another"), "poll reconciles committed unknown mutation")
	require.True(t, a.state.exclusions(nil).Excludes("x", "m"))
	a.set(t, factory, true)
	prior := a.host.manager.Active()
	probe.lostAck.Store(true)
	candidate := a.host.manager.PrepareRequestPlane("unknown-removal", backendTestPlane("y"))
	require.ErrorIs(t, a.host.manager.Publish(candidate), runtimehost.ErrPublicationUnknown)
	require.Same(t, prior, a.host.manager.Active())
	require.True(t, a.state.exclusions(nil).Excludes("x", "m"))
	bb.set(t, factory, false)
	require.NoError(t, a.host.manager.ResolvePublication(t.Context()))
	require.Same(t, candidate, a.host.manager.Active())
	require.False(t, a.state.exclusions(nil).Excludes("x", "m"), "accepted removal retires model projection")
	require.True(t, a.state.exclusions(map[string]string{"x": "factory"}).Excludes("x", "another"), "resolution installs original receipt, not a later reconstructed snapshot")
	require.NoError(t, a.host.process.backendRuntime.poll(t.Context()))
	require.False(t, a.state.exclusions(map[string]string{"x": "factory"}).Excludes("x", "another"))
	probe.lostAck.Store(false)
	bb.set(t, factory, true)
	require.NoError(t, a.host.process.backendRuntime.poll(t.Context()))
	a.publish(t)
	a.set(t, factory, false)
	_, found, err := a.host.SetBackendExclusion(t.Context(), factory, true, "test")
	require.NoError(t, err)
	require.False(t, found, "cannot install initially unknown factory")
}

func TestLocalBackendAcceptance_ScopedRemovalOnlyAtCommitAndOwnedSnapshot(t *testing.T) {
	t.Parallel()
	state := &backendAdminState{Snapshot: b.Snapshot{
		Disabled: map[string]string{"x": "instance"}, Incarnations: map[string]int64{"x": 1},
		ScopedRules: []b.ScopedRule{{Backend: "x", Model: "m"}, {FactoryKind: "factory"}},
	}}
	acceptance := localBackendAcceptance{state: state}
	receipt, err := acceptance.Accept(t.Context(), runtimehost.PublicationRequest{Plane: backendTestPlane()})
	require.NoError(t, err)
	require.True(t, state.exclusions(nil).Excludes("x", "m"), "preparation must not prune active slice")
	state.ScopedRules[1].Reason = "not accepted"
	state.Incarnations["x"] = 2
	receipt.Commit(nil)()
	require.Equal(t, []b.ScopedRule{{FactoryKind: "factory"}}, state.ScopedRules)
	require.Equal(t, int64(1), state.Incarnations["x"], "acceptance owns map too")
	require.False(t, state.exclusions(nil).Excludes("x", "m"))
}

func TestBackendRuntime_LifetimeAndManagement(t *testing.T) {
	t.Parallel()
	probe := &backendRepoProbe{Repository: backendTestStore(t)}
	a := backendTestHost(t, probe, "a", "x", "y")
	other := backendTestHost(t, probe.Repository, "b", "x")
	before := probe.calls.Load()
	found, err := a.SetBackendDisabled(t.Context(), "absent", true, "", "test")
	require.NoError(t, err)
	require.False(t, found)
	require.Equal(t, before, probe.calls.Load(), "missing target must perform zero writes")
	for range 10 {
		require.False(t, backendDisabled(t, a, "x"))
	}
	_, err = a.BackendStates(t.Context())
	require.NoError(t, err)
	require.Equal(t, before, probe.calls.Load(), "eligibility/list must remain entirely local")
	found, err = a.SetBackendDisabled(t.Context(), "x", true, "maintenance", "test")
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, backendDisabled(t, a, "x"), "commit must apply before returning")
	require.NoError(t, other.process.backendRuntime.poll(t.Context()))
	require.True(t, backendDisabled(t, other, "x"))
	fresh := backendTestHost(t, probe.Repository, "fresh", "x")
	require.True(t, backendDisabled(t, fresh, "x"), "first enrollment inherits live disable")
	unrelated := backendTestHost(t, probe.Repository, "unrelated", "y")
	require.False(t, backendDisabled(t, unrelated, "x"))

	state := &a.process.sharedMutable.backendAdmin
	state.mu.RLock()
	oldFence, oldMembers := state.Fence, state.Incarnations
	state.mu.RUnlock()
	backendTestPublish(t, a, "y")
	require.NoError(t, other.process.backendRuntime.poll(t.Context()))
	require.True(t, backendDisabled(t, other, "x"), "local removal must not prune another member")
	backendTestPublish(t, a, "x", "y")
	require.False(t, backendDisabled(t, a, "x"), "known re-add starts enabled")
	stale := b.Snapshot{Fence: oldFence, Revision: 100000, Disabled: map[string]string{"x": "retired"}, Incarnations: oldMembers}
	state.applyBackendProjection(stale)
	require.False(t, backendDisabled(t, a, "x"), "higher global revision cannot cross inventory fence")
	state.mu.RLock()
	stale.Fence = state.Fence
	state.mu.RUnlock()
	state.applyBackendProjection(stale)
	require.False(t, backendDisabled(t, a, "x"), "old incarnation cannot cross even a matching inventory fence")
	_, err = other.SetBackendDisabled(t.Context(), "x", true, "new disable", "test")
	require.NoError(t, err)
	require.NoError(t, a.process.backendRuntime.poll(t.Context()))
	require.True(t, backendDisabled(t, a, "x"))

	probe.failed.Store(true)
	mgmt, err := management.NewHandler(management.Options{Address: "127.0.0.1:0", AuthMode: management.AuthModeLocalTrust}, a)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPut, "/backends/x/enable", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	res := httptest.NewRecorder()
	mgmt.Mux().ServeHTTP(res, req)
	require.Equal(t, 503, res.Code)
	require.Contains(t, res.Body.String(), "admin-state-unavailable")
	require.True(t, backendDisabled(t, a, "x"), "unknown mutation must never fall back locally")
	probe.failed.Store(false)
	require.NoError(t, a.Close(t.Context()))
	restarted := backendTestHost(t, probe.Repository, "a", "x", "y")
	require.True(t, backendDisabled(t, restarted, "x"), "stable restart retains accepted membership")
}

func TestBackendRuntime_ScopedMutationExcludesPublicationWithoutBlockingEligibility(t *testing.T) {
	t.Parallel()
	probe := &backendRepoProbe{Repository: backendTestStore(t), mutationEntered: make(chan struct{}), mutationRelease: make(chan struct{})}
	f := newScopedBackendFixtureMode(t, probe, "scoped")
	f.publish(t, scopedBackend("x", "factory"))
	mutated := make(chan error, 1)
	go func() {
		_, _, err := f.host.SetBackendExclusion(t.Context(), management.BackendExclusionRule{FactoryKind: "factory"}, true, "test")
		mutated <- err
	}()
	<-probe.mutationEntered
	require.False(t, f.state.exclusions(map[string]string{"x": "factory"}).Excludes("x", "m"), "SQL must not hold state mutex")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, f.host.manager.PublishContext(ctx, f.host.manager.PrepareRequestPlane("remove", backendTestPlane())), context.Canceled)
	require.Equal(t, int32(1), probe.accepts.Load(), "active configured-kind validation remains protected through SQL")
	close(probe.mutationRelease)
	require.NoError(t, <-mutated)
	probe.mutationEntered = nil
	require.LessOrEqual(t, time.Duration(probe.mutationBudget.Load()), backendOperationTimeout)
	require.True(t, f.state.exclusions(map[string]string{"x": "factory"}).Excludes("x", "m"))
	f.publish(t)
	f.set(t, management.BackendExclusionRule{FactoryKind: "factory"}, false)
}

func TestBackendRuntime_MutationExcludesPublicationWithoutBlockingEligibility(t *testing.T) {
	t.Parallel()
	probe := &backendRepoProbe{Repository: backendTestStore(t), mutationEntered: make(chan struct{}), mutationRelease: make(chan struct{})}
	h := backendTestHost(t, probe, "a", "x")
	mutated := make(chan error, 1)
	go func() { _, err := h.SetBackendDisabled(t.Context(), "x", true, "", "test"); mutated <- err }()
	<-probe.mutationEntered
	require.False(t, backendDisabled(t, h, "x"), "SQL must not hold the map mutex")
	next := h.manager.PrepareRequestPlane("remove", backendTestPlane())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, h.manager.PublishContext(ctx, next), context.Canceled)
	require.Equal(t, int32(1), probe.accepts.Load(), "mutation holds publication permit through SQL")
	close(probe.mutationRelease)
	require.NoError(t, <-mutated)
	require.True(t, backendDisabled(t, h, "x"))
	require.NoError(t, h.manager.Publish(h.manager.PrepareRequestPlane("remove", backendTestPlane())))
	require.False(t, backendDisabled(t, h, "x"))
}

func TestBackendRuntime_UnknownRemovalResolutionAndRestart(t *testing.T) {
	t.Parallel()
	for _, resolve := range []bool{true, false} {
		t.Run(map[bool]string{true: "resolve_without_reload", false: "terminal_then_restart"}[resolve], func(t *testing.T) {
			probe := &backendRepoProbe{Repository: backendTestStore(t)}
			h := backendTestHost(t, probe, "a", "x")
			other := backendTestHost(t, probe.Repository, "b", "x")
			_, err := h.SetBackendDisabled(t.Context(), "x", true, "", "test")
			require.NoError(t, err)
			prior := h.manager.Active()
			probe.failed.Store(true)
			refused := h.manager.PrepareRequestPlane("refused", backendTestPlane())
			require.ErrorIs(t, h.manager.Publish(refused), runtimehost.ErrPublicationUnavailable)
			require.Same(t, prior, h.manager.Active())
			require.True(t, backendDisabled(t, h, "x"))
			probe.failed.Store(false)
			probe.lostAck.Store(true)
			candidate := h.manager.PrepareRequestPlane("accepted-removal", backendTestPlane())
			require.ErrorIs(t, h.manager.Publish(candidate), runtimehost.ErrPublicationUnknown)
			require.Same(t, prior, h.manager.Active())
			require.Equal(t, int32(0), candidate.CloseCount())
			require.True(t, backendDisabled(t, h, "x"))
			_, err = other.SetBackendDisabled(t.Context(), "x", true, "newer while unknown", "test")
			require.NoError(t, err)
			if resolve {
				require.NoError(t, h.process.backendRuntime.poll(t.Context()))
				require.Same(t, candidate, h.manager.Active())
				require.False(t, backendDisabled(t, h, "x"))
				require.Equal(t, int32(3), probe.accepts.Load(), "resolution must not replay Accept")
				probe.lostAck.Store(false)
				backendTestPublish(t, h, "x")
				require.False(t, backendDisabled(t, h, "x"))
			} else {
				probe.unknownResolution.Store(true)
				require.NoError(t, h.Close(t.Context()))
				require.Equal(t, int32(1), candidate.CloseCount(), "terminal cleanup releases candidate once")
				require.Equal(t, int32(1), prior.CloseCount())
				restarted := backendTestHost(t, probe.Repository, "a", "x")
				require.False(t, backendDisabled(t, restarted, "x"), "crash-accepted removal is irrevocable; startup is a re-add")
			}
			require.NoError(t, other.process.backendRuntime.poll(t.Context()))
			require.True(t, backendDisabled(t, other, "x"), "newer disable survives other member removal")
		})
	}
}

func TestBackendRuntime_HostCloseResolvesBeforeWaitingForAttemptLease(t *testing.T) {
	t.Parallel()
	probe := &backendRepoProbe{Repository: backendTestStore(t)}
	h := backendTestHost(t, probe, "a", "x")
	candidate := backendTestPlane()
	coord, err := runtimehost.NewCoordinator(runtimehost.CoordinatorDeps{
		Source: closeTestSource{}, Manager: h.manager, ActiveEffective: closeTestEffective("old", 1),
		Loader: runtimehost.FuncEffectiveLoader(func(context.Context, []byte) (*config.EffectiveConfig, error) {
			return closeTestEffective("new", 2), nil
		}),
		Compile: runtimehost.FuncCompiler(func(context.Context, *config.Config, map[string]int) (runtimehost.PublishedRequestPlane, error) {
			return candidate, nil
		}),
	})
	require.NoError(t, err)
	h.coordinator = coord
	t.Cleanup(func() {
		h.manager.BeginShutdown()
		_ = h.manager.ClosePendingPublication(context.Background())
	})
	probe.lostAck.Store(true)
	result := h.Reload(t.Context(), reload.Trigger{Kind: reload.TriggerAPI})
	require.NotEqual(t, reload.ResultPublished, result.Category)
	_, pending := h.manager.PendingPublication()
	require.True(t, pending)
	probe.unknownResolution.Store(true)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, h.Close(ctx), "terminal pending cleanup must precede WaitIdle, which owns the same attempt lease")
	_, pending = h.manager.PendingPublication()
	require.False(t, pending)
	require.NoError(t, h.WaitForIdle(ctx))
}

type backendPollContext struct {
	context.Context
	entered, release chan struct{}
	once             sync.Once
}

func (c *backendPollContext) Deadline() (time.Time, bool) {
	c.once.Do(func() { close(c.entered); <-c.release })
	return c.Context.Deadline()
}

func TestBackendRuntime_PollCannotMistakeOwnAcceptanceForWriterTakeover(t *testing.T) {
	t.Parallel()
	probe := &backendRepoProbe{Repository: backendTestStore(t)}
	h := backendTestHost(t, probe, "a", "x")
	ctx := &backendPollContext{Context: t.Context(), entered: make(chan struct{}), release: make(chan struct{})}
	polled := make(chan error, 1)
	go func() { polled <- h.process.backendRuntime.poll(ctx) }()
	<-ctx.entered
	probe.lostAck.Store(true)
	next := h.manager.PrepareRequestPlane("accepted-removal", backendTestPlane())
	require.ErrorIs(t, h.manager.Publish(next), runtimehost.ErrPublicationUnknown)
	close(ctx.release)
	require.NoError(t, <-polled, "poll begun before reservation must not read its now-stale local inventory fence")
	require.False(t, h.manager.ShuttingDown(), "own accepted inventory is not epoch takeover")
	require.NoError(t, h.process.backendRuntime.poll(t.Context()))
	require.Same(t, next, h.manager.Active())
}

func TestBackendRuntime_CloseJoinsAdmittedSQLThenDrainsActiveReferences(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		probe := &backendRepoProbe{Repository: backendTestStore(t), mutationEntered: make(chan struct{}), mutationRelease: make(chan struct{})}
		h := backendTestHost(t, probe, "a", "x")
		lease, ok := h.manager.Acquire()
		require.True(t, ok)
		defer lease.Release()
		active := lease.Generation()
		mutated, closed := make(chan error, 1), make(chan error, 1)
		go func() { _, err := h.SetBackendDisabled(t.Context(), "x", true, "", "test"); mutated <- err }()
		<-probe.mutationEntered
		require.Greater(t, probe.mutationBudget.Load(), int64(0))
		require.LessOrEqual(t, probe.mutationBudget.Load(), int64(backendOperationTimeout))
		go func() { closed <- h.Close(t.Context()) }()
		synctest.Wait()
		select {
		case err := <-closed:
			t.Fatalf("Close bypassed admitted SQL: %v", err)
		default:
		}
		close(probe.mutationRelease)
		require.NoError(t, <-mutated)
		synctest.Wait()
		require.True(t, backendDisabled(t, h, "x"), "admitted commit must finish even after shutdown begins")
		require.Equal(t, int32(0), active.CloseCount(), "retained active reference cannot be force-closed")
		select {
		case err := <-closed:
			t.Fatalf("Close bypassed retained generation reference: %v", err)
		default:
		}
		lease.Release()
		require.NoError(t, <-closed)
		require.Equal(t, int32(1), active.CloseCount())
	})
}

func TestBackendRuntime_CloseCancellationLeavesAdmittedSQLRetryable(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		probe := &backendRepoProbe{Repository: backendTestStore(t), mutationEntered: make(chan struct{}), mutationRelease: make(chan struct{})}
		h := backendTestHost(t, probe, "a", "x")
		active := h.manager.Active()
		mutated, closed := make(chan error, 1), make(chan error, 1)
		go func() { _, err := h.SetBackendDisabled(t.Context(), "x", true, "", "test"); mutated <- err }()
		<-probe.mutationEntered
		ctx, cancel := context.WithCancel(t.Context())
		go func() { closed <- h.Close(ctx) }()
		synctest.Wait()
		cancel()
		synctest.Wait()
		select {
		case err := <-closed:
			require.ErrorIs(t, err, context.Canceled)
		default:
			t.Error("Close still blocked after cancellation")
			close(probe.mutationRelease)
			<-mutated
			<-closed
			return
		}
		require.Zero(t, active.CloseCount())
		close(probe.mutationRelease)
		require.NoError(t, <-mutated)
		require.True(t, backendDisabled(t, h, "x"))
		require.NoError(t, h.Close(t.Context()))
		require.Equal(t, int32(1), active.CloseCount())
	})
}

func TestBackendRuntime_WorkerPanicQuiescesWithoutLeakingPayload(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		probe := &backendRepoProbe{Repository: backendTestStore(t)}
		h := backendTestHost(t, probe, "a", "x")
		var logs bytes.Buffer
		h.process.backendRuntime.log = slog.New(slog.NewTextHandler(&logs, nil))
		probe.panicRead.Store(true)
		h.process.backendRuntime.start(h.manager)
		time.Sleep(time.Second)
		synctest.Wait()
		require.True(t, h.manager.ShuttingDown())
		require.Contains(t, logs.String(), "isolated failure")
		require.NotContains(t, logs.String(), "sensitive")
		require.NoError(t, h.process.backendRuntime.Close())
	})
}

func TestBackendRuntime_PollerRecoveryTakeoverAndStartupContext(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		probe := &backendRepoProbe{Repository: backendTestStore(t)}
		startup, cancel := context.WithCancel(t.Context())
		h := backendTestHostContext(startup, t, probe, "a", "x")
		other := backendTestHost(t, probe.Repository, "b", "x")
		var logs bytes.Buffer
		h.process.backendRuntime.log = slog.New(slog.NewTextHandler(&logs, nil))
		h.process.backendRuntime.start(h.manager)
		cancel()
		require.ErrorIs(t, startup.Err(), context.Canceled)
		probe.failed.Store(true)
		_, err := other.SetBackendDisabled(t.Context(), "x", true, "", "test")
		require.NoError(t, err)
		time.Sleep(time.Second)
		synctest.Wait()
		require.False(t, backendDisabled(t, h, "x"))
		time.Sleep(time.Second)
		synctest.Wait()
		require.Equal(t, 1, strings.Count(logs.String(), "degraded"))
		probe.failed.Store(false)
		time.Sleep(time.Second)
		synctest.Wait()
		require.True(t, backendDisabled(t, h, "x"), "worker must outlive startup context and recover without a request")
		require.Equal(t, 1, strings.Count(logs.String(), "recovered"))
		probe.lostAck.Store(true)
		pending := h.manager.PrepareRequestPlane("worker-removal", backendTestPlane())
		require.ErrorIs(t, h.manager.Publish(pending), runtimehost.ErrPublicationUnknown)
		time.Sleep(time.Second)
		synctest.Wait()
		require.Same(t, pending, h.manager.Active(), "worker resolves original receipt without another reload")
		require.Equal(t, int32(2), probe.accepts.Load())
		_, err = probe.Claim(t.Context(), "inference", "a")
		require.NoError(t, err)
		time.Sleep(time.Second)
		synctest.Wait()
		require.True(t, h.manager.ShuttingDown(), "successful takeover observation must quiesce superseded instance")
		_, err = h.SetBackendDisabled(t.Context(), "x", false, "", "test")
		require.Error(t, err)
		require.NoError(t, h.process.backendRuntime.Close())
		select {
		case <-h.process.backendRuntime.done:
		default:
			t.Fatal("Close did not join worker")
		}
	})
}
