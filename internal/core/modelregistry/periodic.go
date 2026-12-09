package modelregistry

import (
	"context"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/modelinventory"
)

// HasRefreshableInventory reports whether periodic discovery can fetch models.
func (r *Runtime) HasRefreshableInventory() bool {
	for _, inv := range r.cfg.Inventories {
		if inv.Provider == nil {
			continue
		}
		if static, ok := inv.Provider.(modelinventory.StaticInventory); ok && static.StaticInventory() {
			continue
		}
		return true
	}
	return false
}

// RunPeriodicRefresh ticks on the caller's goroutine until ctx is canceled.
func (r *Runtime) RunPeriodicRefresh(ctx context.Context, interval time.Duration) {
	if ctx == nil || interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.RunRefresh(ctx)
		}
	}
}
