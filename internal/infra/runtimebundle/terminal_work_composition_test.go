// Terminal-work composition: derived effect providers, process metrics, readiness, and executor wiring.

package runtimebundle_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/terminalwork"
	terminalworkapp "github.com/aiproxer/aiproxer/internal/core/terminalwork/app"
	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/infra/terminalwork/workstore"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	cp "github.com/aiproxer/aiproxer/pkg/aipsdk/controlplane"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	sdk "github.com/aiproxer/aiproxer/pkg/aipsdk/terminal"
)

// flipSettleProvider is a real RequestProvider (no EffectProvider.Invoke).
type flipSettleProvider struct {
	id          string
	ver         string
	settleErr   error
	settleCalls atomic.Int32
}

func (p *flipSettleProvider) AdmitRequest(context.Context, authority.RequestAdmission) (authority.Decision, error) {
	return authority.Decision{
		Kind: authority.DecisionAllow,
		Reservations: []authority.Reservation{{
			Handle: p.id + "-h",
			Kind:   authority.ReservationQuota,
			Quantity: &metering.Quantity{
				Component: metering.ComponentInputToken,
				Unit:      metering.UnitToken,
				Value:     1,
				Present:   true,
			},
		}},
	}, nil
}

func (p *flipSettleProvider) SettleRequest(_ context.Context, in authority.RequestSettlement) (authority.Settlement, error) {
	p.settleCalls.Add(1)
	if p.settleErr != nil {
		return authority.Settlement{}, p.settleErr
	}
	return authority.OwnedFinalSettlement(in.Handles), nil
}

func (p *flipSettleProvider) ReleaseRequest(context.Context, authority.RequestRelease) error {
	return nil
}

func (p *flipSettleProvider) Version() string { return p.ver }

type overrideInvokeStub struct {
	id          string
	invokeCalls atomic.Int32
}

func (p *overrideInvokeStub) ProviderID() string { return p.id }
func (p *overrideInvokeStub) Version() string    { return "9" }
func (p *overrideInvokeStub) SupportedKinds() []sdk.WorkKind {
	return []sdk.WorkKind{sdk.WorkKindSettleRequestProvider, sdk.WorkKindReleaseRequestProvider}
}

func (p *overrideInvokeStub) Invoke(context.Context, terminalwork.WorkRecord, string) error {
	p.invokeCalls.Add(1)
	return nil
}

func TestBuildDerivesEffectProvidersFromRequestRegistrations(t *testing.T) {
	t.Parallel()
	clock := time.Date(2026, 7, 18, 9, 0, 0, 0, time.UTC)
	store, err := workstore.NewMemoryStore(workstore.MemoryConfig{
		StoreID: "phase45-compose",
		Now:     func() time.Time { return clock },
	})
	if err != nil {
		t.Fatal(err)
	}
	prov := &flipSettleProvider{id: "quota", ver: "v-compose", settleErr: errors.New("inline settle outage")}
	cfg := baseAuthorityConfig(false, "fail_closed")
	opts := baseAuthorityOptions(t)
	opts.Testing.Clock = func() time.Time { return clock }
	opts.Production = runtimebundle.ProductionOptions{
		RequestRegistrations: []authority.RequestRegistration{{
			Descriptor: authority.ProviderDescriptor{
				ID:   "quota",
				Kind: authority.ProviderKindAuthority,
				Postures: []authority.StagePosture{{
					Stage:           authority.StageRequestAdmit,
					Strength:        authority.StrengthRequired,
					FailureBehavior: authority.FailureFailClosed,
				}},
			},
			Priority: authority.RequestPriorityQuotaBudgetRate,
			Provider: prov,
		}},
		TerminalWorkStore:        store,
		TerminalWorkOwnerID:      "compose-worker",
		TerminalWorkTickInterval: time.Hour,
		TerminalWorkClaimLimit:   10,
	}
	_, built := mustProcessAndCandidate(t, cfg, opts)
	if runtimebundle.CandidateTerminalWorkProcessor(built) == nil || !runtimebundle.CandidateTerminalWorkProcessor(built).Running() {
		t.Fatal("processor must auto-start")
	}
	if _, err := prov.SettleRequest(context.Background(), authority.RequestSettlement{
		RequestID: "req-compose",
		Handles:   []string{"quota-h"},
	}); err == nil {
		t.Fatal("inline settle must fail while unhealthy")
	}
	if err := built.Executor().TerminalWork.AcceptSettleFailure(context.Background(), terminalworkapp.SettleFailureInput{
		RequestID:  "req-compose",
		AttemptID:  "a-1",
		TraceID:    "tr-compose",
		ProviderID: "quota",
		Handles:    []string{"quota-h"},
		Versions:   terminalwork.BoundVersions{GenerationID: "g1", ProviderID: "quota"},
	}); err != nil {
		t.Fatal(err)
	}
	page, err := store.List(context.Background(), workstore.Query{
		RequestID: "req-compose",
		States:    []sdk.WorkState{sdk.WorkStatePending, sdk.WorkStateIntent, sdk.WorkStateRetry},
		Limit:     10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Records) == 0 {
		t.Fatal("durable pending row required after settle failure accept")
	}
	before := prov.settleCalls.Load()
	prov.settleErr = nil
	if err := runtimebundle.CandidateTerminalWorkProcessor(built).ProcessDue(context.Background()); err != nil {
		t.Fatalf("ProcessDue: %v", err)
	}
	if prov.settleCalls.Load() <= before {
		t.Fatal("ProcessDue must invoke real RequestProvider.SettleRequest via derived adapter (not stub Invoke)")
	}
	done, err := store.List(context.Background(), workstore.Query{
		RequestID: "req-compose",
		State:     sdk.WorkStateCompleted,
		Limit:     10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(done.Records) == 0 {
		t.Fatal("work must complete after healthy ProcessDue")
	}
}

func TestExplicitTerminalWorkProviderOverridesDerived(t *testing.T) {
	t.Parallel()
	clock := time.Date(2026, 7, 18, 9, 5, 0, 0, time.UTC)
	store, err := workstore.NewMemoryStore(workstore.MemoryConfig{
		StoreID: "phase45-override",
		Now:     func() time.Time { return clock },
	})
	if err != nil {
		t.Fatal(err)
	}
	prov := &flipSettleProvider{id: "quota", ver: "v-derived", settleErr: nil}
	stub := &overrideInvokeStub{id: "quota"}
	cfg := baseAuthorityConfig(false, "fail_closed")
	opts := baseAuthorityOptions(t)
	opts.Testing.Clock = func() time.Time { return clock }
	opts.Production = runtimebundle.ProductionOptions{
		RequestRegistrations: []authority.RequestRegistration{{
			Descriptor: authority.ProviderDescriptor{
				ID:   "quota",
				Kind: authority.ProviderKindAuthority,
				Postures: []authority.StagePosture{{
					Stage:           authority.StageRequestAdmit,
					Strength:        authority.StrengthRequired,
					FailureBehavior: authority.FailureFailClosed,
				}},
			},
			Priority: authority.RequestPriorityQuotaBudgetRate,
			Provider: prov,
		}},
		TerminalWorkStore: store,
		TerminalWorkProviders: []terminalworkapp.EffectProvider{
			stub,
		},
		TerminalWorkOwnerID:      "override-worker",
		TerminalWorkTickInterval: time.Hour,
		TerminalWorkClaimLimit:   10,
	}
	_, built := mustProcessAndCandidate(t, cfg, opts)
	if err := built.Executor().TerminalWork.AcceptSettleFailure(context.Background(), terminalworkapp.SettleFailureInput{
		RequestID:  "req-override",
		AttemptID:  "a-1",
		ProviderID: "quota",
		Handles:    []string{"h1"},
		Versions:   terminalwork.BoundVersions{GenerationID: "g1", ProviderID: "quota"},
	}); err != nil {
		t.Fatal(err)
	}
	settleBefore := prov.settleCalls.Load()
	if err := runtimebundle.CandidateTerminalWorkProcessor(built).ProcessDue(context.Background()); err != nil {
		t.Fatalf("ProcessDue: %v", err)
	}
	if stub.invokeCalls.Load() < 1 {
		t.Fatal("explicit TerminalWorkProviders must override derived adapter (Invoke used)")
	}
	if prov.settleCalls.Load() != settleBefore {
		t.Fatal("derived SettleRequest must not run when explicit override wins")
	}
}

func TestProcessDueUpdatesPromGaugesAndTransitionCounters(t *testing.T) {
	t.Parallel()
	clock := time.Date(2026, 7, 18, 10, 10, 0, 0, time.UTC)
	store, err := workstore.NewMemoryStore(workstore.MemoryConfig{
		StoreID: "phase45-prom-proc",
		Now:     func() time.Time { return clock },
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := baseAuthorityConfig(false, "fail_closed")
	cfg.Observability.Metrics.Enabled = true
	opts := baseAuthorityOptions(t)
	opts.Testing.Clock = func() time.Time { return clock }
	opts.Production = runtimebundle.ProductionOptions{
		TerminalWorkStore: store,
		TerminalWorkProviders: []terminalworkapp.EffectProvider{
			stubEffectProvider{id: "quota"},
		},
		TerminalWorkOwnerID:      "prom-worker",
		TerminalWorkTickInterval: time.Hour,
		TerminalWorkClaimLimit:   10,
	}
	_, built := mustProcessAndCandidate(t, cfg, opts)
	if err := built.Executor().TerminalWork.AcceptSettleFailure(context.Background(), terminalworkapp.SettleFailureInput{
		RequestID:  "req-prom-proc",
		AttemptID:  "a-1",
		ProviderID: "quota",
		Handles:    []string{"h1"},
		Versions:   terminalwork.BoundVersions{GenerationID: "g1", ProviderID: "quota"},
	}); err != nil {
		t.Fatal(err)
	}
	before := gatherTerminalWork(t, built)
	if err := runtimebundle.CandidateTerminalWorkProcessor(built).ProcessDue(context.Background()); err != nil {
		t.Fatalf("ProcessDue: %v", err)
	}
	after := gatherTerminalWork(t, built)
	if after.transitionsTotal <= before.transitionsTotal {
		t.Fatalf("transitions_total before=%v after=%v want increase", before.transitionsTotal, after.transitionsTotal)
	}
	if after.completed < 1 {
		t.Fatalf("completed gauge=%v want >=1 after ProcessDue", after.completed)
	}
	done, err := store.List(context.Background(), workstore.Query{
		RequestID: "req-prom-proc",
		State:     sdk.WorkStateCompleted,
		Limit:     10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(done.Records) == 0 {
		t.Fatal("expected completed work")
	}
	if after.backlog > before.backlog {
		t.Fatalf("backlog rose after complete: before=%v after=%v", before.backlog, after.backlog)
	}
}

type twGather struct {
	backlog          float64
	completed        float64
	transitionsTotal float64
}

func gatherTerminalWork(t *testing.T, built *runtimebundle.CandidateHTTPCompile) twGather {
	t.Helper()
	families, err := built.Metrics().Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var out twGather
	for _, f := range families {
		switch f.GetName() {
		case "aip_terminal_work_backlog":
			if len(f.Metric) > 0 && f.Metric[0].Gauge != nil {
				out.backlog = f.Metric[0].Gauge.GetValue()
			}
		case "aip_terminal_work_completed":
			if len(f.Metric) > 0 && f.Metric[0].Gauge != nil {
				out.completed = f.Metric[0].Gauge.GetValue()
			}
		case "aip_terminal_work_transitions_total":
			for _, m := range f.Metric {
				if m.Counter != nil {
					out.transitionsTotal += m.Counter.GetValue()
				}
			}
		}
	}
	return out
}

type secretStoreError struct {
	*workstore.MemoryStore
}

func (s secretStoreError) CheckReadiness(context.Context) error {
	return errors.New("connection failed: password=SUPER_SECRET_DB_PWD host=db.internal")
}

type secretListError struct {
	*workstore.MemoryStore
}

func (s secretListError) List(context.Context, terminalwork.ListQuery) (terminalwork.ListPage, error) {
	return terminalwork.ListPage{}, errors.New("list failed: token=SUPER_SECRET_LIST_TOKEN")
}

func TestTerminalWorkReadinessIncludesBacklogAndSafeStoreError(t *testing.T) {
	t.Parallel()
	clock := time.Date(2026, 7, 18, 8, 30, 0, 0, time.UTC)
	mem, err := workstore.NewMemoryStore(workstore.MemoryConfig{
		StoreID: "ready-safe",
		Now:     func() time.Time { return clock },
	})
	if err != nil {
		t.Fatal(err)
	}
	store := secretStoreError{MemoryStore: mem}
	cfg := baseAuthorityConfig(false, "fail_closed")
	opts := baseAuthorityOptions(t)
	opts.Testing.Clock = func() time.Time { return clock }
	opts.Production = runtimebundle.ProductionOptions{
		TerminalWorkStore: store,
		TerminalWorkProviders: []terminalworkapp.EffectProvider{
			stubEffectProvider{id: "quota"},
		},
		TerminalWorkOwnerID: "ready-worker",
	}
	_, cand := mustProcessAndCandidate(t, cfg, opts)
	if err := cand.Executor().TerminalWork.AcceptSettleFailure(context.Background(), terminalworkapp.SettleFailureInput{
		RequestID:  "req-ready",
		AttemptID:  "a-1",
		ProviderID: "quota",
		Handles:    []string{"h1"},
		Versions:   terminalwork.BoundVersions{GenerationID: "g1", ProviderID: "quota"},
	}); err != nil {
		t.Fatal(err)
	}

	snap, err := runtimebundle.CandidateTerminalWorkMetrics(cand).Snapshot(context.Background())
	if err != nil {
		t.Fatal("BacklogKnown want true after successful snapshot")
	}
	if snap.Backlog < 1 {
		t.Fatalf("Backlog=%d want >=1 pending terminal work", snap.Backlog)
	}

	report, err := runtimebundle.CandidateReadinessReport(cand).Report(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range report.Components {
		if c.Component != cp.ReadinessComponentTerminalRecovery {
			continue
		}
		found = true
		if c.State != cp.CapabilityUnavailable && c.State != cp.CapabilityDegraded {
			t.Fatalf("terminal_recovery state=%q want unavailable|degraded", c.State)
		}
		if c.Reason != cp.ReasonBackingUnavailable && c.Reason != cp.ReasonPendingTerminalWork {
			t.Fatalf("Reason=%q want backing_unavailable|pending_terminal_work", c.Reason)
		}
		if strings.Contains(string(c.Reason), "SUPER_SECRET") || strings.Contains(string(c.Reason), "password=") {
			t.Fatalf("Reason leaked raw content: %q", c.Reason)
		}
	}
	if !found {
		t.Fatal("expected terminal_recovery component")
	}
}

func TestTerminalWorkReadinessSnapshotErrorSafeAndUnknownBacklog(t *testing.T) {
	t.Parallel()
	clock := time.Date(2026, 7, 18, 8, 35, 0, 0, time.UTC)
	mem, err := workstore.NewMemoryStore(workstore.MemoryConfig{
		StoreID: "ready-list-fail",
		Now:     func() time.Time { return clock },
	})
	if err != nil {
		t.Fatal(err)
	}
	store := secretListError{MemoryStore: mem}
	cfg := baseAuthorityConfig(false, "fail_closed")
	opts := baseAuthorityOptions(t)
	opts.Testing.Clock = func() time.Time { return clock }
	opts.Production = runtimebundle.ProductionOptions{
		TerminalWorkStore: store,
		TerminalWorkProviders: []terminalworkapp.EffectProvider{
			stubEffectProvider{id: "quota"},
		},
		TerminalWorkOwnerID: "ready-list-worker",
	}
	_, cand := mustProcessAndCandidate(t, cfg, opts)
	if runtimebundle.CandidateTerminalWorkProcessor(cand) == nil {
		t.Fatal("expected configured processor")
	}
	_, err = runtimebundle.CandidateTerminalWorkMetrics(cand).Snapshot(context.Background())
	if err == nil {
		t.Fatal("BacklogKnown want false when snapshot fails")
	}

	report, err := runtimebundle.CandidateReadinessReport(cand).Report(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range report.Components {
		if c.Component != cp.ReadinessComponentTerminalRecovery {
			continue
		}
		found = true
		if c.Reason != cp.ReasonBackingUnavailable {
			t.Fatalf("Reason=%q want %q", c.Reason, cp.ReasonBackingUnavailable)
		}
		if strings.Contains(string(c.Reason), "SUPER_SECRET") || strings.Contains(string(c.Reason), "token=") {
			t.Fatalf("Reason leaked raw content: %q", c.Reason)
		}
	}
	if !found {
		t.Fatal("expected terminal_recovery component")
	}
}

// Composition-root wiring proof without production ForTest seams:
// injection + IntentService accept path + readiness/metrics publish.
func TestBuildWiresTerminalWorkIntoExecutorAndReadiness(t *testing.T) {
	t.Parallel()
	clock := time.Date(2026, 7, 18, 8, 0, 0, 0, time.UTC)
	store, err := workstore.NewMemoryStore(workstore.MemoryConfig{
		StoreID: "phase45-wire",
		Now:     func() time.Time { return clock },
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := baseAuthorityConfig(false, "fail_closed")
	cfg.Observability.Metrics.Enabled = true
	opts := baseAuthorityOptions(t)
	opts.Testing.Clock = func() time.Time { return clock }
	opts.Production = runtimebundle.ProductionOptions{
		TerminalWorkStore: store,
		TerminalWorkProviders: []terminalworkapp.EffectProvider{
			stubEffectProvider{id: "quota"},
		},
		TerminalWorkOwnerID: "bundle-phase45",
	}
	_, cand := mustProcessAndCandidate(t, cfg, opts)
	if cand.Executor() == nil || cand.Executor().TerminalWork == nil {
		t.Fatal("CompileCandidate must inject IntentService into Executor.AccountingRuntime.TerminalWork")
	}
	if runtimebundle.CandidateTerminalWorkProcessor(cand) == nil || !runtimebundle.CandidateTerminalWorkProcessor(cand).Running() {
		t.Fatal("CompileCandidate must own processor lifecycle (running after compile)")
	}
	if runtimebundle.CandidateTerminalWorkQueries(cand) == nil || runtimebundle.CandidateTerminalWorkMetrics(cand) == nil {
		t.Fatal("CompileCandidate must expose QueryService and MetricsObserver")
	}
	if runtimebundle.CandidateReadinessReport(cand) == nil {
		t.Fatal("expected ReadinessReport")
	}
	if cand.Metrics() == nil || cand.Metrics().TerminalWork == nil {
		t.Fatal("metrics.Bundle must wire TerminalWorkProm")
	}

	// Persist durable intent via injected IntentService (no ForTest settle API).
	if err := cand.Executor().TerminalWork.AcceptSettleFailure(context.Background(), terminalworkapp.SettleFailureInput{
		RequestID:  "req-wire",
		AttemptID:  "a-1",
		TraceID:    "tr-wire",
		ProviderID: "quota",
		Handles:    []string{"quota-h"},
		Versions:   terminalwork.BoundVersions{GenerationID: "g1", ProviderID: "quota"},
	}); err != nil {
		t.Fatal(err)
	}
	page, err := runtimebundle.CandidateTerminalWorkQueries(cand).List(context.Background(), terminalworkapp.WorkQuery{
		RequestID: "req-wire",
		Class:     terminalworkapp.QueryClassPendingTerminalWork,
		Limit:     10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Rows) == 0 {
		t.Fatal("expected durable pending work after AcceptSettleFailure")
	}
	snap, err := runtimebundle.CandidateTerminalWorkMetrics(cand).Snapshot(context.Background())
	if err != nil {
		t.Fatal("BacklogKnown want true")
	}
	if snap.Backlog < 1 {
		t.Fatalf("readiness Backlog=%d want >=1", snap.Backlog)
	}
	publishCandidateTerminalWorkMetrics(t, cand)
	families, err := cand.Metrics().Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	foundBacklog := false
	for _, f := range families {
		if f.GetName() == "aip_terminal_work_backlog" {
			foundBacklog = true
			if len(f.Metric) == 0 || f.Metric[0].Gauge == nil || f.Metric[0].Gauge.GetValue() < 1 {
				t.Fatalf("published backlog gauge not updated")
			}
		}
	}
	if !foundBacklog {
		t.Fatal("missing aip_terminal_work_backlog after publish")
	}

	report, err := runtimebundle.CandidateReadinessReport(cand).Report(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range report.Components {
		if c.Component != cp.ReadinessComponentTerminalRecovery {
			continue
		}
		found = true
		if c.State != cp.CapabilityDegraded || c.Reason != cp.ReasonPendingTerminalWork {
			t.Fatalf("terminal_recovery=%+v want degraded/pending_terminal_work", c)
		}
	}
	if !found {
		t.Fatal("expected terminal_recovery component")
	}
	_ = sdk.WorkStatePending
}
