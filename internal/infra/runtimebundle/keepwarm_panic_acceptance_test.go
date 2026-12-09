package runtimebundle_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/billingport"
	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/stdhttp"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/promptcache"
)

type quiescePanicController struct {
	started    chan string
	canceled   chan struct{}
	allowPanic chan struct{}
}

func (c quiescePanicController) Renew(ctx context.Context, req promptcache.RenewRequest) (promptcache.RenewResponse, error) {
	c.started <- req.OperationID
	<-ctx.Done()
	close(c.canceled)
	<-c.allowPanic
	panic("synthetic keep-warm panic")
}

func (quiescePanicController) Release(context.Context, promptcache.ReleaseRequest) error { return nil }

func TestKeepwarmPanicDuringQuiescePreservesPrimaryRequests(t *testing.T) {
	t.Parallel()
	testKeepwarmPanicDuringQuiesce(t, "test-diagnostics-secret")
}

func TestKeepwarmDoesNotRetainAccountingWithoutProtectedAdmin(t *testing.T) {
	t.Parallel()
	testKeepwarmPanicDuringQuiesce(t, "")
}

func testKeepwarmPanicDuringQuiesce(t *testing.T, secret string) {
	t.Helper()
	const child = "AIP_TEST_KEEPWARM_RUNTIME_PANIC"
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if os.Getenv(child) != "1" {
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$")
		cmd.Env = append(os.Environ(), child+"=1")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("keep-warm subprocess: %v\n%s", err, output)
		}
		return
	}

	base := processBaseConfig()
	base.Diagnostics.SharedSecret = secret
	base.Observability.Metrics.Enabled = true
	now := time.Now().UTC()
	persisted := make(chan billingport.ProviderMaintenanceUsage, 1)
	unconfirmed := make(chan string, 1)
	ps, err := runtimebundle.NewProcessServices(ctx, runtimebundle.ProcessServicesInput{
		Cfg: base, Log: testkit.DiscardLogger(),
		Opts: &runtimebundle.BuildOptions{
			PluginRegistry: stdFactoryCatalog(t),
			Testing:        runtimebundle.TestingOptions{Clock: func() time.Time { return now }},
			Production: runtimebundle.ProductionOptions{
				MaintenanceAccounting: billingport.ProviderMaintenanceUsageObserverFunc(func(ctx context.Context, usage billingport.ProviderMaintenanceUsage) error {
					if err := ctx.Err(); err != nil {
						unconfirmed <- usage.OperationID
						return err
					}
					persisted <- usage
					return nil
				}),
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ps.Close() })
	candidate := stubCandidateConfig(t, "primary", "primary-survived", "primary:stub-default",
		[]config.PluginConfig{{ID: "openai-responses", Enabled: true}})
	candidate.Diagnostics.SharedSecret = secret
	candidate.Observability.Metrics.Enabled = true
	gen, err := runtimebundle.CompileGeneration(ctx, runtimebundle.GenerationCompileInput{
		Process: ps, Candidate: candidate, Compose: stdhttp.ComposeStandardHTTP,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gen.Close() })
	if err := gen.StartPublished(ctx); err != nil {
		t.Fatal(err)
	}
	executor, ok := gen.ExecutorView().(*runtime.Executor)
	if !ok || executor.PromptCacheMaintenance == nil {
		t.Fatal("generation has no keep-warm maintenance port")
	}
	ctl := quiescePanicController{make(chan string, 1), make(chan struct{}), make(chan struct{})}
	allowPanic := sync.OnceFunc(func() { close(ctl.allowPanic) })
	t.Cleanup(allowPanic)
	const aLeg = "independent-maintenance-leg"
	executor.PromptCacheMaintenance.ArmCommittedTurn(runtime.PromptCacheCommittedTurn{
		ALegID: aLeg, BLegID: "source", BackendInstanceID: "maintenance", CanonicalModelID: "cache-model",
		CommittedSuccessful: true, Controller: ctl,
		ToolEvents: []aipapi.ToolEvent{{Kind: aipapi.ToolEventFinished, Category: aipapi.ToolCategoryOSCommand}},
		Observations: []promptcache.Observation{{
			ALegID: aLeg, BLegID: "source", BackendInstanceID: "maintenance", TargetID: "cache", GenerationID: "v1",
			Lifecycle: promptcache.LifecycleSlidingExpiry, Renewable: true, Handle: promptcache.Handle("handle"),
			Timing: promptcache.Timing{ObservedAt: now, ExpiresAt: new(now.Add(10 * time.Second))},
		}},
	})
	operation := waitKeepwarmAcceptance(ctx, t, ctl.started)
	done := make(chan error, 1)
	go func() { done <- gen.Quiesce(ctx) }()
	waitKeepwarmAcceptance(ctx, t, ctl.canceled)
	if body := postResponses(t, gen.Handler(), "stub-default"); !strings.Contains(body, "primary-survived") {
		t.Fatalf("concurrent primary response: %s", body)
	}
	select {
	case err := <-done:
		t.Fatalf("generation did not join the active renewal: %v", err)
	default:
	}
	allowPanic()
	if err := waitKeepwarmAcceptance(ctx, t, done); err != nil {
		t.Fatal(err)
	}
	if body := postResponses(t, gen.Handler(), "stub-default"); !strings.Contains(body, "primary-survived") {
		t.Fatalf("subsequent primary response: %s", body)
	}

	if got := waitKeepwarmAcceptance(ctx, t, unconfirmed); got != operation {
		t.Fatalf("initial delivery attempted operation %q, want %q", got, operation)
	}
	if secret == "" {
		rec := httptest.NewRecorder()
		gen.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin/keepwarm/reconciliation", nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("reconciliation mounted without diagnostics protection: %d", rec.Code)
		}
		assertAccountingGauges(t, ps, 0, 0)
		return
	}
	assertAccountingGauges(t, ps, 1, 1.0/128)
	if err := gen.Close(); err != nil {
		t.Fatal(err)
	}
	replacement, err := runtimebundle.CompileGeneration(ctx, runtimebundle.GenerationCompileInput{
		Process: ps, Candidate: candidate, Compose: stdhttp.ComposeStandardHTTP,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = replacement.Close() })
	if err := replacement.StartPublished(ctx); err != nil {
		t.Fatal(err)
	}
	if next := replacement.ExecutorView(); next == executor {
		t.Fatal("test did not replace the generation")
	}
	assertAccountingGauges(t, ps, 1, 1.0/128)

	serveAdmin := func(method, path, auth, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/admin/keepwarm/reconciliation"+path, strings.NewReader(body))
		req.Header.Set("X-AIP-Diagnostics-Secret", auth)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		replacement.Handler().ServeHTTP(rec, req)
		return rec
	}
	if rec := serveAdmin(http.MethodGet, "", "wrong", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("unauthenticated reconciliation listing: %d", rec.Code)
	}
	if rec := serveAdmin(http.MethodPost, "", secret, ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("global reconciliation route must be read-only: %d", rec.Code)
	}
	rec := serveAdmin(http.MethodGet, "", secret, "")
	var pending []map[string]string
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("discovery after replacement: status=%d body=%s", rec.Code, rec.Body)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &pending); err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || len(pending[0]) != 3 || pending[0]["operation_id"] != operation ||
		pending[0]["a_leg_id"] != aLeg || pending[0]["disposition"] != "usage_unknown" {
		t.Fatalf("unexpected pending entries: %v", pending)
	}
	body, err := json.Marshal(map[string]string{"operation_id": operation})
	if err != nil {
		t.Fatal(err)
	}
	if rec := serveAdmin(http.MethodPost, "/other-leg", secret, string(body)); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-leg replay: status=%d body=%s", rec.Code, rec.Body)
	}
	if rec := serveAdmin(http.MethodPost, "/"+pending[0]["a_leg_id"], secret, string(body)); rec.Code != http.StatusNoContent {
		t.Fatalf("operator replay: status=%d body=%s", rec.Code, rec.Body)
	}
	assertAccountingGauges(t, ps, 0, 0)
	if rec := serveAdmin(http.MethodGet, "", secret, ""); rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Fatalf("discovery after confirmed delivery: status=%d body=%s", rec.Code, rec.Body)
	}
	usage := waitKeepwarmAcceptance(ctx, t, persisted)
	unknown := billingport.ProviderMaintenanceEvidence{
		Source:    billingport.ProviderMaintenanceSourceUnavailable,
		Authority: billingport.ProviderMaintenanceAuthorityUnavailable,
		DedupeKey: operation,
	}
	if usage.OperationID != operation || usage.ALegID != aLeg || usage.Evidence != unknown {
		t.Fatalf("ambiguous usage was not recorded without quantities: %+v", usage)
	}
}

func assertAccountingGauges(t *testing.T, process *runtimebundle.ProcessServices, pending, utilization float64) {
	t.Helper()
	families, err := process.Metrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]float64{
		"aip_prompt_cache_keepwarm_accounting_pending":              pending,
		"aip_prompt_cache_keepwarm_accounting_capacity_utilization": utilization,
	}
	for _, family := range families {
		name := family.GetName()
		value, ok := want[name]
		if !ok {
			continue
		}
		series := family.GetMetric()
		if len(series) != 1 || len(series[0].GetLabel()) != 0 || series[0].GetGauge() == nil || series[0].GetGauge().GetValue() != value {
			t.Errorf("%s must be a single unlabeled gauge with value %g, got %v", name, value, series)
		}
		delete(want, name)
	}
	if len(want) != 0 {
		t.Fatalf("missing accounting gauges: %v", want)
	}
}

func waitKeepwarmAcceptance[T any](ctx context.Context, t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-ctx.Done():
		t.Fatalf("keep-warm acceptance checkpoint: %v", ctx.Err())
		var zero T
		return zero
	}
}
