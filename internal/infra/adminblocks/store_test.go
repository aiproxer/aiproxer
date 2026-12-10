package adminblocks

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/bunmigrate"
	"github.com/aiproxer/aiproxer/internal/infra/db"
	"github.com/aiproxer/aiproxer/internal/testkit/sqlitefixture"
	principalscope "github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/migrate"
	_ "modernc.org/sqlite"
)

var testNow = time.Date(2026, 12, 3, 12, 0, 0, 123456789, time.UTC)

type queryFailure struct {
	contains string
	enabled  atomic.Bool
}

func (f *queryFailure) BeforeQuery(ctx context.Context, event *bun.QueryEvent) context.Context {
	if f.enabled.Load() && strings.Contains(event.Query, f.contains) {
		failed, cancel := context.WithCancel(ctx)
		cancel()
		return failed
	}
	return ctx
}
func (*queryFailure) AfterQuery(context.Context, *bun.QueryEvent) {}

func sqliteDB(t *testing.T, path string) *bun.DB {
	t.Helper()
	dsn, err := sqlitefixture.FileDSN(path)
	require.NoError(t, err)
	raw, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	raw.SetMaxOpenConns(1)
	database, err := db.NewBunDB(raw, db.DialectSQLite)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	return database
}

func TestDBParity_SQLite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "blocks.db")
	a, b := sqliteDB(t, path), sqliteDB(t, path)
	require.NoError(t, Migrate(t.Context(), a))
	runContract(t, a, b, "contract")
}

func runContract(t *testing.T, a, b *bun.DB, scope string) {
	t.Helper()
	ctx := t.Context()
	first, err := OpenStore(ctx, a)
	require.NoError(t, err)
	second, err := OpenStore(ctx, b)
	require.NoError(t, err)
	t.Run("SnapshotsExpiryIsolation", func(t *testing.T) {
		scope := scope + "-snapshot"
		empty, err := first.Snapshot(ctx, scope, Identity, testNow)
		require.NoError(t, err)
		require.Equal(t, Snapshot{Kind: Identity}, empty)
		absentFirst, err := first.Delete(ctx, scope+"-empty", Identity, "principal/missing", testNow)
		require.NoError(t, err)
		require.False(t, absentFirst.Found)
		require.Equal(t, Snapshot{Kind: Identity, Revision: 1}, absentFirst.Snapshot)
		rule := Rule{Kind: Identity, Key: "principal/alice", Reason: "provided", ExpiresAt: testNow.Add(time.Minute)}
		put, err := first.Put(ctx, scope, rule, testNow)
		require.NoError(t, err)
		require.Equal(t, int64(1), put.Revision)
		require.Equal(t, []Rule{rule}, put.Rules)
		repeat, err := second.Put(ctx, scope, rule, testNow.Add(time.Second))
		require.NoError(t, err)
		require.Equal(t, int64(2), repeat.Revision)
		require.Equal(t, []Rule{rule}, repeat.Rules)
		credential := Rule{Kind: Identity, Key: "credential/alice"}
		_, err = first.Put(ctx, scope, credential, testNow)
		require.NoError(t, err)
		absent, err := second.Delete(ctx, scope, Identity, "principal/missing", testNow)
		require.NoError(t, err)
		require.False(t, absent.Found)
		require.Equal(t, int64(4), absent.Snapshot.Revision)
		require.Equal(t, []Rule{credential, rule}, absent.Snapshot.Rules)
		for _, kind := range []Kind{Address, Session} {
			snap, err := second.Snapshot(ctx, scope, kind, testNow)
			require.NoError(t, err)
			require.Empty(t, snap.Rules)
			require.Zero(t, snap.Revision)
		}
		other, err := second.Snapshot(ctx, scope+"-other", Identity, testNow)
		require.NoError(t, err)
		require.Empty(t, other.Rules)
		expired, err := first.Snapshot(ctx, scope, Identity, rule.ExpiresAt)
		require.NoError(t, err)
		require.Equal(t, []Rule{credential}, expired.Rules)
		require.Equal(t, int64(4), expired.Revision)
		gone, err := second.Delete(ctx, scope, Identity, rule.Key, rule.ExpiresAt)
		require.NoError(t, err)
		require.False(t, gone.Found)
		require.False(t, gone.ReasonSupplied)
		require.Equal(t, int64(5), gone.Snapshot.Revision)
		removed, err := first.Delete(ctx, scope, Identity, credential.Key, rule.ExpiresAt)
		require.NoError(t, err)
		require.True(t, removed.Found)
		require.Empty(t, removed.Snapshot.Rules)
		require.Equal(t, int64(6), removed.Snapshot.Revision)
		revisions, err := second.Revisions(ctx, scope)
		require.NoError(t, err)
		require.Equal(t, map[Kind]int64{Identity: 6, Address: 0, Session: 0}, revisions)
	})
	t.Run("IdentityNamespaces", func(t *testing.T) {
		scope := scope + "-identity"
		var want []Rule
		for _, key := range []string{"credential/shared", "department/shared", "principal/shared", "tenant/shared"} {
			rule := Rule{Kind: Identity, Key: key, ExpiresAt: testNow.Add(time.Minute)}
			want = append(want, rule)
			got, err := first.Put(ctx, scope, rule, testNow)
			require.NoError(t, err)
			require.Equal(t, want, got.Rules)
		}
		got, err := second.Snapshot(ctx, scope, Identity, testNow.Add(time.Second))
		require.NoError(t, err)
		require.Equal(t, want, got.Rules)
		removed, err := second.Delete(ctx, scope, Identity, "tenant/shared", testNow)
		require.NoError(t, err)
		require.True(t, removed.Found)
		require.Equal(t, want[:3], removed.Snapshot.Rules)
		expired, err := first.Snapshot(ctx, scope, Identity, testNow.Add(time.Minute))
		require.NoError(t, err)
		require.Empty(t, expired.Rules)
	})
	t.Run("QualifiedOwnershipSurvivesReopenExpiryAndExactDelete", func(t *testing.T) {
		namespace := scope + "-qualified"
		a := principalscope.Qualifier{Tenant: principalscope.Known("tenant-a")}
		tenantB := principalscope.Qualifier{Tenant: principalscope.Known("tenant-b")}
		owners := []principalscope.Qualifier{
			{},
			a, tenantB,
			{Tenant: a.Tenant, Department: principalscope.Known("shared")},
			{Tenant: tenantB.Tenant, Department: principalscope.Known("shared")},
		}
		for _, key := range []string{"principal/shared", "credential/shared", "tenant/tenant-b", "department/shared"} {
			for _, q := range owners {
				rule := Rule{Kind: Identity, Key: key, Qualifier: q, Reason: "owned", ExpiresAt: testNow.Add(time.Minute)}
				_, err := first.Put(ctx, namespace, rule, testNow)
				require.NoError(t, err)
			}
		}
		reopened, err := OpenStore(ctx, b)
		require.NoError(t, err)
		snap, err := reopened.Snapshot(ctx, namespace, Identity, testNow.Add(time.Second))
		require.NoError(t, err)
		require.Len(t, snap.Rules, 20, "same-target owners must not overwrite one another")
		require.Equal(t, int64(20), snap.Revision)
		seen := make(map[Rule]bool)
		for _, rule := range snap.Rules {
			seen[rule] = true
			require.Equal(t, testNow.Add(time.Minute), rule.ExpiresAt)
		}
		require.Len(t, seen, 20)
		for _, q := range owners {
			removed, err := reopened.DeleteQualified(ctx, namespace, Identity, "principal/shared", q, testNow)
			require.NoError(t, err)
			require.True(t, removed.Found)
			require.True(t, removed.ReasonSupplied)
			repeat, err := first.DeleteQualified(ctx, namespace, Identity, "principal/shared", q, testNow)
			require.NoError(t, err)
			require.False(t, repeat.Found)
		}
		snap, err = first.Snapshot(ctx, namespace, Identity, testNow.Add(time.Minute))
		require.NoError(t, err)
		require.Empty(t, snap.Rules)
		require.Equal(t, int64(30), snap.Revision)
	})
	for _, kind := range []Kind{Identity, Session} {
		t.Run("QualifiedCapacityExcludesOnlyTheCompleteKey-"+string(kind), func(t *testing.T) {
			namespace := scope + "-qualified-capacity-" + string(kind)
			rule := Rule{Kind: kind, Key: "principal/shared"}
			_, err := first.Put(ctx, namespace, rule, testNow)
			require.NoError(t, err)
			err = a.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				for i := 1; i < 4096; i++ {
					if _, err := tx.ExecContext(ctx, `INSERT INTO admin_block_rules(scope,kind,rule_key,owner_tenant,reason,expires_at) VALUES (?,?,?,?,'',0)`, namespace, kind, rule.Key, fmt.Sprintf("tenant-%d", i)); err != nil {
						return err
					}
				}
				return nil
			})
			require.NoError(t, err)
			for _, q := range []principalscope.Qualifier{
				{Tenant: principalscope.Known("tenant-4096")},
				{Tenant: principalscope.Known("tenant-4095"), Department: principalscope.Known("shared")},
			} {
				rule.Qualifier = q
				_, err = second.Put(ctx, namespace, rule, testNow)
				require.ErrorIs(t, err, ErrCapacity)
			}
			for _, q := range []principalscope.Qualifier{{}, {Tenant: principalscope.Known("tenant-4095")}} {
				rule.Qualifier = q
				snap, err := second.Put(ctx, namespace, rule, testNow)
				require.NoError(t, err)
				require.Len(t, snap.Rules, 4096)
			}
			removed, err := first.DeleteQualified(ctx, namespace, kind, rule.Key, rule.Qualifier, testNow)
			require.NoError(t, err)
			require.Len(t, removed.Snapshot.Rules, 4095)
			rule.Qualifier = principalscope.Qualifier{Tenant: principalscope.Known("tenant-4096")}
			snap, err := second.Put(ctx, namespace, rule, testNow)
			require.NoError(t, err)
			require.Len(t, snap.Rules, 4096)
			require.Equal(t, int64(5), snap.Revision)
		})
	}
	t.Run("QualifiedSessions", func(t *testing.T) {
		namespace := scope + "-qualified-session"
		owners := []principalscope.Qualifier{{}, {Tenant: principalscope.Known("tenant-a")}, {Tenant: principalscope.Known("tenant-b")}, {Tenant: principalscope.Known("tenant-a"), Department: principalscope.Known("dept")}}
		for _, q := range owners {
			_, err := first.Put(ctx, namespace, Rule{Kind: Session, Key: "shared/raw-session", Qualifier: q, ExpiresAt: testNow.Add(time.Minute)}, testNow)
			require.NoError(t, err, "qualified session keys must be supported independently")
			_, err = second.Put(ctx, namespace, Rule{Kind: Session, Key: "shared/raw-session", Qualifier: q, ExpiresAt: testNow.Add(time.Minute)}, testNow.Add(time.Second))
			require.NoError(t, err)
		}
		reopened, err := OpenStore(ctx, b)
		require.NoError(t, err)
		snap, err := reopened.Snapshot(ctx, namespace, Session, testNow.Add(time.Second))
		require.NoError(t, err)
		require.Len(t, snap.Rules, len(owners))
		for _, q := range owners {
			require.Contains(t, snap.Rules, Rule{Kind: Session, Key: "shared/raw-session", Qualifier: q, ExpiresAt: testNow.Add(time.Minute)})
		}
		removed, err := reopened.DeleteQualified(ctx, namespace, Session, "shared/raw-session", owners[1], testNow)
		require.NoError(t, err)
		require.True(t, removed.Found)
		require.Len(t, removed.Snapshot.Rules, 3)
		removed, err = first.Delete(ctx, namespace, Session, "shared/raw-session", testNow)
		require.NoError(t, err)
		require.True(t, removed.Found)
		require.Len(t, removed.Snapshot.Rules, 2)
		expired, err := reopened.Snapshot(ctx, namespace, Session, testNow.Add(time.Minute))
		require.NoError(t, err)
		require.Empty(t, expired.Rules)
		require.Equal(t, int64(10), expired.Revision)
	})
	t.Run("DeleteReasonPresence", func(t *testing.T) {
		for _, reason := range []string{"provided", ""} {
			rule := Rule{Kind: Address, Key: "192.0.2.0/24", Reason: reason, ExpiresAt: testNow.Add(time.Minute)}
			_, err := first.Put(ctx, scope, rule, testNow)
			require.NoError(t, err)
			deleted, err := second.Delete(ctx, scope, Address, rule.Key, testNow)
			require.NoError(t, err)
			require.True(t, deleted.Found)
			require.Equal(t, reason != "", deleted.ReasonSupplied)
			absent, err := first.Delete(ctx, scope, Address, rule.Key, testNow)
			require.NoError(t, err)
			require.False(t, absent.Found)
			require.False(t, absent.ReasonSupplied)
		}
	})
	t.Run("ConcurrentCommitSnapshots", func(t *testing.T) {
		for _, sameKey := range []bool{false, true} {
			scope := fmt.Sprintf("%s-concurrent-%t", scope, sameKey)
			type result struct {
				snap   Snapshot
				err    error
				put    bool
				reason string
			}
			out := make(chan result, 16)
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i := range 16 {
				wg.Go(func() {
					<-start
					store := first
					if i%2 == 1 {
						store = second
					}
					key := fmt.Sprintf("lineage-%02d", i)
					if sameKey {
						key = "lineage-shared"
					}
					if sameKey && i%2 == 1 {
						r, err := store.Delete(ctx, scope, Session, key, testNow)
						out <- result{snap: r.Snapshot, err: err}
					} else {
						r, err := store.Put(ctx, scope, Rule{Kind: Session, Key: key, Reason: fmt.Sprint(i)}, testNow)
						out <- result{snap: r, err: err, put: true, reason: fmt.Sprint(i)}
					}
				})
			}
			close(start)
			wg.Wait()
			close(out)
			var snapshots []Snapshot
			for r := range out {
				require.NoError(t, r.err)
				if sameKey {
					if r.put {
						require.Equal(t, []Rule{{Kind: Session, Key: "lineage-shared", Reason: r.reason}}, r.snap.Rules)
					} else {
						require.Empty(t, r.snap.Rules)
					}
				}
				snapshots = append(snapshots, r.snap)
			}
			sort.Slice(snapshots, func(i, j int) bool { return snapshots[i].Revision < snapshots[j].Revision })
			for i, snap := range snapshots {
				require.Equal(t, int64(i+1), snap.Revision)
				if !sameKey {
					require.Len(t, snap.Rules, i+1)
				} else {
					require.LessOrEqual(t, len(snap.Rules), 1)
				}
			}
			final, err := second.Snapshot(ctx, scope, Session, testNow)
			require.NoError(t, err)
			require.Equal(t, snapshots[15], final)
		}
	})
	t.Run("CapacityAndRollback", func(t *testing.T) {
		for _, kind := range []Kind{Identity, Address, Session} {
			scope := fmt.Sprintf("%s-capacity-%s", scope, kind)
			key := func(i int) string {
				switch kind {
				case Identity:
					return fmt.Sprintf("%s/u%d", []string{"principal", "credential", "tenant", "department"}[i%4], i)
				case Address:
					return fmt.Sprintf("10.%d.%d.0/24", i/256, i%256)
				default:
					return fmt.Sprintf("lineage-%d", i)
				}
			}
			_, err := first.Put(ctx, scope, Rule{Kind: kind, Key: key(0)}, testNow)
			require.NoError(t, err)
			err = a.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				for i := 1; i < 4096; i++ {
					if _, err := tx.ExecContext(ctx, `INSERT INTO admin_block_rules(scope,kind,rule_key,reason,expires_at) VALUES (?,?,?,'',0)`, scope, kind, key(i)); err != nil {
						return err
					}
				}
				return nil
			})
			require.NoError(t, err)
			_, err = second.Put(ctx, scope, Rule{Kind: kind, Key: key(4096)}, testNow)
			require.ErrorIs(t, err, ErrCapacity)
			snap, err := first.Snapshot(ctx, scope, kind, testNow)
			require.NoError(t, err)
			require.Len(t, snap.Rules, 4096)
			require.Equal(t, int64(1), snap.Revision)
			_, err = second.Put(ctx, scope, Rule{Kind: kind, Key: key(0), ExpiresAt: testNow.Add(time.Second)}, testNow)
			require.NoError(t, err)
			snap, err = first.Put(ctx, scope, Rule{Kind: kind, Key: key(4096)}, testNow.Add(time.Second))
			require.NoError(t, err)
			require.Len(t, snap.Rules, 4096)
			require.Equal(t, int64(3), snap.Revision)
		}
	})
}

func TestSQLite_InvalidNormalizedRulesNeverMutate(t *testing.T) {
	database := sqliteDB(t, filepath.Join(t.TempDir(), "invalid.db"))
	ctx := t.Context()
	require.NoError(t, Migrate(ctx, database))
	store, err := OpenStore(ctx, database)
	require.NoError(t, err)
	for _, rule := range []Rule{
		{Kind: Identity, Key: "alice"},
		{Kind: Identity, Key: "principal/alice/other"},
		{Kind: Identity, Key: "principal/shared", Qualifier: principalscope.Qualifier{Tenant: principalscope.Known("")}},
		{Kind: Identity, Key: "principal/shared", Qualifier: principalscope.Qualifier{Department: principalscope.Known("shared")}},
		{Kind: Identity, Key: "principal/shared", Qualifier: principalscope.Qualifier{Tenant: principalscope.Value{Value: "hidden"}}},
		{Kind: Address, Key: "192.0.2.0/24", Qualifier: principalscope.Qualifier{Tenant: principalscope.Known("tenant-a")}},
		{Kind: Session, Key: "shared", Qualifier: principalscope.Qualifier{Tenant: principalscope.Known("")}},
		{Kind: Address, Key: "192.0.2.1/24"},
		{Kind: Address, Key: "::ffff:192.0.2.1/128"},
		{Kind: Session, Key: " "},
		{Kind: Session, Key: "lineage", ExpiresAt: time.Unix(0, 0)},
		{Kind: Session, Key: "lineage", ExpiresAt: time.Date(2300, 1, 1, 0, 0, 0, 0, time.UTC)},
	} {
		_, err := store.Put(ctx, "invalid", rule, testNow)
		require.ErrorIs(t, err, ErrInvalid)
		if rule.ExpiresAt.IsZero() {
			_, err = store.DeleteQualified(ctx, "invalid", rule.Kind, rule.Key, rule.Qualifier, testNow)
			require.ErrorIs(t, err, ErrInvalid)
		}
	}
	revisions, err := store.Revisions(ctx, "invalid")
	require.NoError(t, err)
	require.Equal(t, map[Kind]int64{Identity: 0, Address: 0, Session: 0}, revisions)
}

func TestSQLite_ReopenKeepsAbsoluteExpiryAndBorrowedHandle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reopen.db")
	database := sqliteDB(t, path)
	ctx := t.Context()
	require.NoError(t, Migrate(ctx, database))
	store, err := OpenStore(ctx, database)
	require.NoError(t, err)
	rule := Rule{Kind: Address, Key: "192.0.2.0/24", ExpiresAt: testNow.Add(time.Minute)}
	want, err := store.Put(ctx, "reopen", rule, testNow)
	require.NoError(t, err)
	require.Equal(t, []Rule{rule}, want.Rules)
	require.Equal(t, int64(1), want.Revision)
	var identity Snapshot
	for _, key := range []string{"principal/shared", "credential/shared", "tenant/shared", "department/shared"} {
		identity, err = store.Put(ctx, "reopen", Rule{Kind: Identity, Key: key, ExpiresAt: rule.ExpiresAt}, testNow)
		require.NoError(t, err)
	}
	require.NoError(t, database.Close())
	reopened := sqliteDB(t, path)
	store, err = OpenStore(ctx, reopened)
	require.NoError(t, err)
	got, err := store.Snapshot(ctx, "reopen", Address, testNow.Add(time.Second))
	require.NoError(t, err)
	require.Equal(t, want, got)
	got, err = store.Snapshot(ctx, "reopen", Identity, testNow.Add(time.Second))
	require.NoError(t, err)
	require.Equal(t, identity, got)
	require.NoError(t, reopened.PingContext(ctx))
}

func TestSQLite_ReadinessAndMigrationRetry(t *testing.T) {
	database := sqliteDB(t, filepath.Join(t.TempDir(), "retry.db"))
	ctx := t.Context()
	_, err := OpenStore(ctx, database)
	require.Error(t, err)
	var count int
	require.NoError(t, database.NewRaw(`SELECT count(*) FROM sqlite_master WHERE name LIKE 'admin_block%' OR name = 'bun_admin_blocks_migrations'`).Scan(ctx, &count))
	require.Zero(t, count)
	fault := &queryFailure{contains: "CREATE TABLE IF NOT EXISTS admin_block_rules"}
	fault.enabled.Store(true)
	database.AddQueryHook(fault)
	require.Error(t, Migrate(ctx, database))
	require.NoError(t, database.NewRaw(`SELECT count(*) FROM bun_admin_blocks_migrations WHERE name = '20261203000000'`).Scan(ctx, &count))
	require.Zero(t, count)
	fault.enabled.Store(false)
	require.NoError(t, Migrate(ctx, database))
	require.NoError(t, Migrate(ctx, database))
	require.NoError(t, VerifySchema(ctx, database))
	// A history row alone cannot hide a missing relation or its missing serialization key.
	_, err = database.ExecContext(ctx, `DROP TABLE admin_block_revisions`)
	require.NoError(t, err)
	require.Error(t, VerifySchema(ctx, database))
	_, err = database.ExecContext(ctx, `CREATE TABLE admin_block_revisions(scope TEXT NOT NULL,kind TEXT NOT NULL,revision BIGINT NOT NULL)`)
	require.NoError(t, err)
	require.Error(t, VerifySchema(ctx, database))
	// Correct columns and primary key cannot hide an incompatible revision type.
	_, err = database.ExecContext(ctx, `DROP TABLE admin_block_revisions`)
	require.NoError(t, err)
	_, err = database.ExecContext(ctx, `CREATE TABLE admin_block_revisions(scope TEXT NOT NULL,kind TEXT NOT NULL,revision TEXT NOT NULL,PRIMARY KEY(scope,kind))`)
	require.NoError(t, err)
	require.ErrorContains(t, VerifySchema(ctx, database), "type mismatch")
}

func TestSQLite_QualifiedMigrationPreservesIssuedLegacyRowsRevisionAndExpiry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	database := sqliteDB(t, path)
	ctx := t.Context()
	legacy := migrate.NewMigrations()
	legacy.Add(migrate.Migration{Name: BaselineMigrationName, Up: func(ctx context.Context, _ *migrate.Migrator, _ *migrate.Migration) error {
		return baselineUp(ctx, database)
	}})
	require.NoError(t, bunmigrate.Migrate(ctx, database, "bun_admin_blocks_migrations", legacy))
	var want []Rule
	for _, rule := range []Rule{
		{Kind: Identity, Key: "principal/shared"},
		{Kind: Identity, Key: "credential/shared"},
		{Kind: Identity, Key: "tenant/shared"},
		{Kind: Identity, Key: "department/shared"},
		{Kind: Address, Key: "192.0.2.0/24"},
		{Kind: Session, Key: "tenant-a/printable:legacy-session"},
	} {
		rule.Reason, rule.ExpiresAt = "legacy", testNow.Add(time.Minute)
		_, err := database.ExecContext(ctx, `INSERT INTO admin_block_rules(scope,kind,rule_key,reason,expires_at) VALUES ('legacy',?,?,?,?)`, rule.Kind, rule.Key, rule.Reason, rule.ExpiresAt.UnixNano())
		require.NoError(t, err)
		want = append(want, rule)
	}
	for _, kind := range []Kind{Identity, Address, Session} {
		_, err := database.ExecContext(ctx, `INSERT INTO admin_block_revisions(scope,kind,revision) VALUES ('legacy',?,37)`, kind)
		require.NoError(t, err)
	}
	_, err := OpenStore(ctx, database)
	require.Error(t, err, "legacy schema is not delegation ready")
	fault := &queryFailure{contains: "INSERT INTO admin_block_rules_qualified"}
	database.AddQueryHook(fault)
	fault.enabled.Store(true)
	require.Error(t, Migrate(ctx, database))
	var count int
	require.NoError(t, database.NewRaw(`SELECT count(*) FROM admin_block_rules`).Scan(ctx, &count))
	require.Equal(t, 6, count, "failed upgrade must retain legacy rows")
	require.NoError(t, database.NewRaw(`SELECT count(*) FROM bun_admin_blocks_migrations WHERE name=?`, QualifiedMigrationName).Scan(ctx, &count))
	require.Zero(t, count)
	fault.enabled.Store(false)
	require.NoError(t, Migrate(ctx, database))
	require.NoError(t, Migrate(ctx, database))
	require.NoError(t, VerifySchema(ctx, database))
	require.NoError(t, database.Close())
	reopened := sqliteDB(t, path)
	store, err := OpenStore(ctx, reopened)
	require.NoError(t, err)
	var got []Rule
	for _, kind := range []Kind{Identity, Address, Session} {
		snap, err := store.Snapshot(ctx, "legacy", kind, testNow.Add(time.Second))
		require.NoError(t, err)
		require.Equal(t, int64(37), snap.Revision)
		got = append(got, snap.Rules...)
		expired, err := store.Snapshot(ctx, "legacy", kind, testNow.Add(time.Minute))
		require.NoError(t, err)
		require.Empty(t, expired.Rules)
		require.Equal(t, int64(37), expired.Revision)
	}
	require.ElementsMatch(t, want, got, "every issued legacy key remains global with the same absolute deadline")
	_, err = reopened.ExecContext(ctx, `INSERT INTO admin_block_rules(scope,kind,rule_key,reason,expires_at,owner_department) VALUES ('legacy','identity','principal/orphan','',0,'shared')`)
	require.Error(t, err, "department ownership requires a tenant")
	require.NoError(t, reopened.NewRaw(`SELECT count(*) FROM bun_admin_blocks_migrations WHERE name IN (?,?)`, BaselineMigrationName, QualifiedMigrationName).Scan(ctx, &count))
	require.Equal(t, 2, count, "registration must retain distinct migration names")
}

func TestSQLite_QualifiedReadinessRequiresHistoryColumnsAndCompleteNonNullKey(t *testing.T) {
	database := sqliteDB(t, filepath.Join(t.TempDir(), "readiness.db"))
	ctx := t.Context()
	require.NoError(t, Migrate(ctx, database))
	_, err := database.ExecContext(ctx, `DELETE FROM bun_admin_blocks_migrations WHERE name=?`, QualifiedMigrationName)
	require.NoError(t, err)
	require.Error(t, VerifySchema(ctx, database))
	// Retry after schema commit but before history acknowledgement must be safe.
	require.NoError(t, Migrate(ctx, database))
	require.NoError(t, VerifySchema(ctx, database))
	for _, definition := range []string{
		`scope TEXT NOT NULL,kind TEXT NOT NULL,rule_key TEXT NOT NULL,reason TEXT NOT NULL,expires_at BIGINT NOT NULL,PRIMARY KEY(scope,kind,rule_key)`,
		`scope TEXT NOT NULL,kind TEXT NOT NULL,rule_key TEXT NOT NULL,reason TEXT NOT NULL,expires_at BIGINT NOT NULL,owner_tenant TEXT NOT NULL DEFAULT '',owner_department TEXT NOT NULL DEFAULT '',PRIMARY KEY(scope,kind,rule_key)`,
		`scope TEXT NOT NULL,kind TEXT NOT NULL,rule_key TEXT NOT NULL,reason TEXT NOT NULL,expires_at BIGINT NOT NULL,owner_tenant TEXT,owner_department TEXT,PRIMARY KEY(scope,kind,rule_key,owner_tenant,owner_department)`,
	} {
		_, err = database.ExecContext(ctx, `DROP TABLE admin_block_rules`)
		require.NoError(t, err)
		_, err = database.ExecContext(ctx, `CREATE TABLE admin_block_rules (`+definition+`)`)
		require.NoError(t, err)
		_, err = OpenStore(ctx, database)
		require.Error(t, err, "malformed schema must remain unavailable without runtime DDL")
	}
}

func TestSQLite_FailedMutationRollsBackRevisionAndRules(t *testing.T) {
	database := sqliteDB(t, filepath.Join(t.TempDir(), "rollback.db"))
	ctx := t.Context()
	require.NoError(t, Migrate(ctx, database))
	store, err := OpenStore(ctx, database)
	require.NoError(t, err)
	want, err := store.Put(ctx, "rollback", Rule{Kind: Session, Key: "lineage"}, testNow)
	require.NoError(t, err)
	_, err = database.ExecContext(ctx, `CREATE TRIGGER reject_block BEFORE DELETE ON admin_block_rules BEGIN SELECT RAISE(ABORT, 'injected'); END`)
	require.NoError(t, err)
	result, err := store.Delete(ctx, "rollback", Session, "lineage", testNow)
	require.ErrorIs(t, err, ErrUnavailable)
	require.Zero(t, result)
	got, err := store.Snapshot(ctx, "rollback", Session, testNow)
	require.NoError(t, err)
	require.Equal(t, want, got)
	for _, kind := range []Kind{Identity, Session} {
		qualified := Rule{Kind: kind, Key: "principal/shared", Qualifier: principalscope.Qualifier{Tenant: principalscope.Known("tenant-a"), Department: principalscope.Known("shared")}, ExpiresAt: testNow.Add(time.Minute)}
		_, err = store.Put(ctx, "rollback", Rule{Kind: kind, Key: qualified.Key}, testNow)
		require.NoError(t, err)
		owned, err := store.Put(ctx, "rollback", qualified, testNow)
		require.NoError(t, err)
		result, err = store.DeleteQualified(ctx, "rollback", kind, qualified.Key, qualified.Qualifier, testNow)
		require.ErrorIs(t, err, ErrUnavailable)
		require.Zero(t, result)
		got, err = store.Snapshot(ctx, "rollback", kind, testNow)
		require.NoError(t, err)
		require.Equal(t, owned, got, "failed exact delete must retain global and qualified rules/revision/deadline")
	}
	want, err = store.Snapshot(ctx, "rollback", Session, testNow)
	require.NoError(t, err)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = store.Put(canceled, "rollback", Rule{Kind: Session, Key: "other"}, testNow)
	require.ErrorIs(t, err, ErrUnavailable)
	got, err = store.Snapshot(ctx, "rollback", Session, testNow)
	require.NoError(t, err)
	require.Equal(t, want, got)
}
