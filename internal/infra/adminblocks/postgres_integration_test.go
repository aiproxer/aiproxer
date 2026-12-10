//go:build integration

package adminblocks

import (
	"context"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
)

// Requires AIP_REQUIRE_POSTGRES=1 and direct runtime/admin test DSNs.
// The same contract runs through the canonical dbparity entry point.
func TestDBParity_PostgresDirect(t *testing.T) {
	runtimeDSN := testkit.SkipUnlessPostgres(t)
	adminDSN, ok := testkit.PostgresAdminDSN()
	require.True(t, ok)
	runPostgres(t, adminDSN, runtimeDSN)
}

func TestPostgres_ReadinessRejectsIncompatibleColumnTypes(t *testing.T) {
	dsn := testkit.SkipUnlessPostgres(t)
	d := testkit.OpenPostgresBunForTest(t, dsn, 4)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	ctx := t.Context()
	require.NoError(t, Migrate(ctx, d))
	require.NoError(t, VerifySchema(ctx, d))
	restore := "CREATE TABLE admin_block_revisions (scope TEXT NOT NULL,kind TEXT NOT NULL,revision BIGINT NOT NULL,PRIMARY KEY (scope,kind))"
	t.Cleanup(func() {
		_, err := d.ExecContext(context.Background(), `DROP TABLE IF EXISTS admin_block_revisions`)
		require.NoError(t, err)
		_, err = d.ExecContext(context.Background(), restore)
		require.NoError(t, err)
	})
	_, err := d.ExecContext(ctx, `DROP TABLE admin_block_revisions`)
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `CREATE TABLE admin_block_revisions (scope TEXT NOT NULL,kind TEXT NOT NULL,revision TEXT NOT NULL,PRIMARY KEY (scope,kind))`)
	require.NoError(t, err)
	require.ErrorContains(t, VerifySchema(ctx, d), "type mismatch")
}

// Requires explicitly attested transaction-pool runtime plus a direct admin endpoint.
func TestPostgresPooled_TransactionalBlocks(t *testing.T) {
	admin, runtime := testkit.SkipUnlessPostgresPooled(t)
	runPostgres(t, admin, runtime)
}

func runPostgres(t *testing.T, adminDSN, runtimeDSN string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	admin := testkit.OpenPostgresBunForTest(t, adminDSN, 1)
	failure := &queryFailure{contains: "bun_admin_blocks_migrations"}
	admin.AddQueryHook(failure)
	failure.enabled.Store(true)
	require.Error(t, Migrate(ctx, admin))
	failure.enabled.Store(false)
	require.NoError(t, Migrate(ctx, admin))
	require.NoError(t, Migrate(ctx, admin))
	a := testkit.OpenPostgresBunForTest(t, runtimeDSN, 4)
	b := testkit.OpenPostgresBunForTest(t, runtimeDSN, 4)
	guard := testkit.NewRuntimeSQLGuard()
	a.AddQueryHook(guard)
	b.AddQueryHook(guard)
	scope := testkit.UniquePostgresStoreID("admin-blocks")
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		require.NoError(t, admin.RunInTx(cleanupCtx, nil, func(ctx context.Context, tx bun.Tx) error {
			for _, query := range []string{
				"DELETE FROM admin_block_rules WHERE scope LIKE ?",
				"DELETE FROM admin_block_revisions WHERE scope LIKE ?",
			} {
				if _, err := tx.ExecContext(ctx, query, scope+"%"); err != nil {
					return err
				}
			}
			return nil
		}))
	})
	require.NoError(t, VerifySchema(ctx, a))
	require.NoError(t, VerifySchema(ctx, b))
	runContract(t, a, b, scope)
	store, err := OpenStore(ctx, a)
	require.NoError(t, err)
	want, err := store.Put(ctx, scope, Rule{Kind: Session, Key: "rollback"}, testNow)
	require.NoError(t, err)
	rollback := &queryFailure{contains: "DELETE FROM admin_block_rules"}
	a.AddQueryHook(rollback)
	rollback.enabled.Store(true)
	result, err := store.Delete(ctx, scope, Session, "rollback", testNow)
	require.ErrorIs(t, err, ErrUnavailable)
	require.Zero(t, result)
	rollback.enabled.Store(false)
	got, err := store.Snapshot(ctx, scope, Session, testNow)
	require.NoError(t, err)
	require.Equal(t, want, got)
	guard.AssertNoViolations(t)
}
