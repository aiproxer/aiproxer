// Optional-usage process startup modes and direct-process guards.

package runtimebundle

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/infra/metrics"
	"github.com/aiproxer/aiproxer/internal/infra/osenv"
	"github.com/aiproxer/aiproxer/internal/pluginreg"
	"github.com/aiproxer/aiproxer/internal/testkit/localstubreg"
	sdkreload "github.com/aiproxer/aiproxer/pkg/aipsdk/configreload"
	cp "github.com/aiproxer/aiproxer/pkg/aipsdk/controlplane"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/usage"
	"github.com/prometheus/client_golang/prometheus"
)

const (
	task41ActiveNotice = "optional_usage_async_active"
	task41LossFamily   = "aip_optional_usage_unattempted_loss_total"
)

// Test projection only. Identity must be the comparable nonnil pointer of the
// owned service, not the address of this projection. Join exercises only the
// existing queue/reporter primitive, never ProcessServices.Close ordering.
type optionalUsageQueueProbe struct {
	identity any
	offer    func(cp.Event, error) bool
	join     func(context.Context) error
}

type task41Log struct {
	mu    sync.Mutex
	body  bytes.Buffer
	loss  chan struct{}
	noted sync.Once
}

func (l *task41Log) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n, err := l.body.Write(p)
	if l.loss != nil && bytes.Contains(p, []byte(`"msg":"optional_usage_unattempted_loss"`)) {
		l.noted.Do(func() { close(l.loss) })
	}
	return n, err
}

func (l *task41Log) assertActive(t *testing.T, want int) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	var active int
	dec := json.NewDecoder(bytes.NewReader(l.body.Bytes()))
	for dec.More() {
		var row map[string]any
		if err := dec.Decode(&row); err != nil {
			t.Fatalf("startup log is not structured JSON: %v", err)
		}
		if row["msg"] != task41ActiveNotice {
			continue
		}
		active++
		if row["max_events"] != float64(16) || row["max_event_bytes"] != float64(64<<10) ||
			row["max_total_bytes"] != float64(1<<20) || row["reports_may_be_delayed_or_incomplete"] != true {
			t.Error("active notice omitted retention limits or possible analytic loss")
		}
	}
	if active != want {
		t.Errorf("active optional-usage notice count = %d, want %d", active, want)
	}
}

func task41Descriptors(ps *ProcessServices) int {
	if ps.Metrics == nil || ps.Metrics.Registry == nil {
		return 0
	}
	ch := make(chan *prometheus.Desc)
	go func() {
		defer close(ch)
		ps.Metrics.Registry.Describe(ch)
	}()
	var count int
	for desc := range ch {
		if strings.HasPrefix(desc.String(), `Desc{fqName: "`+task41LossFamily+`",`) {
			count++
		}
	}
	return count
}

func task41ProcessInput(cfg *config.Config, log *task41Log, store *task41Store) ProcessServicesInput {
	opts := &BuildOptions{PluginRegistry: pluginreg.NewRegistry()}
	if store != nil {
		opts.Testing.ControlPlaneStoreOverride = store
	}
	return ProcessServicesInput{Cfg: cfg, Opts: opts, Log: slog.New(slog.NewJSONHandler(log, nil))}
}

func task41BaseConfig() *config.Config {
	return &config.Config{
		Routing:    config.RoutingConfig{MaxAttempts: 3},
		Continuity: config.ContinuityConfig{InMemory: true, Store: "memory"},
		Plugins:    config.PluginsConfig{Backends: []config.PluginConfig{{ID: "openai-responses", Enabled: false}}},
		ControlPlane: config.ControlPlaneConfig{
			Enabled: true, Store: "memory", RecordingPolicy: "best_effort",
		},
	}
}

func task41Join(t *testing.T, q *optionalUsageQueueProbe) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return q.join(ctx)
}

func task41CloseProcess(t *testing.T, ps *ProcessServices) {
	t.Helper()
	if q := optionalUsageProbe(ps); q != nil {
		if err := task41Join(t, q); err != nil {
			t.Errorf("primitive join before test teardown: %v", err)
			return
		}
	}
	if err := ps.Close(); err != nil {
		t.Errorf("test process cleanup: %v", err)
	}
}

func TestOptionalUsageProcess_StartupModes(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		enabled, opt, metric bool
		unavailable, active  bool
	}{
		{name: "default_off_with_recorder", enabled: true, metric: true},
		{name: "disabled", opt: true, metric: true},
		{name: "unavailable", enabled: true, opt: true, metric: true, unavailable: true},
		{name: "active", enabled: true, opt: true, metric: true, active: true},
		{name: "active_metrics_off", enabled: true, opt: true, active: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := task41BaseConfig()
			cfg.ControlPlane.Enabled = tc.enabled
			cfg.ControlPlane.AsyncOptionalUsage = tc.opt
			cfg.Observability.Metrics.Enabled = tc.metric
			if tc.unavailable {
				// A direct caller skips YAML validation. Missing sqlite_path makes
				// the real optional opener refuse without opening a database.
				cfg.ControlPlane.Store = "sqlite"
			}
			log := &task41Log{loss: make(chan struct{})}
			ps, err := NewProcessServices(t.Context(), task41ProcessInput(cfg, log, nil))
			if err != nil {
				t.Fatalf("process fixture: %v", err)
			}
			t.Cleanup(func() { task41CloseProcess(t, ps) })
			switch {
			case !tc.enabled:
				if ps.controlPlane != nil {
					t.Fatal("disabled recording unexpectedly created a runtime")
				}
			case tc.unavailable:
				if ps.controlPlane == nil || ps.controlPlane.recorder != nil || ps.controlPlane.status.Snapshot().State != cp.CapabilityUnavailable {
					t.Fatal("optional store refusal did not leave the stock unavailable capability")
				}
			default:
				if ps.controlPlane == nil || ps.controlPlane.recorder == nil || ps.controlPlane.status.Snapshot().State != cp.CapabilityReady {
					t.Fatal("ordinary recorder is not ready")
				}
			}
			if (ps.Metrics != nil) != tc.metric {
				t.Fatal("process registry availability differs from the fixture")
			}
			q := optionalUsageProbe(ps)
			if (q != nil) != tc.active || (q != nil && q.identity == nil) {
				t.Errorf("optional-usage service active = %t, want %t", q != nil, tc.active)
			}
			notices, descriptors := 0, 0
			if tc.active {
				notices = 1
				if tc.metric {
					descriptors = 1
				}
			}
			log.assertActive(t, notices)
			if got := task41Descriptors(ps); got != descriptors {
				t.Errorf("loss collector descriptor count = %d, want %d", got, descriptors)
			}
			if q != nil && tc.active && !tc.metric {
				if q.offer(cp.Event{}, errors.New("synthetic normalization refusal")) {
					t.Fatal("invalid evidence was admitted")
				}
				task41Wait(t, log.loss, "metrics-off loss warning")
			}
		})
	}
}

func task41Conflict(base *config.Config) *config.Config {
	cfg := *base
	cfg.ControlPlane.AsyncOptionalUsage = true
	cfg.ControlPlane.RecordingPolicy = " ReQuIrEd_PrE_WoRk "
	cfg.ControlPlane.RequiredCategories = []string{"audit", " UsAgE "}
	return &cfg
}

func task41IsPolicyError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "control_plane.async_optional_usage: incompatible with required_pre_work for usage")
}

func TestOptionalUsageProcess_DirectProcessGuard(t *testing.T) {
	for _, name := range []string{"required_usage_conflict", "required_usage_sync"} {
		t.Run(name, func(t *testing.T) {
			base := task41BaseConfig()
			base.ControlPlane.Store = "sqlite"
			cfg := task41Conflict(base)
			cfg.ControlPlane.AsyncOptionalUsage = name != "required_usage_sync"
			log, store := &task41Log{}, &task41Store{}
			ps, err := NewProcessServices(t.Context(), task41ProcessInput(cfg, log, store))
			if ps != nil {
				t.Cleanup(func() { task41CloseProcess(t, ps) })
			}
			if cfg.ControlPlane.AsyncOptionalUsage {
				if ps != nil || !task41IsPolicyError(err) {
					t.Errorf("direct process did not reject incompatible effective policy: process=%t err=%v", ps != nil, err)
				}
			} else if err != nil || ps == nil || ps.controlPlane == nil || ps.controlPlane.recorder == nil || optionalUsageProbe(ps) != nil {
				t.Errorf("sync required usage must keep its ordinary recorder: process=%t err=%v", ps != nil, err)
			}
			log.assertActive(t, 0)
		})
	}
}

func TestOptionalUsageProcess_LateStartupFailure(t *testing.T) {
	cfg := task41BaseConfig()
	cfg.ControlPlane.AsyncOptionalUsage = true
	cfg.Observability.Metrics.Enabled = true
	log, store := &task41Log{}, &task41Store{}
	in := task41ProcessInput(cfg, log, store)
	in.Opts.Production.RegisterStartupMetrics = func(reg prometheus.Registerer) error {
		_, err := metrics.RegisterOptionalUsageLossProm(reg)
		return err
	}
	ps, err := NewProcessServices(t.Context(), in)
	if ps != nil {
		t.Cleanup(func() { task41CloseProcess(t, ps) })
	}
	if ps != nil || err == nil || !strings.Contains(err.Error(), "runtimebundle: register optional usage loss metric:") {
		t.Fatalf("late startup fixture did not reach the optional usage registration failure: process=%t err=%v", ps != nil, err)
	}
	if store.closed != 1 {
		t.Errorf("unpublished ordinary store closed %d times, want once", store.closed)
	}
	log.assertActive(t, 0)
}

type task41Store struct {
	fakeRetentionStore
	mu       sync.Mutex
	attempts []cp.Event
	entered  chan struct{}
	gate     chan struct{}
	closed   int
}

func (s *task41Store) Append(_ context.Context, ev cp.Event) (cp.RecordResult, error) {
	s.mu.Lock()
	first := len(s.attempts) == 0
	s.attempts = append(s.attempts, ev)
	s.mu.Unlock()
	if first && s.entered != nil {
		close(s.entered)
		<-s.gate
	}
	return cp.RecordResult{}, nil
}

func (s *task41Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed++
	return nil
}

func (s *task41Store) snapshot() []cp.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]cp.Event(nil), s.attempts...)
}

func task41Wait(t *testing.T, ch <-chan struct{}, name string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", name)
	}
}

const task41Discovery = "  backend_discovery:\n    enabled: true\n    development_mode: true\n    paths:\n      - .aip-plugins/full/localstub\n"

func task41Host(t *testing.T, store *task41Store, log *task41Log) (*Host, func(string, string, string)) {
	t.Helper()
	raw, err := os.ReadFile("../../../config/examples/dogfood-local-stub.yaml")
	if err != nil {
		t.Fatal(err)
	}
	body := string(raw)
	if strings.Count(body, task41Discovery) != 1 || strings.Count(body, "  format: text\n") != 1 {
		t.Fatal("sealed fixture anchors changed")
	}
	body = strings.Replace(body, task41Discovery, "", 1)
	body = strings.Replace(body, "  format: text\n", "  format: json\n", 1)
	if !strings.HasSuffix(body, "\n") || strings.Contains(body, "\ncontrol_plane:") || strings.Contains(body, "\nobservability:") {
		t.Fatal("sealed fixture unexpectedly owns task-specific keys")
	}
	path := filepath.Join(t.TempDir(), "aip.yaml")
	write := func(redaction, policy, categories string) {
		t.Helper()
		b := body + `
observability:
  metrics:
    enabled: true
control_plane:
  enabled: true
  async_optional_usage: true
  store: sqlite
  sqlite_path: unused.sqlite
  query:
    enabled: false
` + fmt.Sprintf("  redaction_default: %s\n  recording_policy: %s\n  required_categories: %s\n", redaction, policy, categories)
		next := path + ".next"
		if err := os.WriteFile(next, []byte(b), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(next, path); err != nil {
			t.Fatal(err)
		}
	}
	write("standard", "best_effort", "[]")
	ops := defaultHostBuildOps()
	ops.process = func(ctx context.Context, in processBuildInput) (*ProcessServices, error) {
		return NewProcessServices(ctx, ProcessServicesInput{
			Cfg: in.Cfg, Log: in.Logger, HostEnv: in.HostEnv, Tracing: in.Tracing,
			PluginHost: in.PluginHost, PluginArtifacts: in.PluginArtifacts,
			PluginResourcePool: in.PluginResourcePool, PluginStagingDir: in.PluginStagingDir,
			Opts: &BuildOptions{
				PluginRegistry: in.Registry, Production: in.Production,
				Infra:   InfraOptions{OutboundTracing: in.Tracing.Active, ProcessTracing: in.Tracing},
				Testing: TestingOptions{ControlPlaneStoreOverride: store},
			},
		})
	}
	host, err := buildHost(t.Context(), hostBuildInput{
		ConfigPath: path, LogWriter: log, HandlerComposer: stubHandlerComposer,
		RegistrySetup: localstubreg.RegisterInProcess,
	}, ops, osenv.Process{})
	if err != nil {
		t.Fatalf("live host fixture: %v", err)
	}
	return host, write
}

func task41CloseHost(t *testing.T, host *Host) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := host.Close(ctx); err != nil {
		t.Errorf("test host cleanup: %v", err)
	}
}

func TestOptionalUsageProcess_DirectCandidateGuard(t *testing.T) {
	host, _ := task41Host(t, &task41Store{}, &task41Log{})
	ps := host.process
	t.Cleanup(func() {
		if q := optionalUsageProbe(ps); q != nil {
			if err := task41Join(t, q); err != nil {
				t.Errorf("primitive cleanup: %v", err)
				return
			}
		}
		task41CloseHost(t, host)
	})
	base := ps.cfg
	bad := task41Conflict(base)
	t.Run("implicit_compatible", func(t *testing.T) {
		c, err := CompileCandidate(t.Context(), GenerationCompileInput{Process: ps})
		if c == nil || err != nil {
			t.Fatalf("compatible implicit compile: %v", err)
		}
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("explicit_classifier_stock", func(t *testing.T) {
		c, err := CompileGeneration(t.Context(), GenerationCompileInput{Process: ps, Candidate: bad, Compose: stubHandlerComposer})
		if c != nil {
			_ = c.Close()
		}
		if c != nil || !task41IsPolicyError(err) {
			t.Fatalf("explicit classifier did not refuse conflict: candidate=%t err=%v", c != nil, err)
		}
	})
	t.Run("implicit_conflict", func(t *testing.T) {
		// Simulate a programmatic process input that evaded effective loading.
		// No requests or reload in this fixture; restore the private compile
		// input before teardown without mutating any published configuration.
		ps.cfg = bad
		defer func() { ps.cfg = base }()
		c, err := CompileCandidate(t.Context(), GenerationCompileInput{Process: ps})
		if c != nil {
			_ = c.Close()
		}
		if c != nil || !task41IsPolicyError(err) {
			t.Errorf("implicit direct compile did not reject incompatible effective policy: candidate=%t err=%v", c != nil, err)
		}
	})
}

func task41Metric(t *testing.T, ps *ProcessServices, want float64) {
	t.Helper()
	if ps.Metrics == nil || ps.Metrics.Registry == nil {
		t.Fatal("live process registry missing")
	}
	families, err := ps.Metrics.Registry.Gather()
	if err != nil {
		t.Fatalf("gather process registry: %v", err)
	}
	for _, f := range families {
		if f.GetName() != task41LossFamily {
			continue
		}
		var matching int
		for _, m := range f.GetMetric() {
			labels := m.GetLabel()
			if len(labels) != 1 || labels[0].GetName() != "reason" {
				t.Fatal("loss metric introduced a non-reason label")
			}
			switch labels[0].GetValue() {
			case "closed", "queue_full", "event_too_large", "invalid_evidence", "drain_cutoff":
			default:
				t.Fatal("loss metric introduced an unbounded reason")
			}
			if labels[0].GetValue() == "invalid_evidence" {
				matching++
				if m.GetCounter() == nil || m.GetCounter().GetValue() != want {
					t.Errorf("invalid-evidence loss counter = %g, want %g", m.GetCounter().GetValue(), want)
				}
			}
		}
		if matching != 1 {
			t.Errorf("invalid-evidence loss series count = %d, want 1", matching)
		}
		return
	}
	t.Error("active optional-usage loss metric family missing")
}

func TestOptionalUsageProcess_LiveReloadPreservesPending(t *testing.T) {
	store := &task41Store{entered: make(chan struct{}), gate: make(chan struct{})}
	log := &task41Log{loss: make(chan struct{})}
	release := sync.OnceFunc(func() { close(store.gate) })
	host, write := task41Host(t, store, log)
	ps := host.process
	q := optionalUsageProbe(ps)
	joined := false
	t.Cleanup(func() {
		release()
		if q != nil && !joined {
			if err := task41Join(t, q); err != nil {
				t.Errorf("primitive cleanup: %v", err)
				return
			}
		}
		task41CloseHost(t, host)
	})
	if q == nil || q.identity == nil {
		t.Error("live process has no optional-usage service to retain pending work")
	}
	registry := ps.Metrics
	var accepted []cp.Event
	offer := func(seq int) {
		t.Helper()
		if q == nil {
			return // The real stock reload controls still run under the RED shim.
		}
		ev, err := ps.controlPlane.normalizer.FromUsage(usage.Event{
			TraceID: fmt.Sprintf("task41-trace-%d", seq), ALegID: "task41-a", BLegID: fmt.Sprintf("task41-b-%d", seq),
			SessionID: "task41-session", BackendID: "task41-backend", FrontendID: "task41-frontend", Model: "task41-model",
			AttemptSeq: 1, RecordedAt: time.Unix(int64(1000+seq), 0).UTC(), InputTokens: 10 + seq, OutputTokens: 2,
			Scope: scope.PrincipalScopeView{SubjectKind: scope.SubjectHuman, Origin: scope.OriginClient, PrincipalID: scope.Known("fixture")},
		})
		if err != nil || !q.offer(ev, err) {
			t.Fatalf("direct admission %d failed: %v", seq, err)
		}
		accepted = append(accepted, ev)
	}
	assertBorrowed := func(stage string) {
		t.Helper()
		if host.process != ps || ps.Metrics != registry {
			t.Fatalf("%s: reload replaced process or registry", stage)
		}
		if q == nil {
			return
		}
		if now := optionalUsageProbe(host.process); now == nil || now.identity != q.identity {
			t.Fatalf("%s: reload replaced the live optional-usage owner", stage)
		}
		if got := store.snapshot(); len(got) != 1 || !reflect.DeepEqual(got[0], accepted[0]) {
			t.Fatalf("%s: blocked store observed %d attempts, want only the first admitted event", stage, len(got))
		}
		if n := task41Descriptors(ps); n != 1 {
			t.Errorf("%s: loss collector descriptor count = %d, want 1", stage, n)
		}
		task41Metric(t, ps, 1)
	}

	offer(1)
	if q != nil {
		task41Wait(t, store.entered, "first append latch")
		offer(2)
		offer(3)
		if q.offer(cp.Event{}, errors.New("synthetic normalization refusal")) {
			t.Fatal("invalid evidence was admitted")
		}
		task41Wait(t, log.loss, "loss warning after metric delta")
		assertBorrowed("before reload")
	}

	start := host.ActiveGenerationID()
	if start == 0 || !host.Ready() {
		t.Fatal("host has no ready startup generation")
	}
	write("strict", "best_effort", "[]")
	res := host.Reload(t.Context(), sdkreload.Trigger{Kind: sdkreload.TriggerAPI})
	published := host.ActiveGenerationID()
	if res.Category != sdkreload.ResultPublished || published <= start || res.ActiveGeneration != published {
		t.Fatalf("compatible reload did not publish a new active generation: %+v; live=%d", res, published)
	}
	assertBorrowed("after compatible reload")
	offer(4)

	write("strict", "' ReQuIrEd_PrE_WoRk '", "[audit, ' UsAgE ']")
	res = host.Reload(t.Context(), sdkreload.Trigger{Kind: sdkreload.TriggerAPI})
	if res.Category != sdkreload.ResultInvalid || res.ReasonCategory != "load" || res.ActiveGeneration != published ||
		host.ActiveGenerationID() != published || !host.Ready() {
		t.Fatalf("conflicting reload changed or did not retain the last-good generation: %+v; live=%d", res, host.ActiveGenerationID())
	}
	assertBorrowed("after refused reload")
	offer(5)
	if q == nil {
		return
	}
	log.assertActive(t, 1)
	release()
	if err := task41Join(t, q); err != nil {
		t.Fatalf("join queue primitive to observe final append history: %v", err)
	}
	joined = true
	if got := store.snapshot(); len(got) != 5 || !reflect.DeepEqual(got, accepted) {
		t.Errorf("append history did not preserve five exact normalized events in admission order: count=%d", len(got))
	}
	task41Metric(t, ps, 1)
}

func optionalUsageProbe(ps *ProcessServices) *optionalUsageQueueProbe {
	if ps == nil || ps.controlPlane == nil || ps.controlPlane.optionalUsage == nil {
		return nil
	}
	owned := ps.controlPlane.optionalUsage
	return &optionalUsageQueueProbe{identity: owned, offer: owned.Offer, join: owned.Drain}
}
