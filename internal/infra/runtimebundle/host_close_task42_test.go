package runtimebundle

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	coremetering "github.com/aiproxer/aiproxer/internal/core/metering"
	"github.com/aiproxer/aiproxer/internal/infra/db"
	"github.com/aiproxer/aiproxer/internal/infra/osenv"
	"github.com/aiproxer/aiproxer/internal/testkit/localstubreg"
	cp "github.com/aiproxer/aiproxer/pkg/aipsdk/controlplane"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/usage"
	"github.com/uptrace/bun"
)

func TestOptionalUsageProcess42_HostCloseCutoffAndRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const short = 100 * time.Millisecond
		const joinBound = 2 * time.Second
		storeGate, warnGate := make(chan struct{}), make(chan struct{})
		releaseStore := sync.OnceFunc(func() { close(storeGate) })
		releaseWarning := sync.OnceFunc(func() { close(warnGate) })
		defer releaseStore()
		defer releaseWarning()
		store := &task42CloseStore{entered: make(chan task42Append, 2), gate: storeGate}
		warning := &task42CutoffWarning{Handler: slog.NewTextHandler(io.Discard, nil), entered: make(chan struct{}), gate: warnGate}
		poolReached := errors.New("fixture pool opener reached without opening SQL")
		var poolCalls atomic.Int32
		host := task42BuildCloseHost(t, store, warning, func(context.Context, string, db.PoolSettings) (*bun.DB, error) {
			poolCalls.Add(1)
			return nil, poolReached
		})
		ps := host.process
		var closing <-chan error
		awaitClose := func() (error, bool) {
			select {
			case err := <-closing:
				closing = nil
				return err, true
			case <-time.After(joinBound):
				return nil, false
			}
		}
		startClose := func(ctx context.Context) {
			done := make(chan error, 1)
			closing = done
			go func() { done <- host.Close(ctx) }()
		}
		defer func() {
			releaseStore()
			releaseWarning()
			if closing != nil {
				if _, joined := awaitClose(); !joined {
					t.Error("fixture cleanup: outstanding Host.Close did not join after latch release")
					return
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), joinBound)
			defer cancel()
			startClose(ctx)
			if err, joined := awaitClose(); !joined || err != nil {
				t.Errorf("fixture cleanup: final Host.Close joined=%t err=%v", joined, err)
			}
		}()

		if host.ActiveGenerationID() == 0 || !host.Ready() || ps.controlPlane == nil || ps.controlPlane.optionalUsage == nil || ps.DatabasePools == nil || poolCalls.Load() != 0 {
			t.Fatal("fixture requires a ready real host, owned optional service and unopened pool registry")
		}
		poolProbe := func(wantOpen bool) {
			t.Helper()
			before := poolCalls.Load()
			got, err := ps.DatabasePools.Open(t.Context(), "task42-no-database", db.PoolSettings{})
			if wantOpen {
				if got != nil || !errors.Is(err, poolReached) || poolCalls.Load() != before+1 {
					t.Fatalf("pool registry must still reach only the fake opener: %v", err)
				}
			} else if got != nil || err == nil || err.Error() != "db: postgres pool registry is closed" || poolCalls.Load() != before {
				t.Fatalf("pool registry did not refuse after real close: %v", err)
			}
		}
		assertOpen := func() {
			t.Helper()
			if store.closes.Load() != 0 || ps.Closed() {
				t.Fatal("process closed dependencies before optional producers joined")
			}
			poolProbe(true)
		}
		service := ps.controlPlane.optionalUsage
		offer := func(n int) string {
			t.Helper()
			event := task42UsageEvent(t, ps.controlPlane, n)
			if !service.Offer(event, nil) {
				t.Fatalf("fixture direct optional admission %d", n)
			}
			return event.SourceEventKey
		}

		firstKey := offer(1)
		var first task42Append
		select {
		case first = <-store.entered:
		case <-time.After(joinBound):
			t.Fatal("fixture did not enter real first append")
		}
		secondKey := offer(2)
		if first.key != firstKey || secondKey == firstKey {
			t.Fatal("fixture did not establish distinct in-flight and pending events")
		}
		appendCtx := first.ctx
		ctx, cancel := context.WithTimeout(t.Context(), short)
		defer cancel()
		startClose(ctx)
		synctest.Wait()
		if host.manager == nil || host.manager.HasOpenGenerations() || store.attempts.Load() != 1 || appendCtx.Err() != nil {
			t.Fatal("fixture did not reach process pre-close with exactly one live append")
		}
		assertOpen()
		<-ctx.Done()
		synctest.Wait()
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Fatal("fixture host deadline did not elapse")
		}
		select {
		case err := <-closing:
			closing = nil
			if err == nil || appendCtx.Err() == nil {
				t.Fatalf("cutoff without retryable close failure and append cancellation: close=%v append=%v", err, appendCtx.Err())
			}
		default:
			assertOpen()
			if appendCtx.Err() != nil || warning.cutoff.Load() != 0 || store.attempts.Load() != 1 {
				t.Fatal("unexpected close stall: not the provisional 4.1 drain behavior")
			}
			releaseStore()
			if err, joined := awaitClose(); !joined || err != nil || store.attempts.Load() != 2 || store.closes.Load() != 1 || warning.cutoff.Load() != 0 || !ps.Closed() {
				t.Fatalf("close stall did not resolve as provisional 4.1 drain: joined=%t err=%v attempts=%d closes=%d cutoff=%d", joined, err, store.attempts.Load(), store.closes.Load(), warning.cutoff.Load())
			}
			select {
			case attempt := <-store.entered:
				if attempt.key != secondKey {
					t.Fatal("provisional close attempted the wrong pending event")
				}
			default:
				t.Fatal("provisional close did not record the pending attempt")
			}
			poolProbe(false)
			t.Fatal("2062 TASK 4.2 RED: Host.Close outlived its deadline and attempted the pending event after latch release")
		}

		select {
		case <-warning.entered:
		case <-time.After(joinBound):
			t.Fatal("cutoff warning never reached the reporter latch")
		}
		assertOpen()
		if warning.cutoff.Load() != 1 || store.attempts.Load() != 1 {
			t.Fatal("cutoff must abandon only the pending event, once")
		}
		releaseStore()
		synctest.Wait()
		retryCtx, retryCancel := context.WithTimeout(t.Context(), short)
		defer retryCancel()
		startClose(retryCtx)
		if err, joined := awaitClose(); !joined || err == nil {
			t.Fatalf("blocked reporter must fence retry: joined=%t err=%v", joined, err)
		}
		assertOpen()
		if warning.cutoff.Load() != 1 || store.attempts.Load() != 1 {
			t.Fatal("retry changed attempts or counted the cutoff again")
		}
		releaseWarning()
		finishCtx, finishCancel := context.WithTimeout(t.Context(), joinBound)
		defer finishCancel()
		startClose(finishCtx)
		if err, joined := awaitClose(); !joined || err != nil {
			t.Fatalf("retry after both latches released: joined=%t err=%v", joined, err)
		}
		poolProbe(false)
		if !ps.Closed() || store.closes.Load() != 1 || store.attempts.Load() != 1 || warning.cutoff.Load() != 1 {
			t.Fatal("close did not join once without restarting optional work")
		}
	})
}

func task42UsageEvent(t *testing.T, r *controlPlaneRuntime, n int) cp.Event {
	t.Helper()
	event, err := r.normalizer.FromUsage(usage.Event{
		TraceID: fmt.Sprintf("task42-trace-%d", n), ALegID: "task42-a", BLegID: fmt.Sprintf("task42-b-%d", n),
		SessionID: "task42-session", BackendID: "task42-backend", FrontendID: "task42-frontend", Model: "task42-model",
		AttemptSeq: 1, RecordedAt: time.Unix(int64(1000+n), 0).UTC(), InputTokens: 10 + n, OutputTokens: 2,
		Scope: scope.PrincipalScopeView{SubjectKind: scope.SubjectHuman, Origin: scope.OriginClient, PrincipalID: scope.Known("fixture")},
	})
	if err != nil || event.SourceEventKey == "" {
		t.Fatalf("fixture normalize optional usage %d: %v", n, err)
	}
	return event
}

type task42Append struct {
	ctx context.Context
	key string
}

type task42CloseStore struct {
	fakeRetentionStore
	entered  chan task42Append
	gate     <-chan struct{}
	attempts atomic.Int32
	closes   atomic.Int32
}

func (s *task42CloseStore) Append(ctx context.Context, ev cp.Event) (cp.RecordResult, error) {
	n := s.attempts.Add(1)
	if n <= 2 {
		s.entered <- task42Append{ctx: ctx, key: ev.SourceEventKey}
	}
	if n == 1 {
		<-s.gate
	}
	return cp.RecordResult{}, ctx.Err()
}

func (s *task42CloseStore) Close() error {
	s.closes.Add(1)
	return nil
}

type task42CutoffWarning struct {
	slog.Handler
	entered chan struct{}
	gate    <-chan struct{}
	cutoff  atomic.Uint64
	once    sync.Once
}

func (w *task42CutoffWarning) Handle(_ context.Context, record slog.Record) error {
	if record.Message != "optional_usage_unattempted_loss" {
		return nil
	}
	record.Attrs(func(attr slog.Attr) bool {
		if attr.Key == "drain_cutoff" && attr.Value.Uint64() > 0 {
			w.cutoff.Store(attr.Value.Uint64())
			w.once.Do(func() { close(w.entered) })
			<-w.gate
		}
		return true
	})
	return nil
}

func task42BuildCloseHost(t *testing.T, store *task42CloseStore, warning slog.Handler, opener db.PoolOpener) *Host {
	t.Helper()
	input, ops := task42CloseHostInput(t, store, warning, opener)
	host, err := buildHost(t.Context(), input, ops, osenv.Process{})
	if err != nil {
		t.Fatalf("real host fixture: %v", err)
	}
	return host
}

func task42CloseHostInput(t *testing.T, store *task42CloseStore, warning slog.Handler, opener db.PoolOpener) (hostBuildInput, hostBuildOps) {
	t.Helper()
	const discovery = "  backend_discovery:\n    enabled: true\n    development_mode: true\n    paths:\n      - .aip-plugins/full/localstub\n"
	raw, err := os.ReadFile("../../../config/examples/dogfood-local-stub.yaml")
	if err != nil {
		t.Fatal(err)
	}
	body := string(raw)
	if strings.Count(body, discovery) != 1 || !strings.HasSuffix(body, "\n") || strings.Contains(body, "\ncontrol_plane:") {
		t.Fatal("fixture config anchor changed")
	}
	body = strings.Replace(body, discovery, "", 1) + `
control_plane:
  enabled: true
  async_optional_usage: true
  store: sqlite
  sqlite_path: unused.sqlite
  recording_policy: best_effort
  query:
    enabled: false
`
	path := filepath.Join(t.TempDir(), "aip.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	ops := defaultHostBuildOps()
	ops.process = func(ctx context.Context, in processBuildInput) (*ProcessServices, error) {
		return NewProcessServices(ctx, ProcessServicesInput{
			Cfg: in.Cfg, Log: slog.New(warning), HostEnv: in.HostEnv, Tracing: in.Tracing,
			PluginHost: in.PluginHost, PluginArtifacts: in.PluginArtifacts,
			PluginResourcePool: in.PluginResourcePool, PluginStagingDir: in.PluginStagingDir,
			Opts: &BuildOptions{
				PluginRegistry: in.Registry, Production: in.Production,
				Infra:   InfraOptions{OutboundTracing: in.Tracing.Active, ProcessTracing: in.Tracing},
				Testing: TestingOptions{ControlPlaneStoreOverride: store, PostgresPoolOpener: opener},
			},
		})
	}
	return hostBuildInput{
		ConfigPath: path, LogWriter: io.Discard, HandlerComposer: stubHandlerComposer,
		RegistrySetup: localstubreg.RegisterInProcess,
	}, ops
}

func TestOptionalUsageProcess42_DirectCloseCutsOffDuringBorrowedFence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		storeGate, warningGate := make(chan struct{}), make(chan struct{})
		close(warningGate)
		releaseStore := sync.OnceFunc(func() { close(storeGate) })
		store := &task42CloseStore{entered: make(chan task42Append, 2), gate: storeGate}
		warning := &task42CutoffWarning{Handler: slog.NewTextHandler(io.Discard, nil), entered: make(chan struct{}), gate: warningGate}
		cfg := task41BaseConfig()
		cfg.ControlPlane.AsyncOptionalUsage = true
		input := task41ProcessInput(cfg, &task41Log{}, nil)
		input.Log = slog.New(warning)
		input.Opts.Testing.ControlPlaneStoreOverride = store
		ps, err := NewProcessServices(t.Context(), input)
		if err != nil {
			t.Fatal(err)
		}
		borrowed := newBlockingObservationSink()
		releaseBorrowed := sync.OnceFunc(func() { close(borrowed.release) })
		ps.observationFence = coremetering.NewObservationProducerFence(borrowed)
		done := make(chan error, 1)
		closeStarted := false
		defer func() {
			releaseBorrowed()
			releaseStore()
			if closeStarted {
				<-done
			}
			if err := ps.Close(); err != nil {
				t.Errorf("cleanup process close: %v", err)
			}
		}()
		borrowedResult := make(chan error, 1)
		go func() { borrowedResult <- ps.observationFence.Append(t.Context(), metering.Observation{}) }()
		<-borrowed.entered

		r := ps.controlPlane
		if !r.optionalUsage.Offer(task42UsageEvent(t, r, 1), nil) {
			t.Fatal("in-flight optional work was not admitted")
		}
		first := <-store.entered
		if !r.optionalUsage.Offer(task42UsageEvent(t, r, 2), nil) {
			t.Fatal("pending optional work was not admitted")
		}
		closeStarted = true
		go func() { done <- ps.Close() }()
		synctest.Wait()
		if r.optionalUsage.Offer(task42UsageEvent(t, r, 3), nil) {
			t.Fatal("optional admission remained open while the borrowed producer fence held close")
		}
		select {
		case <-warning.entered:
		case <-time.After(7 * time.Second):
			t.Fatal("optional cutoff warning did not reach the reporter while the borrowed fence held")
		}
		synctest.Wait()
		if first.ctx.Err() == nil || warning.cutoff.Load() != 1 || store.attempts.Load() != 1 || store.closes.Load() != 0 {
			t.Fatal("optional cutoff did not abandon only pending work while borrowed fence held")
		}
		select {
		case err := <-done:
			closeStarted = false
			t.Fatalf("process closed before borrowed append joined: %v", err)
		default:
		}
		releaseBorrowed()
		if err := <-borrowedResult; err != nil {
			t.Fatal(err)
		}
		err = <-done
		closeStarted = false
		if err == nil || ps.Closed() {
			t.Fatal("blocked optional append did not keep dependencies open")
		}
		releaseStore()
		if err := ps.Close(); err != nil {
			t.Fatalf("retry direct close: %v", err)
		}
		if !ps.Closed() || store.closes.Load() != 1 || store.attempts.Load() != 1 || warning.cutoff.Load() != 1 {
			t.Fatal("retry changed the cutoff, replayed work, or closed dependencies twice")
		}
	})
}

func TestOptionalUsageProcess42_StartupRollbackJoinsOptionalService(t *testing.T) {
	gate := make(chan struct{})
	close(gate)
	store := &task42CloseStore{entered: make(chan task42Append, 2), gate: gate}
	input, ops := task42CloseHostInput(t, store, slog.DiscardHandler, nil)
	buildProcess := ops.process
	var ps *ProcessServices
	ops.process = func(ctx context.Context, in processBuildInput) (*ProcessServices, error) {
		var err error
		ps, err = buildProcess(ctx, in)
		return ps, err
	}
	rollback := errors.New("fixture failure after generation bind")
	ops.afterBind = func() error { return rollback }
	host, err := buildHost(t.Context(), input, ops, osenv.Process{})
	if host != nil || !errors.Is(err, rollback) {
		t.Fatalf("startup did not reach the post-bind rollback: host=%v err=%v", host, err)
	}
	if ps == nil || ps.controlPlane == nil || ps.controlPlane.optionalUsage == nil || !ps.Closed() {
		t.Fatal("rollback did not close the process-owned service")
	}
	if store.attempts.Load() != 0 || store.closes.Load() != 1 {
		t.Fatal("unpublished optional usage attempted work or closed storage twice")
	}
	if ps.controlPlane.optionalUsage.Offer(task42UsageEvent(t, ps.controlPlane, 1), nil) {
		t.Fatal("rollback left optional admission open")
	}
	if err := ps.controlPlane.optionalUsage.Drain(t.Context()); err != nil {
		t.Fatalf("rolled-back owner did not join: %v", err)
	}
}
