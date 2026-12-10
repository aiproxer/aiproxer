package runtime

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/policy"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdk "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
)

type adminDisableGuard struct{ disable func() }

func (g adminDisableGuard) CheckAttempt(context.Context, AttemptGuardInput) error {
	g.disable()
	return nil
}

func TestAdminBackend_FinalAdmissionAfterSynchronousHook(t *testing.T) {
	for _, stage := range []string{"request-hook", "attempt-guard"} {
		t.Run(stage, func(t *testing.T) {
			auth := reservedAuthorityRecorder("admin-final")
			ex, _, backend, aLegID := newAuthorityRuntimeTestExecutorWithStore(t, auth)
			breaker := policy.NewCircuitBreakerPolicy(policy.NewCircuitBreakerState(policy.CircuitBreakerStateOptions{}), policy.CircuitBreakerOptions{FailureThreshold: 1, OpenDuration: time.Hour})
			ex.CandidateHealth = breaker
			disabled := false
			ex.AdminExclusions = func() routing.AdminExclusions {
				if disabled {
					return routing.AdminExclusions{BackendModels: map[routing.BackendModel]struct{}{{Backend: "backend-1", Model: "model-1"}: {}}}
				}
				return routing.AdminExclusions{}
			}
			budget := &attemptBudget{max: 1}
			req := authorityOpenRequest(t, aLegID, budget)
			if stage == "request-hook" {
				req.reqFacts.bus = hooks.New(hooks.Config{RequestPartHooks: []sdk.RequestPartHook{mockRequestPartHook{
					id: "admin-disable", handleFn: func(context.Context, *aipapi.Call, sdk.PartMeta) error { disabled = true; return nil },
				}}})
			} else {
				ex.AttemptGuard = adminDisableGuard{disable: func() { disabled = true }}
			}
			out, err := ex.evaluateAndOpenCandidate(t.Context(), req, candidatePlan{cand: authorityCandidate()})
			if out.ready != nil {
				defer out.ready.Dispose(t.Context(), nil)
			}
			if err != nil || out.ready != nil || backend.openCalls.Load() != 0 {
				t.Fatalf("administrative skip: ready=%v opens=%d err=%v", out.ready, backend.openCalls.Load(), err)
			}
			if budget.usedNow() != 0 || !budget.tryAcquire() {
				t.Fatal("never-started attempt retained budget")
			}
			if len(req.progress.excluded) != 1 || req.progress.getFailures().SwallowedUpstreamFailure != nil {
				t.Fatalf("not an administrative skip: %+v", req.progress.getFailures())
			}
			if len(breaker.UnhealthyCandidateKeys()) != 0 {
				t.Fatal("administrative skip changed breaker health")
			}
			if auth.releaseCalls.Load() != 1 {
				t.Fatalf("reservation releases=%d", auth.releaseCalls.Load())
			}
		})
	}
}

func TestAdminBackend_FinalAdmissionParallelSkipsWithoutFailure(t *testing.T) {
	for _, survivor := range []bool{false, true} {
		t.Run(fmt.Sprint(survivor), func(t *testing.T) {
			ex, _, backend, aLegID := newAuthorityRuntimeTestExecutorWithStore(t, nil)
			backend.openFn = func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: "survivor"}, {Kind: aipapi.EventResponseFinished}}), nil
			}
			var disabled atomic.Bool
			ex.AdminExclusions = func() routing.AdminExclusions {
				if disabled.Load() {
					if survivor {
						return routing.AdminExclusions{BackendModels: map[routing.BackendModel]struct{}{{Backend: "backend-1", Model: "model-1"}: {}}}
					}
					return routing.AdminExclusions{Backends: map[string]struct{}{"backend-1": {}}}
				}
				return routing.AdminExclusions{}
			}
			budget := &attemptBudget{max: 2}
			req := authorityOpenRequest(t, aLegID, budget)
			req.reqFacts.bus = hooks.New(hooks.Config{RequestPartHooks: []sdk.RequestPartHook{mockRequestPartHook{
				id: "admin-disable-parallel", handleFn: func(context.Context, *aipapi.Call, sdk.PartMeta) error { disabled.Store(true); return nil },
			}}})
			candidates := []routing.AttemptCandidate{
				{Primary: routing.Primary{Backend: "backend-1", Model: "model-1"}, Key: "backend-1:model-1", Handicap: time.Hour, IsParallel: true},
				{Primary: routing.Primary{Backend: "backend-1", Model: "model-2"}, Key: "backend-1:model-2", IsParallel: true},
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			out, err := ex.tryOpenParallelGroup(ctx, req, candidates, nil, "", false)
			if out.ready != nil {
				defer out.ready.Dispose(t.Context(), nil)
			}
			wantOpens, wantExcluded := int64(0), 2
			if survivor {
				wantOpens, wantExcluded = 1, 1
			}
			if err != nil || (out.ready != nil) != survivor || backend.openCalls.Load() != wantOpens || req.progress.getFailures().ParallelFailure != nil || len(req.progress.excluded) != wantExcluded || budget.usedNow() != int(wantOpens) {
				t.Fatalf("parallel admin skip: ready=%v opens=%d err=%v budget=%d failures=%+v", out.ready, backend.openCalls.Load(), err, budget.usedNow(), req.progress.getFailures())
			}
		})
	}
}

func TestAdminBackend_ParallelRefundReplansAtAttemptCap(t *testing.T) {
	for _, scenario := range []string{"surviving-model", "all-admin-excluded"} {
		t.Run(scenario, func(t *testing.T) {
			ex, _, backend, aLegID := newAuthorityRuntimeTestExecutorWithStore(t, nil)
			backend.openFn = func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: "survivor"}, {Kind: aipapi.EventResponseFinished}}), nil
			}
			breaker := policy.NewCircuitBreakerPolicy(policy.NewCircuitBreakerState(policy.CircuitBreakerStateOptions{}), policy.CircuitBreakerOptions{FailureThreshold: 1, OpenDuration: time.Hour})
			ex.CandidateHealth = breaker
			var disabled atomic.Bool
			ex.AdminExclusions = func() routing.AdminExclusions {
				if !disabled.Load() {
					return routing.AdminExclusions{}
				}
				if scenario == "all-admin-excluded" {
					return routing.AdminExclusions{Backends: map[string]struct{}{"backend-1": {}}}
				}
				return routing.AdminExclusions{BackendModels: map[routing.BackendModel]struct{}{{Backend: "backend-1", Model: "model-1"}: {}}}
			}
			budget := &attemptBudget{max: 1}
			req := authorityOpenRequest(t, aLegID, budget)
			req.reqFacts.bus = hooks.New(hooks.Config{RequestPartHooks: []sdk.RequestPartHook{mockRequestPartHook{
				id: "admin-disable-first-arm", handleFn: func(context.Context, *aipapi.Call, sdk.PartMeta) error { disabled.Store(true); return nil },
			}}})
			req.reqFacts.baseline.Route.Selector = "backend-1:model-1!backend-1:model-2"
			var err error
			req.routeFacts.sel, err = routing.Parse(req.reqFacts.baseline.Route.Selector)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			out, err := ex.openNext(ctx, req)
			if out.ready != nil {
				defer out.ready.Dispose(t.Context(), nil)
			}
			if err != nil || out.ready != nil || backend.openCalls.Load() != 0 || budget.usedNow() != 0 {
				t.Fatalf("first arm must skip and refund: ready=%v opens=%d budget=%d err=%v", out.ready, backend.openCalls.Load(), budget.usedNow(), err)
			}
			failures := req.progress.getFailures()
			if failures.ParallelFailure != nil || failures.SwallowedUpstreamFailure != nil || len(breaker.UnhealthyCandidateKeys()) != 0 {
				t.Fatalf("administrative skip recorded a provider failure: %+v", failures)
			}
			if _, excluded := req.progress.excluded["backend-1:model-1"]; !excluded {
				t.Fatal("administratively skipped first arm was not excluded")
			}
			if _, excluded := req.progress.excluded["backend-1:model-2"]; excluded {
				t.Fatal("never-admitted sibling was permanently excluded")
			}
			out, err = ex.openNext(ctx, req)
			if out.ready != nil {
				defer out.ready.Dispose(t.Context(), nil)
			}
			if scenario == "all-admin-excluded" {
				if !errors.Is(err, routing.ErrNoEligibleCandidate) || out.ready != nil || backend.openCalls.Load() != 0 || budget.usedNow() != 0 || failures.ParallelFailure != nil {
					t.Fatalf("excluded route must stop without a provider attempt: ready=%v opens=%d budget=%d err=%v", out.ready, backend.openCalls.Load(), budget.usedNow(), err)
				}
				return
			}
			if err != nil || out.ready == nil {
				t.Fatalf("eligible model-2 lost after administrative refund: %v", err)
			}
			if out.ready.session.cand.Primary.Model != "model-2" || backend.openCalls.Load() != 1 || budget.usedNow() != 1 || budget.max != 1 || !budget.exhausted() {
				t.Fatalf("survivor must use exactly the sole attempt: model=%s opens=%d budget=%d max=%d", out.ready.session.cand.Primary.Model, backend.openCalls.Load(), budget.usedNow(), budget.max)
			}
		})
	}
}

func TestAdminBackendPreviouslyPlannedParallelCandidates(t *testing.T) {
	ex, _, _, aLegID := newAuthorityRuntimeTestExecutorWithStore(t, reservedAuthorityRecorder("admin-parallel"))
	// Both candidates were eligible at planning time. The first rejected arm
	// fast-forwards the delayed second arm, which must recheck current state.
	var reads atomic.Int32
	ex.AdminExclusions = func() routing.AdminExclusions {
		reads.Add(1)
		return routing.AdminExclusions{BackendModels: map[routing.BackendModel]struct{}{{Backend: "a", Model: "m"}: {}, {Backend: "b", Model: "m"}: {}}}
	}
	budget := &attemptBudget{max: 2}
	req := authorityOpenRequest(t, aLegID, budget)
	candidates := []routing.AttemptCandidate{
		{Primary: routing.Primary{Backend: "a", Model: "m"}, Key: "a:m", Handicap: time.Hour, IsParallel: true},
		{Primary: routing.Primary{Backend: "b", Model: "m"}, Key: "b:m", IsParallel: true},
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	out, err := ex.tryOpenParallelGroup(ctx, req, candidates, nil, "", false)
	if err != nil || out.ready != nil || reads.Load() != 2 {
		t.Fatalf("delayed rejection: %v %v reads=%d", out.ready, err, reads.Load())
	}
	if req.progress.getFailures().ParallelFailure != nil || len(req.progress.excluded) != 2 {
		t.Fatalf("admin exclusion reported as failure: %+v", req.progress.getFailures())
	}
	if budget.usedNow() != 0 || !budget.tryAcquire() {
		t.Fatal("administratively skipped arms consumed fallback budget")
	}
}
