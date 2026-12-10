//go:build integration

package backendoverrides_test

import (
	"context"
	"testing"

	b "github.com/aiproxer/aiproxer/internal/infra/backendoverrides"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
)

func TestDBParity_PostgresDirect(t *testing.T) {
	dsn := testkit.SkipUnlessPostgres(t)
	d := testkit.OpenPostgresBunForTest(t, dsn, 4)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	require.NoError(t, b.Migrate(t.Context(), d))
	require.NoError(t, b.VerifySchema(t.Context(), d))
	restore := "CREATE TABLE backend_override_scopes (scope TEXT PRIMARY KEY,revision BIGINT NOT NULL CHECK (revision>=0))"
	t.Cleanup(func() {
		_, err := d.ExecContext(context.Background(), `DROP TABLE IF EXISTS backend_override_scopes`)
		require.NoError(t, err)
		_, err = d.ExecContext(context.Background(), restore)
		require.NoError(t, err)
	})
	_, err := d.ExecContext(t.Context(), `DROP TABLE backend_override_scopes`)
	require.NoError(t, err)
	_, err = d.ExecContext(t.Context(), `CREATE TABLE backend_override_scopes (scope TEXT PRIMARY KEY,revision INTEGER NOT NULL CHECK (revision>=0))`)
	require.NoError(t, err)
	require.ErrorContains(t, b.VerifySchema(t.Context(), d), "invalid type")
	_, err = d.ExecContext(t.Context(), `DROP TABLE backend_override_scopes`)
	require.NoError(t, err)
	_, err = d.ExecContext(t.Context(), restore)
	require.NoError(t, err)
	require.NoError(t, b.VerifySchema(t.Context(), d))
	postgresContract(t, d, dsn)
}

func TestPostgresPooled_BackendOverrides(t *testing.T) {
	adminDSN, runtimeDSN := testkit.SkipUnlessPostgresPooled(t)
	admin := testkit.OpenPostgresBunForTest(t, adminDSN, 1)
	migrateErr := b.Migrate(t.Context(), admin)
	closeErr := admin.Close()
	require.NoError(t, migrateErr)
	require.NoError(t, closeErr)
	d := testkit.OpenPostgresBunForTest(t, runtimeDSN, 4)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	guard := testkit.NewRuntimeSQLGuard()
	d.AddQueryHook(guard)
	require.NoError(t, b.VerifySchema(t.Context(), d))
	postgresContract(t, d, runtimeDSN)
	guard.AssertNoViolations(t)
}

func postgresContract(t *testing.T, d *bun.DB, dsn string) {
	t.Helper()
	// Unique scope keeps parallel test invocations isolated without schema/session state.
	scope := testkit.UniquePostgresStoreID("bo")
	runContractScope(t, d, func(t *testing.T) *bun.DB {
		second := testkit.OpenPostgresBunForTest(t, dsn, 4)
		t.Cleanup(func() { require.NoError(t, second.Close()) })
		guard := testkit.NewRuntimeSQLGuard()
		second.AddQueryHook(guard)
		t.Cleanup(func() { guard.AssertNoViolations(t) })
		return second
	}, scope)
	t.Cleanup(func() {
		for _, table := range []string{"backend_override_scoped_decisions", "backend_override_memberships", "backend_override_instances", "backend_override_decisions", "backend_override_scopes"} {
			_, err := d.ExecContext(context.Background(), "DELETE FROM "+table+" WHERE scope IN (?,?)", scope, scope+"-other")
			require.NoError(t, err)
		}
	})
}
