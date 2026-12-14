// Terminal-decision lifecycle projection/withdrawal and provider integration through the bundle.

package runtimebundle_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/config"
	coreruntime "github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/infra/runtimehost"
	"github.com/aiproxer/aiproxer/internal/stdhttp"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	"github.com/aiproxer/aiproxer/internal/testkit"
	aipfeature "github.com/aiproxer/aiproxer/pkg/aipsdk/feature"
	aipplugin "github.com/aiproxer/aiproxer/pkg/aipsdk/plugin"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/terminaldecision"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// terminalDecisionGenerationProjection is the narrow immutable generation
// surface required by Task 5.1. The projection is intentionally discovered
// from the published request plane rather than through a generic dependency
// getter or process registry.
type terminalDecisionGenerationProjection interface {
	TerminalDecisionProvider() terminaldecision.Provider
}

type terminalDecisionTestProvider struct {
	id     string
	calls  atomic.Int32
	inputs chan terminaldecision.Input
}

func (p *terminalDecisionTestProvider) ID() string { return p.id }

func (p *terminalDecisionTestProvider) Decide(_ context.Context, in terminaldecision.Input) (terminaldecision.Decision, error) {
	p.calls.Add(1)
	if p.inputs != nil {
		select {
		case p.inputs <- in:
		default:
		}
	}
	return terminaldecision.Decision{
		Kind:       terminaldecision.DecisionAllowStop,
		ReasonCode: "test-allow",
	}, nil
}

type terminalDecisionFeatureFixture struct {
	process       *runtimebundle.ProcessServices
	firstFactory  string
	secondFactory string
	first         *terminalDecisionTestProvider
	second        *terminalDecisionTestProvider
	invalid       *terminalDecisionTestProvider
}

func newTerminalDecisionFeatureFixture(t *testing.T) *terminalDecisionFeatureFixture {
	t.Helper()
	registry := stdFactoryCatalog(t)
	fixture := &terminalDecisionFeatureFixture{
		firstFactory:  "terminal-decision-red-first",
		secondFactory: "terminal-decision-red-second",
		first:         &terminalDecisionTestProvider{id: "terminal-red.first"},
		second:        &terminalDecisionTestProvider{id: "terminal-red.second"},
		invalid:       &terminalDecisionTestProvider{id: ""},
	}
	register := func(factoryID string, provider terminaldecision.Provider) {
		t.Helper()
		err := registry.RegisterFeature(factoryID, func(yaml.Node) (aipfeature.FeatureBundle, error) {
			cs := aipfeature.NewContributionSet()
			if err := aipfeature.Contribute(cs, aipfeature.PlaneTerminalDecisionProvider, factoryID, provider); err != nil {
				return aipfeature.FeatureBundle{}, err
			}
			return aipfeature.BundleFromPlanes(cs.Freeze(), nil), nil
		})
		if err != nil {
			t.Fatalf("RegisterFeature(%q): %v", factoryID, err)
		}
	}
	register(fixture.firstFactory, fixture.first)
	register(fixture.secondFactory, fixture.second)
	register("terminal-decision-red-invalid", fixture.invalid)

	ps, err := runtimebundle.NewProcessServices(context.Background(), runtimebundle.ProcessServicesInput{
		Cfg:  processBaseConfig(),
		Log:  testkit.DiscardLogger(),
		Opts: &runtimebundle.BuildOptions{PluginRegistry: registry},
		Tracing: runtimebundle.ProcessTracing{
			Shutdown: func(context.Context) error { return nil },
		},
	})
	if err != nil {
		t.Fatalf("NewProcessServices: %v", err)
	}
	t.Cleanup(func() { _ = ps.Close() })
	fixture.process = ps
	return fixture
}

func terminalDecisionCandidate(t *testing.T, factoryID string, enabled bool) *config.Config {
	t.Helper()
	cfg := stubCandidateConfig(t, "terminal-decision-backend", "terminal-decision-text", "terminal-decision-backend:stub-default", []config.PluginConfig{
		{ID: "openai-responses", Enabled: true},
	})
	if factoryID != "" {
		cfg.Plugins.Features = []config.PluginConfig{{
			Kind:    factoryID,
			ID:      "terminal-decision-feature",
			Enabled: enabled,
			Config:  genYAMLNode(t, "{}"),
		}}
	}
	if err := config.Validate(cfg); err != nil {
		t.Fatalf("validate candidate: %v", err)
	}
	return cfg
}

func compileTerminalDecisionGeneration(t *testing.T, ps *runtimebundle.ProcessServices, candidate *config.Config) runtimebundle.GenerationRuntime {
	t.Helper()
	bundle, err := runtimebundle.CompileGeneration(context.Background(), runtimebundle.GenerationCompileInput{
		Process:   ps,
		Candidate: candidate,
		Compose:   stdhttp.ComposeStandardHTTP,
	})
	if err != nil {
		t.Fatalf("CompileGeneration: %v", err)
	}
	return bundle
}

func publishTerminalDecisionBundle(t *testing.T, m *runtimehost.Manager, label string, bundle runtimebundle.GenerationRuntime) *runtimehost.Generation {
	t.Helper()
	g := m.PrepareRequestPlane(label, bundle)
	if err := m.Publish(g); err != nil {
		t.Fatalf("Publish(%s): %v", label, err)
	}
	return g
}

func projectedTerminalDecisionProvider(t *testing.T, lease *runtimehost.Lease) terminaldecision.Provider {
	t.Helper()
	if lease == nil || lease.RequestPlane() == nil {
		t.Fatal("admitted request has no immutable request plane")
	}
	projection, ok := lease.RequestPlane().(terminalDecisionGenerationProjection)
	if !ok {
		t.Fatal("published generation is missing TerminalDecisionProvider() projection")
	}
	return projection.TerminalDecisionProvider()
}

func TestTerminalDecisionLifecycle_InvalidCandidateLeavesLastGoodGenerationServing(t *testing.T) {
	t.Parallel()
	fixture := newTerminalDecisionFeatureFixture(t)
	m := runtimehost.NewManager(4, nil)
	good := compileTerminalDecisionGeneration(t, fixture.process, terminalDecisionCandidate(t, fixture.firstFactory, true))
	g1 := publishTerminalDecisionBundle(t, m, "terminal-good", good)
	lease, ok := m.Acquire()
	if !ok {
		t.Fatal("Acquire good generation")
	}
	t.Cleanup(lease.Release)

	_, err := runtimebundle.CompileGeneration(context.Background(), runtimebundle.GenerationCompileInput{
		Process:   fixture.process,
		Candidate: terminalDecisionCandidate(t, "terminal-decision-red-invalid", true),
		Compose:   stdhttp.ComposeStandardHTTP,
	})
	if err == nil {
		t.Fatal("invalid provider candidate unexpectedly compiled")
	}
	if m.Active() != g1 {
		t.Fatal("failed candidate replaced last-good generation")
	}
	if got := projectedTerminalDecisionProvider(t, lease); got != fixture.first {
		t.Fatalf("admitted request provider=%p want first=%p", got, fixture.first)
	}
	body := postResponses(t, lease.Handler(), "stub-default")
	if body == "" {
		t.Fatal("last-good generation returned an empty response")
	}

	lease.Release()
	if err := m.ShutdownDetached(context.Background()); err != nil {
		t.Fatalf("ShutdownDetached: %v", err)
	}
}

func TestTerminalDecisionLifecycle_ReloadAndDisableKeepAdmittedProviderImmutable(t *testing.T) {
	t.Parallel()
	fixture := newTerminalDecisionFeatureFixture(t)
	m := runtimehost.NewManager(4, nil)
	first := compileTerminalDecisionGeneration(t, fixture.process, terminalDecisionCandidate(t, fixture.firstFactory, true))
	g1 := publishTerminalDecisionBundle(t, m, "terminal-first", first)
	oldLease, ok := m.Acquire()
	if !ok {
		t.Fatal("Acquire first generation")
	}
	t.Cleanup(oldLease.Release)
	if got := projectedTerminalDecisionProvider(t, oldLease); got != fixture.first {
		t.Fatalf("first admitted provider=%p want %p", got, fixture.first)
	}

	second := compileTerminalDecisionGeneration(t, fixture.process, terminalDecisionCandidate(t, fixture.secondFactory, true))
	g2 := publishTerminalDecisionBundle(t, m, "terminal-second", second)
	newLease, ok := m.Acquire()
	if !ok {
		t.Fatal("Acquire second generation")
	}
	t.Cleanup(newLease.Release)
	if got := projectedTerminalDecisionProvider(t, oldLease); got != fixture.first {
		t.Fatalf("reload mutated admitted provider=%p want first=%p", got, fixture.first)
	}
	if got := projectedTerminalDecisionProvider(t, newLease); got != fixture.second {
		t.Fatalf("new admitted provider=%p want second=%p", got, fixture.second)
	}

	disabled := compileTerminalDecisionGeneration(t, fixture.process, terminalDecisionCandidate(t, "", false))
	g3 := publishTerminalDecisionBundle(t, m, "terminal-disabled", disabled)
	disabledLease, ok := m.Acquire()
	if !ok {
		t.Fatal("Acquire disabled generation")
	}
	t.Cleanup(disabledLease.Release)
	if got := projectedTerminalDecisionProvider(t, disabledLease); got != nil {
		t.Fatalf("disabled generation provider=%p want nil", got)
	}
	if got := projectedTerminalDecisionProvider(t, oldLease); got != fixture.first {
		t.Fatalf("old admitted provider changed after disable=%p want first=%p", got, fixture.first)
	}
	if m.Active() != g3 || g1 == g2 || g2 == g3 {
		t.Fatal("reload did not publish distinct immutable generations")
	}

	oldLease.Release()
	newLease.Release()
	disabledLease.Release()
	if err := m.ShutdownDetached(context.Background()); err != nil {
		t.Fatalf("ShutdownDetached: %v", err)
	}
}

func TestTerminalDecisionLifecycle_CandidateActivationFailureUnwindsResourcesInReverseOrder(t *testing.T) {
	t.Parallel()
	fixture := newTerminalDecisionFeatureFixture(t)
	var mu sync.Mutex
	var order []string
	lifecycle := func(name string) aipplugin.Lifecycle {
		return &terminalDecisionLifecycleResource{name: name, mu: &mu, order: &order}
	}

	_, err := runtimebundle.CompileGeneration(context.Background(), runtimebundle.GenerationCompileInput{
		Process:   fixture.process,
		Candidate: terminalDecisionCandidate(t, fixture.firstFactory, true),
		CandidateOpts: &runtimebundle.BuildOptions{
			FeatureLifecycles: []aipplugin.Lifecycle{lifecycle("first"), lifecycle("second")},
		},
		Compose: stdhttp.ComposeStandardHTTP,
		FaultInject: runtimebundle.CandidateFaultInject{
			After: "activate",
		},
	})
	if err == nil {
		t.Fatal("activation fault unexpectedly compiled")
	}
	mu.Lock()
	got := append([]string(nil), order...)
	mu.Unlock()
	want := []string{"start:first", "start:second", "stop:second", "stop:first"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("provider-bearing candidate cleanup order=%v want %v", got, want)
	}
}

type terminalDecisionLifecycleResource struct {
	name  string
	mu    *sync.Mutex
	order *[]string
}

func (r *terminalDecisionLifecycleResource) Start(context.Context) error {
	r.mu.Lock()
	*r.order = append(*r.order, "start:"+r.name)
	r.mu.Unlock()
	return nil
}

func (r *terminalDecisionLifecycleResource) Stop(context.Context) error {
	r.mu.Lock()
	*r.order = append(*r.order, "stop:"+r.name)
	r.mu.Unlock()
	return nil
}

func (*terminalDecisionLifecycleResource) SafeUnderCandidateOverlap() bool { return true }

type terminalDecisionWithdrawalPlane struct {
	mu           sync.Mutex
	events       []string
	quiesced     chan struct{}
	closed       chan struct{}
	quiescedOnce sync.Once
	closedOnce   sync.Once
}

func newTerminalDecisionWithdrawalPlane() *terminalDecisionWithdrawalPlane {
	return &terminalDecisionWithdrawalPlane{
		quiesced: make(chan struct{}),
		closed:   make(chan struct{}),
	}
}

func (p *terminalDecisionWithdrawalPlane) Handler() http.Handler {
	return http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
}

func (p *terminalDecisionWithdrawalPlane) Quiesce(context.Context) error {
	p.mu.Lock()
	p.events = append(p.events, "quiesce")
	p.mu.Unlock()
	p.quiescedOnce.Do(func() { close(p.quiesced) })
	return nil
}

func (p *terminalDecisionWithdrawalPlane) Close() error {
	p.mu.Lock()
	p.events = append(p.events, "close")
	p.mu.Unlock()
	p.closedOnce.Do(func() { close(p.closed) })
	return nil
}

func (p *terminalDecisionWithdrawalPlane) snapshotEvents() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.events...)
}

func TestTerminalDecisionLifecycle_WithdrawalQuiescesDrainsAndClosesBeforeProcessRelease(t *testing.T) {
	t.Parallel()
	process := newProcessForGeneration(t)
	plane := newTerminalDecisionWithdrawalPlane()
	m := runtimehost.NewManager(2, nil)
	g := m.PrepareRequestPlane("terminal-withdrawal", plane)
	if err := m.Publish(g); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	requestLease, ok := m.Acquire()
	if !ok {
		t.Fatal("Acquire request lease")
	}
	continuationPin, ok := requestLease.RetainPin(runtimehost.PinProvider)
	if !ok {
		requestLease.Release()
		t.Fatal("RetainPin continuation lease")
	}

	// Withdrawal first stops admission and detaches the active generation. The
	// retained request and continuation leases keep the generation open while
	// quiesce is allowed to run.
	m.BeginShutdown()
	if _, ok := m.Acquire(); ok {
		t.Fatal("withdrawn manager admitted a new request")
	}
	if detached := m.DetachActive(); detached != g {
		t.Fatal("withdrawal detached the wrong generation")
	}

	retireDone := make(chan error, 1)
	go func() {
		_, err := m.RetireGeneration(context.Background(), g)
		retireDone <- err
	}()

	select {
	case <-plane.quiesced:
	case <-time.After(2 * time.Second):
		t.Fatal("generation was not quiesced")
	}
	select {
	case <-plane.closed:
		t.Fatal("generation closed before retained request/continuation leases drained")
	default:
	}
	deadline := time.Now().Add(2 * time.Second)
	for g.Lifecycle() != runtimehost.GenQuiesced && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := g.Lifecycle(); got != runtimehost.GenQuiesced {
		t.Fatalf("lifecycle=%v want GenQuiesced while leases remain", got)
	}
	if process.Closed() {
		t.Fatal("process dependency released during generation quiesce/drain")
	}

	requestLease.Release()
	select {
	case <-plane.closed:
		t.Fatal("generation closed before continuation lease drained")
	default:
	}
	continuationPin.Release()

	select {
	case err := <-retireDone:
		if err != nil {
			t.Fatalf("RetireGeneration: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("generation retirement did not complete after leases drained")
	}
	select {
	case <-plane.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("generation resource was not closed")
	}
	if got := plane.snapshotEvents(); len(got) < 2 || got[0] != "quiesce" || got[1] != "close" {
		t.Fatalf("withdrawal events=%v want quiesce then close", got)
	}
	if process.Closed() {
		t.Fatal("process dependency released by generation retirement")
	}

	if err := m.ShutdownDetached(context.Background()); err != nil {
		t.Fatalf("final ShutdownDetached: %v", err)
	}
	if err := process.Close(); err != nil {
		t.Fatalf("process close: %v", err)
	}
}

var (
	_ runtimehost.PublishedRequestPlane = (*terminalDecisionWithdrawalPlane)(nil)
	_ runtimehost.QuiesceCloser         = (*terminalDecisionWithdrawalPlane)(nil)
	_ runtimehost.OwnedCloser           = (*terminalDecisionWithdrawalPlane)(nil)
)

type terminalDecisionIntegrationProvider struct {
	id       string
	decideFn func(int32, terminaldecision.Input) terminaldecision.Decision
	calls    atomic.Int32
	inputs   chan terminaldecision.Input
}

func (p *terminalDecisionIntegrationProvider) ID() string { return p.id }

func (p *terminalDecisionIntegrationProvider) Decide(_ context.Context, in terminaldecision.Input) (terminaldecision.Decision, error) {
	n := p.calls.Add(1)
	if p.inputs != nil {
		p.inputs <- in
	}
	return p.decideFn(n, in), nil
}

type sealingIntegrationProvider struct {
	id          string
	idCalls     atomic.Int32
	decideCalls atomic.Int32
	sealed      atomic.Bool
}

func (p *sealingIntegrationProvider) ID() string {
	if p.sealed.Load() {
		panic("provider ID() invoked after sealing / on request hot path")
	}
	p.idCalls.Add(1)
	return p.id
}

func (p *sealingIntegrationProvider) Decide(context.Context, terminaldecision.Input) (terminaldecision.Decision, error) {
	p.decideCalls.Add(1)
	return terminaldecision.Decision{
		Kind:       terminaldecision.DecisionAllowStop,
		ReasonCode: "test-stop",
	}, nil
}

func TestTerminalDecisionProviderFeatureIntegrationAndRemoval(t *testing.T) {
	t.Parallel()

	t.Run("allow-stop reaches core terminal finalization", func(t *testing.T) {
		provider := &terminalDecisionIntegrationProvider{
			id: "terminal-integration.allow-stop",
			decideFn: func(_ int32, _ terminaldecision.Input) terminaldecision.Decision {
				return terminaldecision.Decision{Kind: terminaldecision.DecisionAllowStop, ReasonCode: "test-allow"}
			},
		}
		bundle := compileIntegrationProviderGeneration(t, provider)
		body := postResponses(t, bundle.Handler(), "stub-default")
		if got := provider.calls.Load(); got != 1 {
			t.Fatalf("provider calls = %d, want one terminal evaluation", got)
		}
		if body == "" {
			t.Fatal("allow-stop request returned an empty response")
		}
	})

	t.Run("continue invokes core continuation transaction and publishes B2", func(t *testing.T) {
		provider := &terminalDecisionIntegrationProvider{
			id:     "terminal-integration.continue",
			inputs: make(chan terminaldecision.Input, 2),
			decideFn: func(n int32, _ terminaldecision.Input) terminaldecision.Decision {
				if n == 1 {
					return terminaldecision.Decision{
						Kind:       terminaldecision.DecisionContinue,
						ReasonCode: "test-continue",
						Continue: &terminaldecision.ContinuationIntent{
							TrajectoryRef: "test-trajectory",
							ControlRef:    "test-control",
							Instruction:   "continue the in-scope test task",
							Provenance:    "internal-control",
							ReasonCode:    "test-continue",
						},
					}
				}
				return terminaldecision.Decision{Kind: terminaldecision.DecisionAllowStop, ReasonCode: "test-allow"}
			},
		}
		bundle := compileIntegrationProviderGeneration(t, provider)
		body := postResponses(t, bundle.Handler(), "stub-default")
		if got := provider.calls.Load(); got != 2 {
			t.Fatalf("provider calls = %d, want B1 and B2 terminal evaluations", got)
		}
		first, second := <-provider.inputs, <-provider.inputs
		if first.Request.BLegID == "" || first.Request.BLegID == second.Request.BLegID {
			t.Fatalf("continuation did not publish a distinct B2 leg: B1=%q B2=%q", first.Request.BLegID, second.Request.BLegID)
		}
		if body == "" {
			t.Fatal("continued request returned an empty response")
		}
	})

	t.Run("removing registration preserves no-provider behavior", func(t *testing.T) {
		provider := &terminalDecisionIntegrationProvider{
			id: "terminal-integration.removed",
			decideFn: func(_ int32, _ terminaldecision.Input) terminaldecision.Decision {
				return terminaldecision.Decision{Kind: terminaldecision.DecisionAllowStop}
			},
		}
		// 1. Compile enabled provider generation and execute one request; Decide count becomes one.
		registry := stdFactoryCatalog(t)
		factoryID := "terminal-decision-removal-test"
		require.NoError(t, registry.RegisterFeature(factoryID, func(yaml.Node) (aipfeature.FeatureBundle, error) {
			return testkit.FeatureBundle(t, factoryID, func(cs *aipfeature.ContributionSet) error {
				return aipfeature.Contribute(cs, aipfeature.PlaneTerminalDecisionProvider, factoryID, terminaldecision.Provider(provider))
			}, nil), nil
		}))
		process, err := runtimebundle.NewProcessServices(context.Background(), runtimebundle.ProcessServicesInput{
			Cfg:  processBaseConfig(),
			Log:  testkit.DiscardLogger(),
			Opts: &runtimebundle.BuildOptions{PluginRegistry: registry},
			Tracing: runtimebundle.ProcessTracing{
				Shutdown: func(context.Context) error { return nil },
			},
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = process.Close() })

		var capturedEnabled httpcontract.TerminalDecisionPolicyInput
		bundle1, err := runtimebundle.CompileGeneration(context.Background(), runtimebundle.GenerationCompileInput{
			Process:   process,
			Candidate: terminalDecisionCandidate(t, factoryID, true),
			Compose: func(ctx context.Context, cfg *config.Config, log *slog.Logger, in httpcontract.StandardHTTPInput) (http.Handler, error) {
				capturedEnabled = in.Operations.TerminalDecisionPolicy
				return stdhttp.ComposeStandardHTTP(ctx, cfg, log, in)
			},
		})
		require.NoError(t, err)

		ctx := context.Background()
		known1, avail1, err1 := capturedEnabled.FeatureStatus(ctx, "terminal-decision")
		require.NoError(t, err1)
		assert.True(t, known1)
		assert.True(t, avail1)
		assert.True(t, capturedEnabled.GenerationDefault("terminal-decision"))

		body1 := postResponses(t, bundle1.Handler(), "stub-default")
		require.NotEmpty(t, body1)
		require.Equal(t, int32(1), provider.calls.Load())
		require.NoError(t, bundle1.Close())

		// 2. Compile replacement generation using same process with feature absent/disabled.
		var capturedReplacement httpcontract.TerminalDecisionPolicyInput
		bundle2, err := runtimebundle.CompileGeneration(context.Background(), runtimebundle.GenerationCompileInput{
			Process:   process,
			Candidate: terminalDecisionCandidate(t, "", false),
			Compose: func(ctx context.Context, cfg *config.Config, log *slog.Logger, in httpcontract.StandardHTTPInput) (http.Handler, error) {
				capturedReplacement = in.Operations.TerminalDecisionPolicy
				return stdhttp.ComposeStandardHTTP(ctx, cfg, log, in)
			},
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = bundle2.Close() })

		known2, avail2, err2 := capturedReplacement.FeatureStatus(ctx, "terminal-decision")
		require.NoError(t, err2)
		assert.True(t, known2)
		assert.False(t, avail2)
		assert.False(t, capturedReplacement.GenerationDefault("terminal-decision"))

		known2Unk, avail2Unk, err2Unk := capturedReplacement.FeatureStatus(ctx, "unknown-feature")
		require.NoError(t, err2Unk)
		assert.False(t, known2Unk)
		assert.False(t, avail2Unk)
		assert.False(t, capturedReplacement.GenerationDefault("unknown-feature"))

		assert.Same(t, process.StandardFeatures.TerminalDecisionPolicy(), capturedEnabled.Store)
		assert.Same(t, process.StandardFeatures.TerminalDecisionPolicy(), capturedReplacement.Store)

		// 3. Assert replacement TerminalDecisionProvider() is nil.
		genBundle, ok := bundle2.(*runtimebundle.GenerationBundle)
		require.True(t, ok)
		assert.Nil(t, genBundle.TerminalDecisionProvider())

		// 5. Execute replacement request and assert baseline response contains terminal-decision-text.
		body2 := postResponses(t, bundle2.Handler(), "stub-default")
		if !strings.Contains(body2, "terminal-decision-text") {
			t.Fatalf("no-provider behavior changed: response missing baseline text: %s", body2)
		}
		// 6. Assert removed provider Decide count remains one.
		if got := provider.calls.Load(); got != 1 {
			t.Fatalf("removed provider calls = %d, want exactly one", got)
		}
	})
}

func TestTerminalDecisionProvider_RequestPathUsesFrozenIdentityWithoutCallingID(t *testing.T) {
	t.Parallel()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	provider := &sealingIntegrationProvider{
		id: "sealed-hot-path-provider",
	}

	registry := stdFactoryCatalog(t)
	factoryID := "terminal-decision-sealed-provider"
	require.NoError(t, registry.RegisterFeature(factoryID, func(yaml.Node) (aipfeature.FeatureBundle, error) {
		return testkit.FeatureBundle(t, factoryID, func(cs *aipfeature.ContributionSet) error {
			return aipfeature.Contribute(cs, aipfeature.PlaneTerminalDecisionProvider, factoryID, terminaldecision.Provider(provider))
		}, nil), nil
	}))
	process, err := runtimebundle.NewProcessServices(context.Background(), runtimebundle.ProcessServicesInput{
		Cfg:  processBaseConfig(),
		Log:  logger,
		Opts: &runtimebundle.BuildOptions{PluginRegistry: registry},
		Tracing: runtimebundle.ProcessTracing{
			Shutdown: func(context.Context) error { return nil },
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = process.Close() })

	bundle, err := runtimebundle.CompileGeneration(context.Background(), runtimebundle.GenerationCompileInput{
		Process:   process,
		Candidate: terminalDecisionCandidate(t, factoryID, true),
		Compose:   stdhttp.ComposeStandardHTTP,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = bundle.Close() })

	idCallsBefore := provider.idCalls.Load()
	require.Greater(t, idCallsBefore, int32(0), "ID() must be called during composition")

	// Set sealed=true so any later ID call panics.
	provider.sealed.Store(true)

	// Execute real request through compiled generation
	body := postResponses(t, bundle.Handler(), "stub-default")
	require.NotEmpty(t, body)

	// Assert ID call count did not increase
	assert.Equal(t, idCallsBefore, provider.idCalls.Load(), "ID() must not be called during request execution")
	// Assert Decide count is exactly one
	assert.Equal(t, int32(1), provider.decideCalls.Load(), "Decide() must be called exactly once")

	// Parse each JSON log line into map[string]any to find terminal_decision_evaluation record
	var evalRecords []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(logBuf.String()), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var record map[string]any
		err := json.Unmarshal([]byte(line), &record)
		require.NoError(t, err, "log line should be valid JSON: %s", line)
		if record["msg"] == "terminal_decision_evaluation" {
			evalRecords = append(evalRecords, record)
		}
	}
	require.Len(t, evalRecords, 1, "exactly one terminal_decision_evaluation log record expected")
	assert.Equal(t, "sealed-hot-path-provider", evalRecords[0]["provider_id"])
}

func TestTerminalDecisionGeneratedCandidateSuccessThroughCompileGeneration(t *testing.T) {
	t.Parallel()

	// 1. Process/base config has no terminal provider.
	ps := newProcessForGeneration(t)

	// 2. Build a generated candidate frozen set using normal feature.NewContributionSet, feature.Contribute, and Freeze.
	// 3. Candidate provider has ID generated-candidate-provider and Decide counter.
	provider := &sealingIntegrationProvider{
		id: "generated-candidate-provider",
	}
	candSrc := aipfeature.NewContributionSet()
	require.NoError(t, aipfeature.Contribute(candSrc, aipfeature.PlaneTerminalDecisionProvider, "cand-plugin", terminaldecision.Provider(provider)))
	candFrozen := candSrc.Freeze()

	// 7. Candidate frozen identity before compile is exactly generated-candidate-provider.
	candID, hasID := aipfeature.FrozenIdentity(candFrozen, aipfeature.PlaneTerminalDecisionProvider)
	require.True(t, hasID)
	require.Equal(t, "generated-candidate-provider", candID)

	// 4. Pass frozen set through CandidateOpts.FeaturePlanes, wrapping Compose to capture httpcontract.StandardHTTPInput.
	var capturedInput httpcontract.StandardHTTPInput
	cfg := terminalDecisionCandidate(t, "", false)
	bundle, err := runtimebundle.CompileGeneration(context.Background(), runtimebundle.GenerationCompileInput{
		Process:   ps,
		Candidate: cfg,
		CandidateOpts: &runtimebundle.BuildOptions{
			FeaturePlanes: candFrozen,
		},
		Compose: func(ctx context.Context, cfg *config.Config, log *slog.Logger, in httpcontract.StandardHTTPInput) (http.Handler, error) {
			capturedInput = in
			return stdhttp.ComposeStandardHTTP(ctx, cfg, log, in)
		},
	})
	// 5. Compile succeeds.
	require.NoError(t, err)
	t.Cleanup(func() { _ = bundle.Close() })

	// Inspect the compiled executor snapshot behind the composer input's narrow
	// ExecutorView.
	require.NotNil(t, capturedInput.Core.Executor)
	composerExec, ok := capturedInput.Core.Executor.(*coreruntime.Executor)
	require.True(t, ok, "composer input must carry the concrete executor")
	snapshot := composerExec.RuntimeSnapshot
	require.NotNil(t, snapshot)

	id, ok := snapshot.TerminalDecisionProviderIdentity()
	assert.True(t, ok)
	assert.Equal(t, "generated-candidate-provider", id)
	assert.Equal(t, terminaldecision.Provider(provider), snapshot.TerminalDecisionProvider())

	// 6. generation.TerminalDecisionProvider() is the same provider instance.
	genProj, ok := bundle.(*runtimebundle.GenerationBundle)
	require.True(t, ok)
	require.Equal(t, terminaldecision.Provider(provider), genProj.TerminalDecisionProvider())

	// 8. Decide count is zero after compile.
	require.Equal(t, int32(0), provider.decideCalls.Load())

	// Seal provider so any future ID() calls will panic on request path.
	idCallsBefore := provider.idCalls.Load()
	provider.sealed.Store(true)

	// 9. Execute a request and assert Decide count becomes one and response completes.
	body := postResponses(t, bundle.Handler(), "stub-default")
	require.NotEmpty(t, body)
	assert.Equal(t, idCallsBefore, provider.idCalls.Load(), "ID() must not be called during request execution")
	require.Equal(t, int32(1), provider.decideCalls.Load())

	// 10. Compile a malformed/conflicting candidate afterward and assert the successful prior generation remains usable.
	conflictCandSrc := aipfeature.NewContributionSet()
	provConflict1 := &sealingIntegrationProvider{id: "conflicting-provider-1"}
	provConflict2 := &sealingIntegrationProvider{id: "conflicting-provider-2"}
	require.NoError(t, aipfeature.Contribute(conflictCandSrc, aipfeature.PlaneTerminalDecisionProvider, "conflict-1", terminaldecision.Provider(provConflict1)))
	require.Error(t, aipfeature.Contribute(conflictCandSrc, aipfeature.PlaneTerminalDecisionProvider, "conflict-2", terminaldecision.Provider(provConflict2)))

	// Now try compiling with candidate planes that conflict with an enabled feature
	registry := stdFactoryCatalog(t)
	featFactory := "feature-conflict-factory"
	require.NoError(t, registry.RegisterFeature(featFactory, func(yaml.Node) (aipfeature.FeatureBundle, error) {
		return testkit.FeatureBundle(t, featFactory, func(cs *aipfeature.ContributionSet) error {
			return aipfeature.Contribute(cs, aipfeature.PlaneTerminalDecisionProvider, featFactory, terminaldecision.Provider(provConflict1))
		}, nil), nil
	}))
	psConflict, err := runtimebundle.NewProcessServices(context.Background(), runtimebundle.ProcessServicesInput{
		Cfg:  processBaseConfig(),
		Log:  testkit.DiscardLogger(),
		Opts: &runtimebundle.BuildOptions{PluginRegistry: registry},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = psConflict.Close() })

	cfgConflict := terminalDecisionCandidate(t, featFactory, true) // has provConflict1
	_, errConflict := runtimebundle.CompileGeneration(context.Background(), runtimebundle.GenerationCompileInput{
		Process:   psConflict,
		Candidate: cfgConflict,
		CandidateOpts: &runtimebundle.BuildOptions{
			FeaturePlanes: candFrozen, // has provider -> conflict
		},
		Compose: stdhttp.ComposeStandardHTTP,
	})
	require.Error(t, errConflict)
	require.ErrorIs(t, errConflict, aipfeature.ErrExclusiveConflict)

	// Prior generation remains usable
	bodyAfter := postResponses(t, bundle.Handler(), "stub-default")
	require.NotEmpty(t, bodyAfter)
	assert.Equal(t, idCallsBefore, provider.idCalls.Load(), "ID() must not be called during second request execution")
	require.Equal(t, int32(2), provider.decideCalls.Load())
}

func compileIntegrationProviderGeneration(t *testing.T, provider terminaldecision.Provider) runtimebundle.GenerationRuntime {
	t.Helper()
	registry := stdFactoryCatalog(t)
	factoryID := "terminal-decision-integration"
	if err := registry.RegisterFeature(factoryID, func(yaml.Node) (aipfeature.FeatureBundle, error) {
		return testkit.FeatureBundle(t, factoryID, func(cs *aipfeature.ContributionSet) error {
			return aipfeature.Contribute(cs, aipfeature.PlaneTerminalDecisionProvider, factoryID, provider)
		}, nil), nil
	}); err != nil {
		t.Fatalf("RegisterFeature(%q): %v", factoryID, err)
	}
	process, err := runtimebundle.NewProcessServices(context.Background(), runtimebundle.ProcessServicesInput{
		Cfg:  processBaseConfig(),
		Log:  testkit.DiscardLogger(),
		Opts: &runtimebundle.BuildOptions{PluginRegistry: registry},
		Tracing: runtimebundle.ProcessTracing{
			Shutdown: func(context.Context) error { return nil },
		},
	})
	if err != nil {
		t.Fatalf("NewProcessServices: %v", err)
	}
	t.Cleanup(func() { _ = process.Close() })
	bundle := compileTerminalDecisionGeneration(t, process, terminalDecisionCandidate(t, factoryID, true))
	t.Cleanup(func() { _ = bundle.Close() })
	return bundle
}
