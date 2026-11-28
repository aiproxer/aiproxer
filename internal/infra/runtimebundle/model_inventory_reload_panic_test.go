package runtimebundle_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/pluginreg"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/localstub"
	"github.com/aiproxer/aiproxer/internal/stdhttp"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/configreload"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/modelinventory"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

const reloadInventoryPanicPayload = "private reload inventory panic payload"

type reloadPanicInventory struct{}

func (reloadPanicInventory) LoadModels(context.Context) (modelinventory.Snapshot, error) {
	panic(reloadInventoryPanicPayload)
}

type reloadPanicStaticInventory struct{ modelinventory.Provider }

func (reloadPanicStaticInventory) StaticInventory() bool {
	panic(reloadInventoryPanicPayload)
}

type reloadPanicAcceptedInventory struct{ modelinventory.Provider }

func (reloadPanicAcceptedInventory) AcceptInventory(models []modelinventory.Model) {
	if len(models) != 0 {
		panic(reloadInventoryPanicPayload)
	}
}

type shutdownPanicInventory struct {
	entered  chan struct{}
	canceled chan struct{}
}

func (p shutdownPanicInventory) LoadModels(ctx context.Context) (modelinventory.Snapshot, error) {
	close(p.entered)
	<-ctx.Done()
	close(p.canceled)
	panic(reloadInventoryPanicPayload)
}

type reloadPanicInventoryLog struct {
	reject atomic.Bool
	log    decisionTestLog
}

func (l *reloadPanicInventoryLog) Write(p []byte) (int, error) {
	if l.reject.Load() && bytes.Contains(p, []byte("modelregistry: inventory load failed")) {
		panic(reloadInventoryPanicPayload)
	}
	return l.log.Write(p)
}

type pinnedInventoryTestStream struct {
	*httptest.ResponseRecorder
	flushed chan struct{}
	release <-chan struct{}
	once    sync.Once
}

func (w *pinnedInventoryTestStream) Flush() {
	w.ResponseRecorder.Flush()
	w.once.Do(func() {
		close(w.flushed)
		<-w.release
	})
}

func TestReloadInventoryPanicsPreserveLiveServing(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	dir := t.TempDir()
	path := filepath.Join(dir, "host.yaml")
	cachePath := filepath.Join(dir, "models.json")
	replaceConfig := func(text, failingBackend string) {
		t.Helper()
		next := filepath.Join(dir, "next.yaml")
		require.NoError(t, os.WriteFile(next, []byte(inventoryPanicHostConfig(text, failingBackend, cachePath)), 0o600))
		require.NoError(t, replaceTestFile(next, path))
	}

	replaceConfig("initial-stream", "")
	logs := &reloadPanicInventoryLog{}
	var physicalCloses, stops atomic.Int32
	var rejectedCleanups, failedBuildCleanups atomic.Int32
	var failedBuildCloses, failedBuildStarts atomic.Int32
	var shutdownCleanups atomic.Int32
	shutdownProvider := shutdownPanicInventory{entered: make(chan struct{}), canceled: make(chan struct{})}
	host, err := runtimebundle.BuildHost(ctx, runtimebundle.BuildHostInput{
		ConfigPath: path, Mandatory: aipsdk.StandardDistributionRequirements(),
		LogWriter: logs, HandlerComposer: stdhttp.ComposeStandardHTTP,
		RegistrySetup: func(reg *pluginreg.Registry) error {
			return reg.RegisterLifecycleBackendWithProfiles("local-stub",
				func(id string, n yaml.Node, _ *http.Client, _ pluginreg.BackendFactoryDeps) (pluginreg.BackendBuildResult, error) {
					be, err := localstub.NewFromYAML(n)
					if err != nil {
						return pluginreg.BackendBuildResult{}, err
					}
					be.BackendPrefixes = []string{id}
					res := pluginreg.BackendBuildResult{Backend: be}
					switch id {
					case "build-error":
						return pluginreg.BackendBuildResult{Cleanup: func() error {
							failedBuildCleanups.Add(1)
							return nil
						}}, fmt.Errorf("backend configuration failed")
					case "build-error-close":
						res.Backend.Close = func() error { failedBuildCloses.Add(1); return nil }
						res.Backend.Start = func(context.Context) error { failedBuildStarts.Add(1); return nil }
						return res, fmt.Errorf("backend configuration failed")
					case "static-panic":
						res.Backend.CleanupIdleTransports = func(context.Context) error { panic(reloadInventoryPanicPayload) }
						res.Backend.Stop = func(context.Context) error {
							stops.Add(1)
							panic(reloadInventoryPanicPayload)
						}
						res.Backend.Close = func() error { physicalCloses.Add(1); return nil }
						res.Backend.ModelInventory = reloadPanicStaticInventory{be.ModelInventory}
						res.Cleanup = func() error { rejectedCleanups.Add(1); return nil }
					case "start-panic":
						res.Backend.Start = func(context.Context) error { panic(reloadInventoryPanicPayload) }
						res.Cleanup = func() error { rejectedCleanups.Add(1); return nil }
					case "accept-panic":
						res.Backend.ModelInventory = reloadPanicAcceptedInventory{be.ModelInventory}
						res.Cleanup = func() error { rejectedCleanups.Add(1); return nil }
					case "shutdown-panic":
						res.Backend.ModelInventory = shutdownProvider
						res.Cleanup = func() error { shutdownCleanups.Add(1); return nil }
					case "bad", "rejected":
						res.Backend.ModelInventory = reloadPanicInventory{}
					}
					return res, nil
				},
				pluginreg.BackendSecurityProfile{CredentialMode: pluginreg.CredentialNone, AccessScope: pluginreg.BackendAccessAny},
				pluginreg.BackendExecutionProfile{Class: aipsdk.BackendExecutionInference},
			)
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, host.Close(closeCtx))
	})
	manager := runtimebundle.HostManager(host)
	initial := manager.Active()
	flushed, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	stream := &pinnedInventoryTestStream{ResponseRecorder: httptest.NewRecorder(), flushed: flushed, release: release}
	go func() {
		defer close(finished)
		host.HTTPHandler().ServeHTTP(stream, inventoryStreamRequest(ctx))
	}()
	released := false
	defer func() {
		if !released {
			close(release)
		}
		select {
		case <-finished:
		case <-ctx.Done():
		}
	}()
	require.NotNil(t, initial)
	select {
	case <-flushed:
	case <-finished:
		t.Fatalf("request finished without flushing a stream: %d %s", stream.Code, stream.Body)
	case <-ctx.Done():
		t.Fatal("live stream did not flush")
	}
	require.NotZero(t, initial.Refs(), "initial request must be pinned to its generation")

	replaceConfig("published-stream", "bad")
	trigger := configreload.Trigger{Kind: configreload.TriggerAPI}
	result := host.Reload(ctx, trigger)
	require.Equal(t, configreload.ResultPublished, result.Category, "%+v", result)
	active := manager.Active()
	require.NotSame(t, initial, active)
	require.NotZero(t, initial.Refs(), "reload must not unpin the live stream")
	models := modelIDs(modelsListFromHandler(ctx, t, host.HTTPHandler()))
	require.Contains(t, models, "good:local-stub/stub-default")
	for _, id := range models {
		require.False(t, strings.HasPrefix(id, "bad:"), "panicking inventory was advertised: %s", id)
	}
	require.Contains(t, logs.log.String(), "isolated panic")

	logs.reject.Store(true)
	replaceConfig("must-not-publish", "rejected")
	result = host.Reload(ctx, trigger)
	require.Equal(t, configreload.ResultPreparationFailed, result.Category, "%+v", result)
	require.Equal(t, "compile", result.ReasonCategory, "%+v", result)
	require.Same(t, active, manager.Active())

	logs.reject.Store(false)
	replaceConfig("build-must-not-publish", "build-error")
	result = host.Reload(ctx, trigger)
	require.Equal(t, configreload.ResultPreparationFailed, result.Category, "%+v", result)
	require.Same(t, active, manager.Active())
	require.EqualValues(t, 1, failedBuildCleanups.Load(), "rollback owns cleanup returned with a factory error")

	replaceConfig("build-must-not-publish", "build-error-close")
	result = host.Reload(ctx, trigger)
	require.Equal(t, configreload.ResultPreparationFailed, result.Category, "%+v", result)
	require.Same(t, active, manager.Active())
	require.EqualValues(t, 1, failedBuildCloses.Load(), "rollback owns Backend.Close even without a separate Cleanup")
	require.Zero(t, failedBuildStarts.Load(), "a partial backend must not be started")

	replaceConfig("static-must-not-publish", "static-panic")
	result = host.Reload(ctx, trigger)
	require.Equal(t, configreload.ResultPreparationFailed, result.Category, "%+v", result)
	require.Same(t, active, manager.Active())
	require.EqualValues(t, 1, rejectedCleanups.Load(), "candidate rollback must release the backend before shutdown")
	require.EqualValues(t, 1, stops.Load(), "idle cleanup panic must not skip Stop")
	require.EqualValues(t, 1, physicalCloses.Load(), "cleanup hook panics must not skip physical Close")

	lastGoodCache, err := os.ReadFile(cachePath)
	require.NoError(t, err)
	require.Contains(t, string(lastGoodCache), "good")
	require.NotContains(t, string(lastGoodCache), "accept-panic")
	replaceConfig("accept-must-not-publish", "accept-panic")
	result = host.Reload(ctx, trigger)
	require.Equal(t, configreload.ResultPreparationFailed, result.Category, "%+v", result)
	require.Same(t, active, manager.Active())
	require.EqualValues(t, 2, rejectedCleanups.Load(), "allowlist callback panic must also release the candidate backend")
	cacheAfterRejection, err := os.ReadFile(cachePath)
	require.NoError(t, err)
	require.Equal(t, lastGoodCache, cacheAfterRejection, "rejected inventory must not replace the fallback cache")
	replaceConfig("start-must-not-publish", "start-panic")
	result = host.Reload(ctx, trigger)
	require.Equal(t, configreload.ResultPreparationFailed, result.Category, "%+v", result)
	require.Same(t, active, manager.Active())
	require.EqualValues(t, 3, rejectedCleanups.Load())
	cacheAfterStartPanic, err := os.ReadFile(cachePath)
	require.NoError(t, err)
	require.Equal(t, lastGoodCache, cacheAfterStartPanic, "a backend start panic must not replace the last-good cache")
	require.NotContains(t, logs.log.String(), reloadInventoryPanicPayload)

	close(release)
	released = true
	select {
	case <-finished:
	case <-ctx.Done():
		t.Fatal("old stream failed to drain")
	}
	require.Equal(t, http.StatusOK, stream.Code, stream.Body.String())
	require.Contains(t, stream.Body.String(), "initial-stream")
	require.Contains(t, stream.Body.String(), "[DONE]")
	require.Zero(t, initial.Refs())
	require.Zero(t, active.Refs(), "rejected candidate left an active generation pin")

	fresh := httptest.NewRecorder()
	host.HTTPHandler().ServeHTTP(fresh, inventoryStreamRequest(ctx))
	require.Equal(t, http.StatusOK, fresh.Code, fresh.Body.String())
	require.Contains(t, fresh.Body.String(), "published-stream")
	require.Zero(t, active.Refs())

	replaceConfig("shutdown-must-not-publish", "shutdown-panic")
	runtimebundle.SetHostStartupContextForTest(ctx, host)
	reloadDone := make(chan configreload.Result, 1)
	go func() { reloadDone <- host.Reload(ctx, trigger) }()
	select {
	case <-shutdownProvider.entered:
	case <-ctx.Done():
		t.Fatal("reload did not enter discovery")
	}
	require.Zero(t, shutdownCleanups.Load(), "candidate must own the backend while discovery runs")
	closeCtx, closeCancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer closeCancel()
	require.NoError(t, host.Close(closeCtx))
	require.NoError(t, ctx.Err(), "shutdown should cancel discovery without canceling startup context")
	select {
	case <-shutdownProvider.canceled:
	default:
		t.Fatal("shutdown did not cancel the discovery context")
	}
	select {
	case result := <-reloadDone:
		require.NotEqual(t, configreload.ResultPublished, result.Category, "%+v", result)
	case <-closeCtx.Done():
		t.Fatal("reload did not settle during shutdown")
	}
	require.EqualValues(t, 1, shutdownCleanups.Load(), "shutdown must release the rejected candidate exactly once")
	require.EqualValues(t, 1, physicalCloses.Load(), "shutdown must not repeat rejected candidate cleanup")
	require.EqualValues(t, 1, failedBuildCleanups.Load(), "shutdown must not repeat partial build cleanup")
	require.EqualValues(t, 1, failedBuildCloses.Load(), "shutdown must not close the partial backend twice")
}

func inventoryStreamRequest(ctx context.Context) *http.Request {
	const body = `{"model":"good:stub-default","messages":[{"role":"user","content":"hi"}],"stream":true}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	return req
}

func inventoryPanicHostConfig(text, failingBackend, cachePath string) string {
	raw := fmt.Sprintf(`server:
  address: "127.0.0.1:0"
routing:
  max_attempts: 2
  default_route: "good:stub-default"
continuity:
  in_memory: true
  store: memory
logging:
  level: warn
  format: text
model_inventory:
  refresh_enabled: true
  cache_path: %q
plugins:
  frontends:
    - id: openai-legacy
      enabled: true
  backends:
    - id: good
      kind: local-stub
      enabled: true
      config:
        text: %q
        input_tokens: 1
        output_tokens: 1
`, cachePath, text)
	if failingBackend != "" {
		raw += fmt.Sprintf("    - id: %s\n      kind: local-stub\n      enabled: true\n", failingBackend)
	}
	return raw
}
