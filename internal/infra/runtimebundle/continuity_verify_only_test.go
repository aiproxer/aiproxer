package runtimebundle

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/continuity/bunstore"
	"github.com/aiproxer/aiproxer/internal/infra/db"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/uptrace/bun"
)

func TestOpenContinuityStore_VerifyOnlyNeverEmitsRuntimeDDL(t *testing.T) {
	for _, prepared := range []bool{true, false} {
		name := "missing-schema"
		if prepared {
			name = "prepared-schema"
		}
		t.Run(name, func(t *testing.T) {
			handle := openMemoryBun(t)
			t.Cleanup(func() { _ = handle.Close() })
			if prepared {
				if _, err := bunstore.NewWithContext(t.Context(), handle); err != nil {
					t.Fatal(err)
				}
			}
			guard := testkit.NewRuntimeSQLGuard()
			handle.AddQueryHook(guard)
			registry := db.NewPoolRegistry(func(context.Context, string, db.PoolSettings) (*bun.DB, error) {
				return handle, nil
			})
			t.Cleanup(func() { _ = registry.Close(context.Background()) })
			cfg := &config.Config{
				Continuity: config.ContinuityConfig{Store: "postgres", PostgresDSN: "postgres://runtime/continuity"},
				Database: config.DatabaseConfig{
					ConnectionMode: config.DatabaseConnectionModeTransactionPool,
					SchemaMode:     config.DatabaseSchemaModeVerifyOnly,
					MaxOpenConns:   1,
				},
			}
			store, closeFn, err := openContinuityStore(t.Context(), cfg, registry, nil)
			guard.AssertNoViolations(t)
			if !prepared {
				if err == nil || store != nil || closeFn != nil {
					t.Fatalf("missing schema must fail startup without repair: store=%v close=%v err=%v", store, closeFn != nil, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			leg, err := store.CreateALeg(t.Context(), "verify-only-startup")
			if err != nil {
				t.Fatal(err)
			}
			resolved, err := store.ResolveALeg(t.Context(), "verify-only-startup")
			if err != nil || resolved.ALegID != leg.ALegID {
				t.Fatalf("prepared continuity store is unusable: resolved=%+v err=%v", resolved, err)
			}
			if err := closeFn(); err != nil {
				t.Fatal(err)
			}
			if err := handle.PingContext(t.Context()); err != nil {
				t.Fatalf("borrowed pool closed by store cleanup: %v", err)
			}
			guard.AssertNoViolations(t)
		})
	}
}

func TestOpenContinuityStore_DirectVerifyOnlyPreparesSchema(t *testing.T) {
	for _, mode := range []config.DatabaseConnectionMode{config.DatabaseConnectionModeDirect, ""} {
		t.Run("connection-mode="+string(mode), func(t *testing.T) {
			handle := openMemoryBun(t)
			t.Cleanup(func() { _ = handle.Close() })
			registry := db.NewPoolRegistry(func(context.Context, string, db.PoolSettings) (*bun.DB, error) {
				return handle, nil
			})
			t.Cleanup(func() { _ = registry.Close(context.Background()) })
			cfg := &config.Config{
				Continuity: config.ContinuityConfig{Store: "postgres", PostgresDSN: "postgres://runtime/continuity"},
				Database: config.DatabaseConfig{
					ConnectionMode: mode,
					SchemaMode:     config.DatabaseSchemaModeVerifyOnly,
					MaxOpenConns:   1,
				},
			}
			store, closeFn, err := openContinuityStore(t.Context(), cfg, registry, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.CreateALeg(t.Context(), "direct-startup"); err != nil {
				t.Fatal(err)
			}
			if err := closeFn(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
