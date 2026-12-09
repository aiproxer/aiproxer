package runtimebundle

import (
	"context"
	"log/slog"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/modelregistry"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	modelregistryfile "github.com/aiproxer/aiproxer/internal/infra/modelregistry/filestore"
)

func startModelRegistryRuntime(
	discovery, parent context.Context,
	settings config.ModelInventoryConfig,
	inventories []modelregistry.BackendInventory,
	routePrefixes []string,
	log *slog.Logger,
	ledger *ResourceLedger,
	authority *modelregistryfile.WriteAuthority,
) (*modelregistry.Runtime, *modelregistry.Registry, error) {
	rc := modelregistry.RuntimeConfig{Inventories: inventories, Log: log}
	if !settings.PinnedModelsOnly {
		rc.NamedModelPrefixes = routing.NewPrefixSet(routePrefixes)
	}
	var cache *modelregistryfile.Staged
	if path := strings.TrimSpace(settings.CachePath); path != "" {
		cache = modelregistryfile.NewStaged(path, authority)
		rc.Cache = cache
	}
	rt := modelregistry.NewRuntime(rc)
	if cache != nil {
		ledger.AddAction("model-inventory-cache", PhasePublish, func(ctx context.Context) error {
			if err := cache.Publish(ctx); err != nil {
				rt.ReportCacheWriteFailure()
			}
			return nil
		}, nil)
	}
	refresh := settings.EffectiveRefreshEnabled() && rt.HasRefreshableInventory()
	ctx, cancel := context.WithCancel(discovery)
	defer cancel()
	stop := context.AfterFunc(parent, cancel)
	defer stop()
	if parent.Err() != nil {
		cancel()
	}
	if err := rt.Start(ctx); err != nil {
		return nil, nil, err
	}
	reg := rt.ActiveRegistry()
	if interval := settings.RefreshIntervalDuration(); refresh && interval > 0 {
		startOwnedLoop(parent, ledger, "model-registry-refresh", PhaseQuiesce, log, func(ctx context.Context) {
			if cache == nil || cache.AwaitPublication(ctx) {
				rt.RunPeriodicRefresh(ctx, interval)
			}
		})
	}
	return rt, reg, nil
}
