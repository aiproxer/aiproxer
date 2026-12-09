package runtimebundle

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/modelcatalog"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/internal/infra/modelcatalog/modelsdev"
)

const (
	defaultModelCatalogCachePath = "data/model_catalog.json"
	defaultModelCatalogSourceURL = "https://models.dev/api.json"
	defaultModelCatalogInterval  = time.Hour
)

func startModelCatalog(parent context.Context, cfg *config.Config, upstream *http.Client, log *slog.Logger, ledger *ResourceLedger) (*modelcatalog.CatalogRuntime, error) {
	if !modelCatalogStartupNeeded(cfg) {
		return nil, nil
	}
	if ledger == nil {
		return nil, fmt.Errorf("runtimebundle: model catalog requires a resource ledger")
	}
	catalogHTTP, closeCatalogHTTP := cloneCatalogHTTPClient(upstream)
	mc := cfg.ModelCatalog
	cachePath := strings.TrimSpace(mc.CachePath)
	if cachePath == "" {
		cachePath = filepath.Clean(defaultModelCatalogCachePath)
	}
	store := modelsdev.NewFileSnapshotStore(cachePath)
	interval, _ := mc.UpdateIntervalDuration()
	if interval <= 0 {
		interval = defaultModelCatalogInterval
	} else if interval < defaultModelCatalogInterval {
		interval = defaultModelCatalogInterval
	}
	fetchTimeout, _ := mc.FetchTimeoutDuration()
	sourceURL := strings.TrimSpace(mc.SourceURL)
	if sourceURL == "" {
		sourceURL = defaultModelCatalogSourceURL
	}
	src := modelsdev.NewHTTPSource(catalogHTTP, sourceURL, mc.ExternalUpdatesEnabled, fetchTimeout)
	cat := modelcatalog.NewCatalogRuntime(modelcatalog.RuntimeConfig{
		Source: src,
		Cache:  store,
		Log:    log,
	})
	// Rollback unwinds in reverse registration order, joining refresh before disposal.
	ledger.AddClose("catalog", PhaseClose, func() error {
		err := cat.Close()
		closeCatalogHTTP()
		return err
	})
	if err := cat.Start(parent); err != nil {
		return nil, fmt.Errorf("runtimebundle: model catalog runtime start: %w", err)
	}
	if mc.ExternalUpdatesEnabled {
		cat.RunRefresh(parent)
		startOwnedLoop(parent, ledger, "catalog-refresh", PhaseQuiesce, log, func(ctx context.Context) {
			runModelCatalogRefreshLoop(ctx, cat, interval)
		})
	}
	return cat, nil
}

func modelCatalogStartupNeeded(cfg *config.Config) bool {
	if cfg == nil {
		return false
	}
	return cfg.ModelCatalog.Enabled || cfg.ModelCatalog.ExternalUpdatesEnabled
}

func cloneCatalogHTTPClient(upstream *http.Client) (*http.Client, func()) {
	if upstream == nil {
		return &http.Client{}, func() {}
	}
	c := *upstream
	if tr, ok := upstream.Transport.(*http.Transport); ok {
		clone := tr.Clone()
		c.Transport = clone
		return &c, clone.CloseIdleConnections
	}
	// A non-*http.Transport cannot be cloned here. It may be a caller/process-
	// owned injected transport shared by multiple generations, so never claim
	// its CloseIdleConnections hook. Generation-owned underlying transports are
	// already ledgered by buildGenerationObservability.
	return &c, func() {}
}

func routingRuntimeFromModelCatalog(rr runtime.RoutingRuntime, cat *modelcatalog.CatalogRuntime, cfg *config.Config) runtime.RoutingRuntime {
	if cat == nil || cfg == nil || !cfg.ModelCatalog.Enabled {
		return rr
	}
	sizeEstimator := modelcatalog.DefaultSizeEstimator{}
	ovr := modelcatalog.NewOverrideResolver(OverrideSetFromModelCatalog(cfg.ModelCatalog))
	rr.CatalogResolver = modelcatalog.NewCatalogResolver(nil, ovr, true, cat)
	rr.EligibilityResolver = modelcatalog.NewEligibilityResolver(sizeEstimator)
	rr.RequestTokenEstimator = sizeEstimator
	return rr
}
