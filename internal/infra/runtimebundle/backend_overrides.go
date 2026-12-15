package runtimebundle

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	b "github.com/aiproxer/aiproxer/internal/infra/backendoverrides"
	"github.com/aiproxer/aiproxer/internal/infra/runtimehost"
	management "github.com/aiproxer/aiproxer/internal/stdhttp/admin/configreload"
	"golang.org/x/sync/semaphore"
)

const backendOperationTimeout = 10 * time.Second // cold-start schema hydration exceeds a 2s bound on slow/AV-scanned disks

// BackendRuntime owns one convergence worker and borrows the continuity repository.
// The manager owns unresolved candidate/source lifetimes; this adapter retains
// only the original SQL fence needed to read that same operation's receipt.
type BackendRuntime struct {
	store        b.Repository
	state        *backendAdminState
	log          *slog.Logger
	gate         *semaphore.Weighted
	pendingFence b.InventoryFence
	manager      *runtimehost.Manager
	cancel       context.CancelFunc
	done         chan struct{}
	stopped      atomic.Bool
	fenced       atomic.Bool
	degraded     bool
}

func buildBackendRuntime(ctx context.Context, ps *ProcessServices) (*BackendRuntime, error) {
	cfg := ps.cfg
	if cfg.BackendOverrides == nil {
		ps.Logger.WarnContext(ctx, "backend overrides are process-local; configure backend_overrides for durable shared state")
		return nil, nil
	}
	handle := borrowContinuityDB(ps.Continuity)
	if handle == nil {
		return nil, errors.New("runtimebundle: backend overrides require a durable continuity database")
	}
	ctx, cancel := context.WithTimeout(ctx, backendOperationTimeout)
	defer cancel()
	if config.EffectiveContinuityStore(cfg.Continuity) == config.ContinuityStoreSQLite {
		if err := b.Migrate(ctx, handle); err != nil {
			return nil, fmt.Errorf("backend overrides schema: %w", err)
		}
	} else if cfg.Database.EffectiveConnectionMode() == config.DatabaseConnectionModeDirect && cfg.Database.EffectiveSchemaMode() == config.DatabaseSchemaModeAutoMigrate {
		if err := migratePostgresAdmin(ctx, cfg.Continuity.PostgresDSN, b.Migrate); err != nil {
			return nil, fmt.Errorf("backend overrides schema: %w", err)
		}
	}
	if err := b.VerifySchema(ctx, handle); err != nil {
		return nil, fmt.Errorf("backend overrides schema: %w", err)
	}
	return newBackendRuntime(ctx, b.New(handle), &ps.sharedMutable.backendAdmin, ps.Logger, cfg.BackendOverrides)
}

func newBackendRuntime(ctx context.Context, store b.Repository, state *backendAdminState, log *slog.Logger, cfg *config.BackendOverridesConfig) (*BackendRuntime, error) {
	v, err := store.Claim(ctx, cfg.Scope, cfg.InstanceID)
	if err != nil {
		return nil, fmt.Errorf("backend overrides claim: %w", err)
	}
	state.installBackendProjection(v)()
	return &BackendRuntime{store: store, state: state, log: log, gate: semaphore.NewWeighted(1)}, nil
}

// operation serializes admitted SQL with terminal close, never with the local map
// mutex. Every call, including management's detached context, has a fixed deadline.
func (r *BackendRuntime) operation(ctx context.Context, fn func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, backendOperationTimeout)
	defer cancel()
	if err := r.gate.Acquire(ctx, 1); err != nil {
		return err
	}
	defer r.gate.Release(1)
	if r.stopped.Load() || r.fenced.Load() {
		return management.ErrBackendStateUnavailable
	}
	err := fn(ctx)
	if errors.Is(err, b.ErrFence) {
		if r.fenced.CompareAndSwap(false, true) && r.log != nil {
			r.log.ErrorContext(ctx, "backend overrides writer superseded; instance quiesced")
		}
		if r.manager != nil {
			r.manager.BeginShutdown()
		}
	}
	return err
}

func (r *BackendRuntime) mutate(ctx context.Context, id string, disabled bool, reason string) error {
	return r.mutateDecision(ctx, b.Mutation{Backend: id, Disabled: disabled, Reason: reason})
}

func (r *BackendRuntime) mutateDecision(ctx context.Context, m b.Mutation) error {
	return r.operation(ctx, func(ctx context.Context) error {
		r.state.mu.RLock()
		m.Fence, m.Incarnation = r.state.Fence, r.state.Incarnations[m.Backend]
		r.state.mu.RUnlock()
		v, err := r.store.Mutate(ctx, m)
		if v.Outcome != b.Committed {
			return errors.Join(management.ErrBackendStateUnavailable, err)
		}
		r.state.applyBackendProjection(v.Snapshot)
		return nil
	})
}

func (r *BackendRuntime) Accept(ctx context.Context, req runtimehost.PublicationRequest) (runtimehost.PublicationReceipt, error) {
	out := runtimehost.PublicationReceipt{Outcome: runtimehost.PublicationRolledBack}
	err := r.operation(ctx, func(ctx context.Context) error {
		plane, ok := req.Plane.(*GenerationBundle)
		if !ok {
			return errors.New("backend overrides: unsupported request plane")
		}
		r.state.mu.RLock()
		fence := r.state.Fence
		r.state.mu.RUnlock()
		r.pendingFence = fence
		v, err := r.store.AcceptInventory(ctx, b.InventoryChange{Fence: fence, OperationID: req.OperationID, IDs: plane.BackendIDs()})
		out = r.receipt(v)
		return err
	})
	return out, err
}

func (r *BackendRuntime) Resolve(ctx context.Context, op string) (runtimehost.PublicationReceipt, error) {
	out := runtimehost.PublicationReceipt{Outcome: runtimehost.PublicationUnknown}
	err := r.operation(ctx, func(ctx context.Context) error {
		v, err := r.store.ResolveInventory(ctx, r.pendingFence, op)
		out = r.receipt(v)
		return err
	})
	return out, err
}

func (r *BackendRuntime) receipt(v b.InventoryReceipt) runtimehost.PublicationReceipt {
	out := runtimehost.PublicationReceipt{Outcome: runtimehost.PublicationUnknown}
	switch v.Outcome {
	case b.Committed:
		out.Outcome = runtimehost.PublicationCommitted
		out.Commit = func(runtimehost.PublishedRequestPlane) func() { return r.state.installBackendProjection(v.Snapshot) }
	case b.RolledBack:
		out.Outcome = runtimehost.PublicationRolledBack
	}
	return out
}

func (r *BackendRuntime) poll(ctx context.Context) error {
	if _, pending := r.manager.PendingPublication(); pending {
		if err := r.manager.ResolvePublication(ctx); err != nil {
			return err
		}
	}
	return r.operation(ctx, func(ctx context.Context) error {
		// Acceptance may have acquired SQL serialization after poll's initial
		// pending check. Its committed fence is not installed until local swap.
		if _, pending := r.manager.PendingPublication(); pending {
			return nil
		}
		r.state.mu.RLock()
		fence := r.state.Fence
		r.state.mu.RUnlock()
		v, err := r.store.Snapshot(ctx, fence)
		if err == nil {
			r.state.applyBackendProjection(v)
		}
		return err
	})
}

func (r *BackendRuntime) start(manager *runtimehost.Manager) {
	r.manager = manager
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel, r.done = cancel, make(chan struct{})
	go func() {
		defer close(r.done)
		if err := safety.Call(safety.BoundaryWorker, "backend_override_worker", func() error {
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return nil
				case <-ticker.C:
					work, cancel := context.WithTimeout(ctx, backendOperationTimeout)
					err := r.poll(work)
					cancel()
					r.observe(err)
					if r.fenced.Load() {
						return nil
					}
				}
			}
		}); err != nil {
			r.fenced.Store(true)
			manager.BeginShutdown()
			if r.log != nil {
				r.log.Error("backend overrides worker stopped after isolated failure")
			}
		}
	}()
}

func (r *BackendRuntime) observe(err error) {
	if r.log != nil && (err != nil) != r.degraded {
		if err != nil {
			r.log.Warn("backend overrides degraded; retaining last-known state")
		} else {
			r.log.Info("backend overrides recovered")
		}
	}
	r.degraded = err != nil
}

func (r *BackendRuntime) Close() error {
	return r.stop(context.Background())
}

func (r *BackendRuntime) stop(ctx context.Context) error {
	if r == nil {
		return nil
	}
	r.stopped.Store(true)
	if r.cancel != nil {
		r.cancel()
		select {
		case <-r.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := r.gate.Acquire(ctx, 1); err != nil {
		return err
	}
	r.gate.Release(1)
	return nil
}
