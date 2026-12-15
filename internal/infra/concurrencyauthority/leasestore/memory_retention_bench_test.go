package leasestore_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/concurrencyauthority/app"
	"github.com/aiproxer/aiproxer/internal/infra/concurrencyauthority/leasestore"
)

func benchmarkAcquireRelease(b *testing.B, unique bool) {
	b.Helper()
	ctx := context.Background()
	now := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)
	store := leasestore.NewMemory(leasestore.MemoryConfig{StoreID: "bench-retention"})
	if unique {
		// Pre-fill retained tombstones to the cap (mirrors the store's
		// unexported maxRetainedTerminalLeases) so every timed iteration
		// exercises FIFO eviction instead of cold map growth.
		const warmupRetained = 1024
		for i := 0; i < warmupRetained; i++ {
			id := fmt.Sprintf("bench-warm-%d", i)
			if _, err := store.Acquire(ctx, acquireCmd(id, "req-"+id, now, time.Minute)); err != nil {
				b.Fatalf("warmup acquire: %v", err)
			}
			if _, err := store.Release(ctx, app.ReleaseCommand{LeaseID: id, Now: now}); err != nil {
				b.Fatalf("warmup release: %v", err)
			}
		}
	}
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		id := "bench-cycle"
		if unique {
			id = fmt.Sprintf("bench-%d", i)
		}
		res, err := store.Acquire(ctx, acquireCmd(id, "req-"+id, now, time.Minute))
		if err != nil {
			b.Fatalf("acquire: %v", err)
		}
		if res.CapacityExceeded {
			b.Fatalf("acquire %s unexpectedly denied", id)
		}
		rel, err := store.Release(ctx, app.ReleaseCommand{LeaseID: id, Now: now})
		if err != nil {
			b.Fatalf("release: %v", err)
		}
		if !rel.Applied {
			b.Fatalf("release %s not applied", id)
		}
	}
}

// BenchmarkMemoryAcquireReleaseUniqueIDs churns fresh lease IDs so terminal
// retention reaches its cap and FIFO eviction runs on the hot path.
func BenchmarkMemoryAcquireReleaseUniqueIDs(b *testing.B) {
	benchmarkAcquireRelease(b, true)
}

// BenchmarkMemoryAcquireReleaseSameID cycles one stable lease ID through
// release/re-acquire, exercising terminal FIFO unlink/relink per cycle.
func BenchmarkMemoryAcquireReleaseSameID(b *testing.B) {
	benchmarkAcquireRelease(b, false)
}
