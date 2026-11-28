package featurehost

import (
	"context"
	"log/slog"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/continuity/bunstore"
	"github.com/aiproxer/aiproxer/internal/infra/proxymemorystore"
	"github.com/aiproxer/aiproxer/internal/plugins/features/proxymemory"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

// proxyMemoryComposedPanicPayload rides the composed capture write that panics. It
// must never reach the process log or any durable artifact.
const proxyMemoryComposedPanicPayload = "proxy-memory-composed-capture-panic-secret-NEVER-IN-LOGS"

// panicCaptureWriteProbe decorates the composed memory store and holds the first
// transcript write of one principal open until the test releases it, then panics:
// the live-traffic case needs that panicking write in flight while further
// primary requests are served through the real executor. Every other write — and
// every later write of that principal — reaches the real store and is recorded.
type panicCaptureWriteProbe struct {
	proxymemory.Store

	panicPrincipal string
	payload        any
	entered        chan struct{}
	release        chan struct{}

	mu      sync.Mutex
	claimed bool
	written []proxymemory.SessionCapture
}

func (p *panicCaptureWriteProbe) UpsertSession(ctx context.Context, c proxymemory.SessionCapture) (proxymemory.UpsertOutcome, error) {
	p.mu.Lock()
	shouldPanic := !p.claimed && c.Owner.PrincipalID == p.panicPrincipal
	if shouldPanic {
		p.claimed = true
	}
	p.mu.Unlock()
	if shouldPanic {
		// Exactly one goroutine takes this branch, so the signal closes once.
		close(p.entered)
		select {
		case <-p.release:
		case <-ctx.Done():
		}
		panic(p.payload)
	}
	outcome, err := p.Store.UpsertSession(ctx, c)
	p.mu.Lock()
	p.written = append(p.written, c)
	p.mu.Unlock()
	return outcome, err
}

// captures returns the writes that reached the real store, in write order.
func (p *panicCaptureWriteProbe) captures() []proxymemory.SessionCapture {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]proxymemory.SessionCapture(nil), p.written...)
}

// captureLifecycleFor returns the generation's capture lifecycle, so a case can
// start and stop the composed writer explicitly.
func captureLifecycleFor(t *testing.T, out GenerationOutput) captureLifecycle {
	t.Helper()
	for _, lifecycle := range out.Lifecycles {
		if candidate, ok := lifecycle.(captureLifecycle); ok && candidate.capture != nil {
			return candidate
		}
	}
	t.Fatal("the composed generation must append the capture lifecycle")
	return captureLifecycle{}
}

// TestProxyMemoryComposedCapturePanicKeepsServingPrimaryTraffic is the live-traffic
// case: one principal's transcript write is held open and then panics inside the
// composed capture writer while further authenticated requests are served through
// the real executor. Every request completes, the backend receives each one, the
// panicking write is counted without its payload reaching the log, another
// principal's capture is still written, and the writer still joins on Stop.
func TestProxyMemoryComposedCapturePanicKeepsServingPrimaryTraffic(t *testing.T) {
	ctx := context.Background()
	continuityDB := certificationOpenSQLite(t,
		certificationSQLiteDSN(filepath.Join(t.TempDir(), "proxy-memory-composed-panic.db")))
	memoryDB := certificationOpenSQLite(t,
		certificationSQLiteDSN(filepath.Join(t.TempDir(), "proxy-memory-composed-panic-memory.db")))
	require.NoError(t, proxymemorystore.EnsureSchema(ctx, memoryDB))
	continuity, err := bunstore.New(continuityDB)
	require.NoError(t, err)
	logs := &proxyMemoryLogCapture{}
	registry := prometheus.NewRegistry()
	process, err := NewProcess(ctx, ProcessInput{
		Logger:           slog.New(logs),
		BunDB:            continuityDB,
		ContinuityStore:  continuity,
		MetricsRegistry:  registry,
		FeatureDatabases: &proxyMemoryTestDatabases{database: memoryDB, identity: "composed-panic-memory"},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = process.Close() })

	probe := &panicCaptureWriteProbe{
		panicPrincipal: sentinelPrincipalA,
		payload:        proxyMemoryComposedPanicPayload,
		entered:        make(chan struct{}),
		release:        make(chan struct{}),
	}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(probe.release) }) }
	t.Cleanup(release)
	proxyMemoryInstallCompositionStore(t, func(store proxymemory.Store) proxymemory.Store {
		probe.Store = store
		return probe
	})

	// The sentinel registration admits both principals, and the composed
	// auxiliary client is present because the composition requires it.
	out, err := process.CompileGeneration(ctx, GenerationInput{
		Registrations: sentinelRegistrations(t), BackgroundClient: &sentinelAuxClient{},
	})
	require.NoError(t, err)
	require.NotNil(t, proxyMemoryCaptureTransform(out),
		"the composed generation must contribute the capture plane")
	lifecycle := captureLifecycleFor(t, out)
	require.NoError(t, lifecycle.Start(ctx))
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer stopCancel()
	// The stop ctx outlives the test body's explicit stop: t.Cleanup runs after
	// the deferred cancel, so the safety-net stop keeps its own fresh budget.
	t.Cleanup(func() {
		release()
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanupCancel()
		if err := lifecycle.Stop(cleanupCtx); err != nil {
			t.Errorf("capture stop after the panicking composed write: %v", err)
		}
	})

	backend := &sentinelBackend{}
	executor := sentinelExecutor(t, continuityDB, out, backend)

	// ---- principal A's first turn: served, then its capture write is held open
	// inside the writer.
	first := sentinelServe(t, executor, sentinelScope(sentinelPrincipalA), sentinelCodexTurn("composed-panic-a1"), backend)
	require.False(t, sentinelCallCarries(first, sentinelSummary),
		"the first turn of a fresh session has no published summary to recall")
	select {
	case <-probe.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the composed capture writer never reached the panicking write")
	}

	// ---- While that write is still in flight, more primary traffic is served.
	// The request path never waits for the writer, so every turn completes and
	// reaches the backend.
	second := sentinelServe(t, executor, sentinelScope(sentinelPrincipalA), sentinelCodexTurn("composed-panic-a2"), backend)
	require.False(t, sentinelCallCarries(second, sentinelSummary),
		"the second fresh session has no published summary either")
	third := sentinelServe(t, executor, sentinelScope(sentinelPrincipalB), sentinelCodexTurn("composed-panic-b1"), backend)
	require.False(t, sentinelCallCarries(third, sentinelSummary))
	require.Equal(t, 3, backend.callCount(), "every primary request must reach the backend")

	// Releasing the held write lets it panic inside the writer, which must contain
	// it and keep draining the captures queued behind it.
	release()
	require.NoError(t, lifecycle.Stop(stopCtx), "the writer must join after the composed panic")

	require.Equal(t, 1.0, proxyMemoryCounterValue(t, registry, proxymemory.EventCaptureError),
		"the panicking composed write must be counted as a failed capture")
	require.Equal(t, 2.0, proxyMemoryCounterValue(t, registry, proxymemory.EventCaptureRecorded),
		"the two healthy turns behind the panic must still be captured")

	projectKey := proxymemory.ProjectKey(proxymemory.NormalizePath(sentinelProjectPath))
	ownerA := proxymemory.Owner{TenantID: sentinelTenant, PrincipalID: sentinelPrincipalA, ProjectKey: projectKey}
	ownerB := proxymemory.Owner{TenantID: sentinelTenant, PrincipalID: sentinelPrincipalB, ProjectKey: projectKey}
	require.Equal(t, 1, sentinelCapturedSessions(t, memoryDB, ownerA),
		"principal A's later turn must be durable")
	require.Equal(t, 1, sentinelCapturedSessions(t, memoryDB, ownerB),
		"principal B's capture must be durable")

	captures := probe.captures()
	require.Len(t, captures, 2, "the panicking write records nothing; the two healthy ones record")
	// The panicking write belongs to principal A's FIRST session; A's second
	// session is a different A-leg and must still be captured. A retried panicking
	// capture would show as a second durable write under A.
	perPrincipal := map[string]int{}
	for _, capture := range captures {
		perPrincipal[capture.Owner.PrincipalID]++
	}
	require.Equal(t, 1, perPrincipal[sentinelPrincipalA],
		"principal A's panicking capture must not be retried into a second durable write")
	require.Equal(t, 1, perPrincipal[sentinelPrincipalB],
		"principal B's capture must reach the real store")

	// The composed diagnostics stay content-free: no payload, principal, A-leg,
	// project or transaction text.
	for _, record := range logs.snapshot() {
		text := proxyMemoryLogRecordText(record)
		for _, forbidden := range []string{
			proxyMemoryComposedPanicPayload, sentinelPrincipalA, sentinelPrincipalB,
			"composed-panic-a1", "composed-panic-a2", "composed-panic-b1",
			sentinelProjectPath, sentinelSummary,
		} {
			require.NotContains(t, text, forbidden, "composed capture diagnostic leaks %q: %q", forbidden, text)
		}
	}
}

// panicFirstTurnProbe decorates the composed memory store and panics inside the
// first-turn write: before its commit (nothing persisted) or after it (the
// ambiguous commit — durable, but not reported to the caller).
type panicFirstTurnProbe struct {
	proxymemory.Store

	panicPrincipal  string
	commitThenPanic bool
	payload         any

	mu      sync.Mutex
	panics  int
	commits int
}

func (p *panicFirstTurnProbe) CommitFirstTurn(ctx context.Context, job proxymemory.FirstTurnJob) (bool, error) {
	if job.Principal.PrincipalID != p.panicPrincipal {
		return p.Store.CommitFirstTurn(ctx, job)
	}
	p.mu.Lock()
	alreadyPanicked := p.panics > 0
	if !alreadyPanicked {
		p.panics++
	}
	p.mu.Unlock()
	if alreadyPanicked {
		// A retried write reaches the store, so a silent duplicate becomes
		// observable instead of hiding behind the probe.
		return p.Store.CommitFirstTurn(ctx, job)
	}
	if !p.commitThenPanic {
		panic(p.payload)
	}
	committed, err := p.Store.CommitFirstTurn(ctx, job)
	if err != nil {
		return committed, err
	}
	if committed {
		p.mu.Lock()
		p.commits++
		p.mu.Unlock()
	}
	panic(p.payload)
}

// committedCount returns how many durable commits this probe observed.
func (p *panicFirstTurnProbe) committedCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.commits
}

// TestProxyMemoryComposedFirstTurnPanicNeverCommitsTwice proves the durable half of
// the composed capture panic: a first-turn write that panics AFTER its commit stays
// durable exactly once (never written twice), and a write that panics before its
// commit leaves no binding at all, so no capture is authorized for that A-leg.
func TestProxyMemoryComposedFirstTurnPanicNeverCommitsTwice(t *testing.T) {
	for _, tc := range []struct {
		name            string
		commitThenPanic bool
		wantBinding     bool
	}{
		{name: "ambiguous commit stays durable exactly once", commitThenPanic: true, wantBinding: true},
		{name: "rolled-back write leaves no binding", commitThenPanic: false, wantBinding: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			continuityDB := certificationOpenSQLite(t,
				certificationSQLiteDSN(filepath.Join(t.TempDir(), "composed-first-turn.db")))
			memoryDB := certificationOpenSQLite(t,
				certificationSQLiteDSN(filepath.Join(t.TempDir(), "composed-first-turn-memory.db")))
			require.NoError(t, proxymemorystore.EnsureSchema(ctx, memoryDB))
			continuity, err := bunstore.New(continuityDB)
			require.NoError(t, err)
			process, err := NewProcess(ctx, ProcessInput{
				Logger:           slog.Default(),
				BunDB:            continuityDB,
				ContinuityStore:  continuity,
				MetricsRegistry:  prometheus.NewRegistry(),
				FeatureDatabases: &proxyMemoryTestDatabases{database: memoryDB, identity: "composed-first-turn-memory"},
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = process.Close() })

			probe := &panicFirstTurnProbe{
				panicPrincipal:  sentinelPrincipalA,
				commitThenPanic: tc.commitThenPanic,
				payload:         proxyMemoryComposedPanicPayload,
			}
			proxyMemoryInstallCompositionStore(t, func(store proxymemory.Store) proxymemory.Store {
				probe.Store = store
				return probe
			})
			out, err := process.CompileGeneration(ctx, GenerationInput{
				Registrations: sentinelRegistrations(t), BackgroundClient: &sentinelAuxClient{},
			})
			require.NoError(t, err)
			lifecycle := captureLifecycleFor(t, out)
			require.NoError(t, lifecycle.Start(ctx))
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer stopCancel()
			t.Cleanup(func() { _ = lifecycle.Stop(context.Background()) })

			backend := &sentinelBackend{}
			executor := sentinelExecutor(t, continuityDB, out, backend)
			served := sentinelServe(t, executor, sentinelScope(sentinelPrincipalA), sentinelCodexTurn("composed-first-turn"), backend)
			require.False(t, sentinelCallCarries(served, sentinelSummary),
				"a fresh session has no published summary to recall")
			require.NoError(t, lifecycle.Stop(stopCtx),
				"the writer must join after the composed first-turn panic")

			projectKey := proxymemory.ProjectKey(proxymemory.NormalizePath(sentinelProjectPath))
			var bindings int
			require.NoError(t, memoryDB.NewRaw(
				`SELECT count(*) FROM proxy_memory_session_bindings WHERE tenant_id = ? AND principal_id = ? AND project_key = ?`,
				sentinelTenant, sentinelPrincipalA, projectKey).Scan(ctx, &bindings))
			if tc.wantBinding {
				require.Equal(t, 1, bindings, "a committed decision must be durable")
				require.Equal(t, 1, probe.committedCount(), "a committed decision must never be written twice")
			} else {
				require.Zero(t, bindings, "a panicking pre-commit write must leave no binding")
				require.Zero(t, probe.committedCount(), "a panicking pre-commit write must persist nothing")
			}
		})
	}
}
