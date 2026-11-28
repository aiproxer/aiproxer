package runtimebundle

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"os/exec"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/modelcatalog"
	"github.com/stretchr/testify/require"
)

const catalogPanicPayload = "private catalog refresh payload"

func TestCatalogRefreshPanicsPreserveSnapshotAndRetry(t *testing.T) {
	const child = "AIP_TEST_CATALOG_REFRESH_PANIC"
	if os.Getenv(child) != "1" {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$")
		cmd.Env = append(os.Environ(), child+"=1")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return
	}

	var calls int
	synctest.Test(t, func(t *testing.T) {
		old := modelcatalog.Snapshot{Generation: "old", Index: modelcatalog.NewSnapshotIndex(nil)}
		next := modelcatalog.Snapshot{Generation: "next", Index: modelcatalog.NewSnapshotIndex(nil)}
		cache := &panicCatalogCache{snapshot: old}
		fetchStarted := make(chan struct{}, 1)
		entered := make(chan struct{})
		canceled := make(chan struct{})
		release := make(chan struct{})
		source := catalogSourceFunc(func(ctx context.Context) (modelcatalog.Snapshot, error) {
			calls++
			if calls < 4 {
				fetchStarted <- struct{}{}
			}
			switch calls {
			case 1:
				panic(catalogPanicPayload)
			case 4:
				close(entered)
				<-ctx.Done()
				close(canceled)
				<-release
				return modelcatalog.Snapshot{}, ctx.Err()
			}
			return next, nil
		})
		var logs bytes.Buffer
		log := slog.New(slog.NewTextHandler(&logs, nil))
		cat := modelcatalog.NewCatalogRuntime(modelcatalog.RuntimeConfig{Source: source, Cache: cache, Log: log})
		require.NoError(t, cat.Start(t.Context()))
		ledger := NewResourceLedger()
		startOwnedLoop(t.Context(), ledger, "catalog-refresh", PhaseQuiesce, log, func(ctx context.Context) {
			runModelCatalogRefreshLoop(ctx, cat, time.Second)
		})
		for _, step := range []struct {
			failure  modelcatalog.RefreshFailureCategory
			snapshot modelcatalog.Snapshot
		}{
			{modelcatalog.RefreshFailureFetch, old},
			{modelcatalog.RefreshFailureCache, old},
			{modelcatalog.RefreshFailureNone, next},
		} {
			<-fetchStarted
			synctest.Wait()
			got, ok := cat.Active()
			require.True(t, ok)
			require.Equal(t, step.snapshot, got)
			persisted, err := cache.Load(t.Context())
			require.NoError(t, err)
			require.Equal(t, step.snapshot, persisted)
			require.Equal(t, step.failure, cat.LastRefreshFailure())
		}

		require.Contains(t, logs.String(), "category=fetch panic_boundary=owned_worker operation=refresh_model_catalog")
		require.Contains(t, logs.String(), "category=cache panic_boundary=owned_worker operation=refresh_model_catalog")
		require.NotContains(t, logs.String(), "generation worker stopped")
		require.NotContains(t, logs.String(), catalogPanicPayload)

		<-entered
		done := make(chan error, 1)
		go func() { done <- ledger.Quiesce(t.Context()) }()
		<-canceled
		synctest.Wait()
		select {
		case err := <-done:
			t.Errorf("ledger returned before the refresh exited: %v", err)
		default:
		}
		close(release)
		if !t.Failed() {
			require.NoError(t, <-done)
		}
	})
	require.Equal(t, 4, calls)
}

type catalogSourceFunc func(context.Context) (modelcatalog.Snapshot, error)

func (f catalogSourceFunc) Fetch(ctx context.Context) (modelcatalog.Snapshot, error) { return f(ctx) }

type panicCatalogCache struct {
	mu       sync.Mutex
	snapshot modelcatalog.Snapshot
	saves    int
}

func (c *panicCatalogCache) Load(context.Context) (modelcatalog.Snapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.snapshot, nil
}

func (c *panicCatalogCache) Save(_ context.Context, snapshot modelcatalog.Snapshot) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.saves++
	if c.saves == 1 {
		panic(catalogPanicPayload)
	}
	c.snapshot = snapshot
	return nil
}

func TestStartOwnedLoopReportsEscapedRefreshPanic(t *testing.T) {
	for _, worker := range []string{"catalog-refresh", "model-registry-refresh"} {
		t.Run(worker, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var logs bytes.Buffer
				log := slog.New(slog.NewTextHandler(&logs, nil))
				ledger := NewResourceLedger()
				startOwnedLoop(t.Context(), ledger, worker, PhaseQuiesce, log, func(context.Context) {
					panic(catalogPanicPayload)
				})
				synctest.Wait()
				require.NoError(t, ledger.Quiesce(t.Context()))
				require.Contains(t, logs.String(), "generation worker stopped")
				require.Contains(t, logs.String(), "panic_boundary=owned_worker operation="+worker)
				require.NotContains(t, logs.String(), catalogPanicPayload)
			})
		})
	}
}
