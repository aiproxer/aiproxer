package runtimebundle

import (
	"context"
	"fmt"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/infra/adminblocks"
)

func (b *adminBlockMutations) begin() (func(), error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closing {
		return nil, adminblocks.ErrUnavailable
	}
	b.commits.Add(1)
	return b.commits.Done, nil
}

func (b *adminBlockMutations) Close() error {
	b.mu.Lock()
	b.closing = true
	b.mu.Unlock()
	b.commits.Wait()
	if b.cancel != nil {
		b.cancel()
	}
	b.worker.Wait()
	return nil
}

func configureAdminBlocks(ctx context.Context, ps *ProcessServices, register func(func() error)) error {
	cfg := ps.cfg
	if cfg.AdminBlocks == nil {
		ps.Logger.Warn("admin blocks are process-local; durability not configured", "controls", "identity,address,session")
		return nil
	}
	database := borrowContinuityDB(ps.Continuity)
	if database == nil {
		return fmt.Errorf("admin blocks require durable continuity persistence")
	}
	storeKind := config.EffectiveContinuityStore(cfg.Continuity)
	switch storeKind {
	case "sqlite":
		if err := adminblocks.Migrate(ctx, database); err != nil {
			return fmt.Errorf("admin blocks schema unavailable")
		}
	case "postgres":
		if cfg.Database.EffectiveConnectionMode() == config.DatabaseConnectionModeDirect && cfg.Database.EffectiveSchemaMode() == config.DatabaseSchemaModeAutoMigrate {
			if err := migratePostgresAdmin(ctx, cfg.Continuity.PostgresDSN, adminblocks.Migrate); err != nil {
				return fmt.Errorf("admin blocks schema unavailable")
			}
		}
	default:
		return fmt.Errorf("admin blocks require durable continuity persistence")
	}
	store, err := adminblocks.OpenStore(ctx, database)
	if err != nil {
		return fmt.Errorf("admin blocks store unavailable")
	}
	b := &adminBlockMutations{repository: store, scope: cfg.AdminBlocks.Scope, identity: ps.IdentityBlocks, address: ps.IPBlocks, session: ps.ALegLifecycle}
	if err := b.refresh(ctx); err != nil {
		return fmt.Errorf("admin blocks hydration unavailable")
	}
	ps.AdminBlocks = b
	// ProcessServices.Close, not the startup-only context, owns this lifetime.
	workerCtx, cancel := context.WithCancel(context.Background())
	b.cancel = cancel
	register(b.Close)
	b.worker.Go(func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				safety.LogPanic(workerCtx, ps.Logger, "admin block convergence stopped", safety.Capture(safety.BoundaryWorker, "admin-block-convergence", recovered))
			}
		}()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		degraded := false
		for {
			select {
			case <-workerCtx.Done():
				return
			case <-ticker.C:
				err := b.refresh(workerCtx)
				if workerCtx.Err() != nil {
					return
				}
				if err != nil && !degraded {
					ps.Logger.Warn("admin block convergence degraded", "category", "store-unavailable")
				} else if err == nil && degraded {
					ps.Logger.Info("admin block convergence recovered")
				}
				degraded = err != nil
			}
		}
	})
	return nil
}

func (b *adminBlockMutations) refresh(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for _, kind := range []adminblocks.Kind{adminblocks.Identity, adminblocks.Address, adminblocks.Session} {
		snapshot, err := b.repository.Snapshot(ctx, b.scope, kind, time.Now())
		if err != nil {
			return err
		}
		switch kind {
		case adminblocks.Identity:
			err = b.applyIdentitySnapshot(snapshot)
		case adminblocks.Address:
			err = b.applyAddressSnapshot(snapshot)
		case adminblocks.Session:
			var blocks []leglifecycle.SessionBlock
			blocks, err = sessionSnapshot(snapshot)
			if err == nil {
				err = b.session.ApplySessionSnapshot(snapshot.Revision, blocks)
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}
