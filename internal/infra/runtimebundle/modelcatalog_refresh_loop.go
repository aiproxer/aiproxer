package runtimebundle

import (
	"context"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/modelcatalog"
)

func runModelCatalogRefreshLoop(ctx context.Context, cat *modelcatalog.CatalogRuntime, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cat.RunRefresh(ctx)
		}
	}
}
