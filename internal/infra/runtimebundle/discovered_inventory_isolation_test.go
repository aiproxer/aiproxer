package runtimebundle

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/infra/runtimehost"
	"github.com/aiproxer/aiproxer/internal/pluginreg"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	bpkit "github.com/aiproxer/aiproxer/internal/testkit/backendplugin"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestDiscoveredInventoryRejectedCandidatePreservesActiveAdmission(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), backendPanicTestTimeout)
	defer cancel()
	var next atomic.Value
	next.Store("model-a")
	discovered := make(chan string, 8)
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	refreshEntered, releaseRefresh := make(chan struct{}), make(chan struct{})
	finishRefresh := sync.OnceFunc(func() { close(releaseRefresh) })
	defer finishRefresh()
	fixture := newBackendResourceFixtureWithInventory(t, bpkit.ModeValid, func(inst backendplugin.ConfiguredInstance) backendplugin.ConfiguredInstance {
		return &statefulInventoryInstance{
			ConfiguredInstance: inst, source: &next, discovered: discovered, entered: entered, release: release,
			beforeList: func(model string) {
				if model == "late-model" {
					close(refreshEntered)
					select {
					case <-releaseRefresh:
					case <-ctx.Done():
					}
				}
			},
		}
	})
	checkDiscovery := func(t *testing.T, want string) {
		t.Helper()
		select {
		case model := <-discovered:
			require.Equal(t, want, model)
		case <-ctx.Done():
			t.Fatalf("did not discover %s: %v", want, ctx.Err())
		}
	}
	hasModel := func(bundle *GenerationBundle, model string) bool {
		_, found := bundle.models.models.Lookup("fixture/" + model)
		return found
	}
	mgr := runtimehost.NewManager(4, nil)
	t.Cleanup(func() { require.NoError(t, mgr.ShutdownDetached(context.Background())) })
	candidate := func(t *testing.T, version int) *config.Config {
		t.Helper()
		cfg := backendResourceCandidate(t, version, nil)
		cfg.Plugins.Backends = []config.PluginConfig{
			cfg.Plugins.Backends[0],
			{ID: "local-stub", Enabled: true},
		}
		cfg.Routing.DefaultRoute = "synthetic-000:model-a"
		return cfg
	}
	active := backendResourceGenerationBundle(t, fixture.compile(t, candidate(t, 0), false))
	old := mgr.PrepareRequestPlane("old", active)
	require.NoError(t, mgr.Publish(old))
	checkDiscovery(t, "model-a")
	require.True(t, hasModel(active, "model-a"))
	pin, ok := mgr.Acquire()
	require.True(t, ok)
	defer pin.Release()

	backend := generationResourceBackend(t, active, "synthetic-000")
	route := func(id, model string) routing.AttemptCandidate {
		return routing.AttemptCandidate{Primary: routing.Primary{Backend: id, Model: model}}
	}
	stream, err := backend.Open(ctx, backendResourceCall("held"), route("synthetic-000", "model-a"))
	require.NoError(t, err)
	defer func() { unblock(); _ = stream.Close() }()
	backendResourcePoolWaitSignal(t, entered, "active connector execution")

	recv := func(b execBackendForGeneration, id, model string) error {
		stream, err := b.Open(ctx, backendResourceCall("new"), route(id, model))
		if err != nil {
			return err
		}
		defer func() { _ = stream.Close() }()
		_, err = stream.Recv(ctx)
		return err
	}
	assertServingA := func(t *testing.T) {
		t.Helper()
		require.Same(t, old, mgr.Active())
		require.True(t, hasModel(active, "model-a"))
		require.False(t, hasModel(active, "model-b"))
		require.NoError(t, recv(backend, "synthetic-000", "model-a"))
		require.ErrorContains(t, recv(backend, "synthetic-000", "model-b"), "connector did not admit requested model")
		require.NoError(t, recv(generationResourceBackend(t, active, "local-stub"), "local-stub", "stub-default"))
	}

	next.Store("model-b")
	for i, failure := range []string{"error", "panic", "canceled"} {
		t.Run(failure, func(t *testing.T) {
			candidateCtx, cancelCandidate := context.WithCancel(ctx)
			defer cancelCandidate()
			staged, reject := make(chan struct{}), make(chan struct{})
			rejectCandidate := sync.OnceFunc(func() { close(reject) })
			defer rejectCandidate()
			done := make(chan error, 1)
			cfg := candidate(t, 1)
			go func() {
				_, err := CompileGeneration(candidateCtx, GenerationCompileInput{
					Process: fixture.process, Candidate: cfg,
					Compose: func(ctx context.Context, _ *config.Config, _ *slog.Logger, _ httpcontract.StandardHTTPInput) (http.Handler, error) {
						close(staged)
						select {
						case <-ctx.Done():
							return nil, ctx.Err()
						case <-reject:
						}
						if failure == "panic" {
							panic("candidate composer failure")
						}
						return nil, errors.New("candidate composer rejected")
					},
				})
				done <- err
			}()
			checkDiscovery(t, "model-b")
			backendResourcePoolWaitSignal(t, staged, "candidate discovery and composition")
			assertServingA(t)
			if failure == "canceled" {
				cancelCandidate()
			} else {
				rejectCandidate()
			}
			select {
			case err := <-done:
				switch failure {
				case "error":
					require.ErrorContains(t, err, "candidate composer rejected")
				case "panic":
					require.ErrorContains(t, err, "compose panic")
				case "canceled":
					require.ErrorIs(t, err, context.Canceled)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			assertServingA(t)
			require.EqualValues(t, i+2, fixture.counts().PhysicalBuilds)
			require.EqualValues(t, i+1, fixture.counts().PhysicalCleanups)
		})
	}

	next.Store("late-model")
	refreshCtx, cancelRefresh := context.WithCancel(ctx)
	defer cancelRefresh()
	refreshDone := make(chan struct{})
	go func() {
		defer close(refreshDone)
		active.models.models.RunRefresh(refreshCtx)
	}()
	backendResourcePoolWaitSignal(t, refreshEntered, "old refresh in connector")

	next.Store("model-b")
	replacement := backendResourceGenerationBundle(t, fixture.compile(t, candidate(t, 2), true))
	require.NoError(t, mgr.Publish(mgr.PrepareRequestPlane("replacement", replacement)))
	checkDiscovery(t, "model-b")
	require.True(t, hasModel(replacement, "model-b"))
	replacementBackend := generationResourceBackend(t, replacement, "synthetic-000")
	require.NoError(t, recv(replacementBackend, "synthetic-000", "model-b"))
	require.NoError(t, recv(backend, "synthetic-000", "model-a"), "pinned generation retains its connector")

	cancelRefresh()
	finishRefresh()
	checkDiscovery(t, "late-model")
	backendResourcePoolWaitSignal(t, refreshDone, "old refresh completion")
	require.False(t, hasModel(active, "late-model"))
	require.False(t, hasModel(replacement, "late-model"))
	require.True(t, hasModel(replacement, "model-b"))
	require.NoError(t, recv(replacementBackend, "synthetic-000", "model-b"))
	require.ErrorContains(t, recv(replacementBackend, "synthetic-000", "late-model"), "connector did not admit requested model")

	unblock()
	_, err = stream.Recv(ctx)
	require.NoError(t, err, "retained stream survives rejected and successful reloads")
	for err == nil {
		_, err = stream.Recv(ctx)
	}
	require.ErrorIs(t, err, io.EOF, "retained stream finishes normally")
	pin.Release()
	require.NoError(t, mgr.ShutdownDetached(ctx))
	require.EqualValues(t, 5, fixture.counts().PhysicalCleanups)
	require.Zero(t, fixture.counts().OwnedEntries)
}

func TestDiscoveredInventoryConcurrentBuildsDoNotShareSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), backendPanicTestTimeout)
	defer cancel()
	entered, release := make(chan struct{}), make(chan struct{})
	var configured atomic.Int32
	fixture := newBackendResourceFixtureWithInventory(t, bpkit.ModeValid, func(inst backendplugin.ConfiguredInstance) backendplugin.ConfiguredInstance {
		if configured.Add(1) == 1 {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		return inst
	})
	type outcome struct {
		result pluginreg.BackendBuildResult
		err    error
	}
	results := make(chan outcome, 2)
	for range 2 {
		go func() {
			result, err := fixture.process.FactoryCatalog.BuildBackendWithLifecycleContext(
				ctx, backendResourceSyntheticKind, "overlap", yaml.Node{}, nil, pluginreg.BackendFactoryDeps{},
			)
			results <- outcome{result, err}
		}()
	}
	backendResourcePoolWaitSignal(t, entered, "first connector configure")
	entry, _, _ := backendResourceSingleEntrySnapshot(t, fixture.pool)
	backendResourcePoolWaitForClaims(t, fixture.pool, entry.identity, 2)
	close(release)
	for range 2 {
		select {
		case out := <-results:
			require.NoError(t, out.err)
			require.NoError(t, out.result.Cleanup())
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	require.EqualValues(t, 2, configured.Load())
	require.EqualValues(t, 2, fixture.counts().PhysicalCleanups)
}

type statefulInventoryInstance struct {
	backendplugin.ConfiguredInstance
	source     *atomic.Value
	allowed    atomic.Value
	discovered chan<- string
	entered    chan<- struct{}
	release    <-chan struct{}
	beforeList func(string)
}

func (s *statefulInventoryInstance) ListModels(context.Context, uint32) (backendplugin.ListModelsResponse, error) {
	model, _ := s.source.Load().(string)
	s.beforeList(model)
	s.allowed.Store(model)
	s.discovered <- model
	return backendplugin.ListModelsResponse{
		Models:          []backendplugin.ModelDescriptor{{CanonicalModelID: "fixture/" + model, NativeModelID: model, FactoryKind: "fake"}},
		InventorySource: "fixture", FetchedUnixMS: 1,
	}, nil
}

func (s *statefulInventoryInstance) Execute(stream backendplugin.ExecuteStream) error {
	start, err := stream.Recv()
	if err != nil {
		return err
	}
	if start.Invocation.NativeModelID != s.allowed.Load() {
		return errors.New("connector did not admit requested model")
	}
	if start.Invocation.RequestID == "held" {
		close(s.entered)
		select {
		case <-s.release:
		case <-stream.Context().Done():
			return stream.Context().Err()
		}
	}
	return s.ConfiguredInstance.Execute(&inventoryReplayStart{ExecuteStream: stream, start: &start})
}

type inventoryReplayStart struct {
	backendplugin.ExecuteStream
	start *backendplugin.ClientFrame
}

func (s *inventoryReplayStart) Recv() (backendplugin.ClientFrame, error) {
	if s.start == nil {
		return s.ExecuteStream.Recv()
	}
	start := *s.start
	s.start = nil
	return start, nil
}
