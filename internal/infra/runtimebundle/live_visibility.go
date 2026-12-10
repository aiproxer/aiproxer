package runtimebundle

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/infra/liveinventory"
)

type visibilityCache struct {
	loaded    time.Time
	sources   []leglifecycle.VisibilitySource
	remaining []time.Duration
}

type visibilityReplica struct {
	store        liveinventory.Repository
	coordinator  *leglifecycle.Coordinator
	scope, owner string
	log          *slog.Logger
	mu           sync.Mutex
	closed       bool
	cancel       context.CancelFunc
	worker       sync.WaitGroup
	closeOnce    sync.Once
	cache        atomic.Pointer[visibilityCache]
	degraded     atomic.Bool
	revision     int64 // worker only; cleanup follows join
}

func configureLiveVisibility(ctx context.Context, ps *ProcessServices, register func(func() error)) error {
	if err := ps.cfg.ValidateLiveVisibility(); err != nil {
		return err
	}
	scope := ps.cfg.LiveVisibilityScope()
	if scope == "" {
		return nil
	}
	database := borrowContinuityDB(ps.Continuity)
	if database == nil {
		return fmt.Errorf("live visibility store unavailable")
	}
	if ps.cfg.Database.EffectiveConnectionMode() == config.DatabaseConnectionModeDirect && ps.cfg.Database.EffectiveSchemaMode() == config.DatabaseSchemaModeAutoMigrate {
		if err := migratePostgresAdmin(ctx, ps.cfg.Continuity.PostgresDSN, liveinventory.Migrate); err != nil {
			return fmt.Errorf("live visibility schema unavailable")
		}
	}
	store, err := liveinventory.OpenStore(ctx, database)
	if err != nil {
		return fmt.Errorf("live visibility schema unavailable")
	}
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return fmt.Errorf("live visibility incarnation unavailable")
	}
	r := &visibilityReplica{store: store, coordinator: ps.ALegLifecycle, scope: scope, owner: hex.EncodeToString(token[:]), log: ps.Logger}
	r.degraded.Store(true)
	ps.visibility = r
	register(r.Close)
	return nil
}

func (r *visibilityReplica) start() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.cancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	r.worker.Go(func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				r.degraded.Store(true)
				safety.LogPanic(ctx, r.log, "live visibility stopped", safety.Capture(safety.BoundaryWorker, "live-visibility", recovered))
			}
		}()
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			if ctx.Err() != nil {
				return
			}
			r.refresh(ctx)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
}

func (r *visibilityReplica) Close() error {
	r.closeOnce.Do(func() {
		r.mu.Lock()
		r.closed = true
		cancel := r.cancel
		if cancel != nil {
			cancel()
		}
		r.mu.Unlock()
		r.worker.Wait()
		if r.revision > 0 {
			ctx, cancel := context.WithTimeout(context.Background(), liveinventory.WorkBudget)
			if err := r.store.Expire(ctx, r.scope, r.owner); err != nil {
				r.log.Warn("live visibility cleanup degraded", "category", "store-unavailable")
			}
			cancel()
		}
		r.cache.Store(nil)
	})
	return nil
}

func (r *visibilityReplica) refresh(parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, liveinventory.WorkBudget)
	defer cancel()
	captureStart := time.Now()
	view, err := r.coordinator.Visibility(ctx)
	if err == nil && r.revision < math.MaxInt64 {
		var payload []byte
		payload, err = encodeVisibility(ctx, view.Sources[0], r.owner, captureStart)
		if err == nil {
			r.revision++
			_, err = r.store.Publish(ctx, r.scope, r.owner, r.revision, payload)
		}
	}
	publishFailed := err != nil || r.revision == math.MaxInt64
	readStart := time.Now()
	snapshot, readErr := r.store.Snapshot(ctx, r.scope)
	if readErr == nil && len(snapshot.Sources) <= liveinventory.MaxSlots {
		next := &visibilityCache{loaded: readStart}
		for _, s := range snapshot.Sources {
			if !validVisibilitySource(s) {
				readErr = liveinventory.ErrInvalid
				break
			}
			if ctx.Err() != nil {
				readErr = ctx.Err()
				break
			}
			row := leglifecycle.VisibilitySource{ID: s.Incarnation, Revision: uint64(s.Revision), Age: s.Age, Status: s.Status, ActivityUnknown: true}
			if s.Status == "fresh" || s.Status == "stale" {
				row, err = decodeVisibility(ctx, s, readStart)
				if err != nil {
					row = leglifecycle.VisibilitySource{ID: s.Incarnation, Revision: uint64(s.Revision), Age: s.Age, Status: "invalid", ActivityUnknown: true}
				}
			}
			next.sources = append(next.sources, row)
			next.remaining = append(next.remaining, s.Remaining)
		}
		if readErr == nil {
			r.cache.Store(next)
		}
	} else if readErr == nil {
		readErr = liveinventory.ErrInvalid
	}
	degraded := publishFailed || readErr != nil
	if degraded != r.degraded.Swap(degraded) {
		if degraded {
			r.log.Warn("live visibility degraded", "category", "store-unavailable-or-capacity")
		} else {
			r.log.Info("live visibility recovered")
		}
	}
}

func (r *visibilityReplica) view(ctx context.Context) (leglifecycle.VisibilityView, error) {
	if err := ctx.Err(); err != nil {
		return leglifecycle.VisibilityView{}, err
	}
	now := time.Now()
	view := leglifecycle.VisibilityView{Scope: "cluster", Coverage: "observed-instances", Status: "unavailable", AsOf: now.UTC()}
	cache := r.cache.Load()
	if cache == nil {
		return view, nil
	}
	elapsed := max(time.Duration(0), now.Sub(cache.loaded))
	partial := r.degraded.Load()
	usable := false
	for i, s := range cache.sources {
		if err := ctx.Err(); err != nil {
			return leglifecycle.VisibilityView{}, err
		}
		s.Age += elapsed
		if s.Age >= liveinventory.MetadataFor {
			continue
		}
		if s.Age >= liveinventory.LeaseFor || elapsed >= cache.remaining[i] {
			s.Status = "expired"
			s.Observations = nil
		} else if s.Status == "fresh" && s.Age > liveinventory.FreshFor {
			s.Status = "stale"
		}
		if s.Status == "fresh" || s.Status == "stale" {
			usable = true
			// A per-read value slice drops expired history without mutating the shared generation.
			// Each nested B-leg slice is cloned too: the values share the cache generation
			// otherwise and a reader mutating a returned B-leg would corrupt later reads.
			detached := slices.Clone(s.Observations)
			for i := range detached {
				detached[i].Call.BLegs = slices.Clone(detached[i].Call.BLegs)
			}
			s.Observations = slices.DeleteFunc(detached, func(v leglifecycle.ObservationValue) bool { return !v.EndedAt.IsZero() && !now.Before(v.ExpiresAt) })
		}
		partial = partial || s.Status != "fresh" || s.Truncated || s.ActivityUnknown
		s.ActivityUnknown = s.ActivityUnknown || s.Status != "fresh"
		view.Sources = append(view.Sources, s)
	}
	if usable {
		view.Status = "ok"
		if partial {
			view.Status = "partial"
		}
	}
	return view, nil
}
