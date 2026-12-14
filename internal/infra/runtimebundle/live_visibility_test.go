package runtimebundle

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/accessmode"
	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/continuity/bunstore"
	"github.com/aiproxer/aiproxer/internal/infra/db"
	"github.com/aiproxer/aiproxer/internal/infra/osenv"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	reload "github.com/aiproxer/aiproxer/pkg/aipsdk/configreload"
	"github.com/uptrace/bun"
	"gopkg.in/yaml.v3"
)

func atomicReplaceFile(t testing.TB, path, body string) {
	t.Helper()
	if err := os.WriteFile(path+".next", []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".next", path); err != nil {
		t.Fatal(err)
	}
}

func TestOpenContinuityStore_TransactionPoolVerifyOnlyRejectsIncompleteLedgerWithoutDDL(t *testing.T) {
	t.Parallel()
	database := openMemoryBun(t)
	if err := bunstore.RunSchemaMigrate(t.Context(), database); err != nil {
		t.Fatal(err)
	}
	guard := testkit.NewRuntimeSQLGuard()
	database.AddQueryHook(guard)
	registry := db.NewPoolRegistry(func(context.Context, string, db.PoolSettings) (*bun.DB, error) { return database, nil })
	defer func() {
		if err := registry.Close(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	cfg := &config.Config{Continuity: config.ContinuityConfig{Store: "postgres", PostgresDSN: "postgres://runtime.test/unused"}, Database: config.DatabaseConfig{ConnectionMode: config.DatabaseConnectionModeTransactionPool, SchemaMode: config.DatabaseSchemaModeVerifyOnly, MaxOpenConns: 1, MaxIdleConns: 1}}
	store, closeFn, err := openContinuityStore(t.Context(), cfg, registry, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = closeFn(); err != nil {
		t.Fatal(err)
	}
	if store == nil {
		t.Fatal("prepared continuity not usable")
	}
	guard.AssertNoViolations(t)
	if _, err = database.ExecContext(t.Context(), "DELETE FROM bun_continuity_migrations WHERE name=?", bunstore.BaselineMigrationName); err != nil {
		t.Fatal(err)
	}
	if _, _, err = openContinuityStore(t.Context(), cfg, registry, nil); err == nil {
		t.Fatal("verify-only silently repaired incomplete migration metadata")
	}
	guard.AssertNoViolations(t)
}

func TestBuildHostLiveVisibilityLocalConfiguration(t *testing.T) {
	t.Parallel()
	for _, subtree := range []string{"live_visibility: null\n", "live_visibility: {}\n", "live_visibility: {cluster_scope: ''}\n"} {
		t.Run(subtree, func(t *testing.T) {
			path := gateConfigPath(t, "127.0.0.1:0", accessmode.ModeSingleUser)
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			_, err = f.WriteString("\n" + subtree)
			if err != nil {
				t.Fatal(err)
			}
			if err = f.Close(); err != nil {
				t.Fatal(err)
			}
			host, err := BuildHost(t.Context(), BuildHostInput{ConfigPath: path, Mandatory: aipsdk.StandardDistributionRequirements(), LogWriter: io.Discard, HandlerComposer: stubHandlerComposer})
			if err != nil {
				t.Fatalf("explicit local-only configuration rejected: %v", err)
			}
			defer cleanupHost(t, host)
			view, err := host.CallVisibility(context.Background(), false)
			if err != nil || view.Scope != "local" {
				t.Fatalf("local: %+v %v", view, err)
			}
		})
	}
}

func TestBuildHostLiveVisibilityActivationRollbackAndReload(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"compile", "bind", "none"} {
		t.Run(failure, func(t *testing.T) {
			path := gateConfigPath(t, "127.0.0.1:0", accessmode.ModeSingleUser)
			store := new(visibilityTestRepository)
			ops := defaultHostBuildOps()
			base := ops.process
			var process *ProcessServices
			ops.process = func(ctx context.Context, in processBuildInput) (*ProcessServices, error) {
				p, err := base(ctx, in)
				if err != nil {
					return p, err
				}
				process = p
				p.visibility = visibilityTestReplica(store)
				p.visibility.coordinator = p.ALegLifecycle
				p.closers = append(p.closers, p.visibility.Close)
				return p, nil
			}
			if failure == "compile" {
				ops.compile = func(context.Context, *ProcessServices, *config.Config, HandlerComposer) (GenerationRuntime, error) {
					return nil, errors.New("injected compile failure")
				}
			}
			if failure == "bind" {
				ops.afterBind = func() error { return errors.New("injected post-bind failure") }
			}
			host, err := buildHost(t.Context(), hostBuildInput{ConfigPath: path, Mandatory: aipsdk.StandardDistributionRequirements(), LogWriter: io.Discard, HandlerComposer: stubHandlerComposer}, ops, osenv.Process{})
			if failure != "none" {
				if err == nil || host != nil {
					t.Fatalf("rollback: host=%p error=%v", host, err)
				}
				process.visibility.start()
				if store.publishes != 0 || store.expires != 0 || process.visibility.cancel != nil {
					t.Fatal("failed build announced a source or activated late")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer cleanupHost(t, host)
			if !host.ClusterVisibilityConfigured() {
				t.Fatal("successful host not connected to replica")
			}
			original := process.visibility
			cfg := *host.Config()
			cfg.Routing.MaxAttempts++
			body, err := yaml.Marshal(&cfg)
			if err != nil {
				t.Fatal(err)
			}
			atomicReplaceFile(t, path, string(body))
			result := host.Reload(t.Context(), reload.Trigger{Kind: reload.TriggerAPI})
			if result.Category != reload.ResultPublished {
				t.Fatalf("accepted reload: %v", result)
			}
			cfg.LiveVisibility = &config.LiveVisibilityConfig{ClusterScope: "retarget"}
			// The candidate requires PG as well; rejection must still preserve the process owner.
			body, err = yaml.Marshal(&cfg)
			if err != nil {
				t.Fatal(err)
			}
			atomicReplaceFile(t, path, string(body))
			result = host.Reload(t.Context(), reload.Trigger{Kind: reload.TriggerAPI})
			if result.Category == reload.ResultPublished || process.visibility != original {
				t.Fatalf("candidate replaced process replica: %v", result)
			}
			if original.cancel == nil {
				t.Fatal("successful final bind did not activate publisher")
			}
		})
	}
}

func TestBuildHostLiveVisibilityConfiguredRequiresPostgres(t *testing.T) {
	t.Parallel()
	path := gateConfigPath(t, "127.0.0.1:0", accessmode.ModeSingleUser)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString("\nlive_visibility: {cluster_scope: production}\n")
	if err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	host, err := BuildHost(t.Context(), BuildHostInput{ConfigPath: path, Mandatory: aipsdk.StandardDistributionRequirements(), LogWriter: io.Discard, HandlerComposer: stubHandlerComposer})
	if host != nil {
		cleanupHost(t, host)
	}
	if err == nil || !strings.Contains(err.Error(), "requires postgres continuity") {
		t.Fatalf("configured cluster must fail safely for missing PG, not fall back or reject unknown config: %v", err)
	}
}
