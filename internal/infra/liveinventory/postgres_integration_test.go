//go:build integration

package liveinventory

import (
	"context"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/infra/db"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun/driver/pgdriver"
)

// Parent runs these with strict flags; default hermetic checks never connect.
func TestDBParity_PostgresDirect(t *testing.T) {
	runtime := testkit.SkipUnlessPostgres(t)
	admin, ok := testkit.PostgresAdminDSN()
	require.True(t, ok)
	runPostgres(t, admin, runtime)
}

func TestPostgresPooled_LiveInventory(t *testing.T) {
	admin, runtime := testkit.SkipUnlessPostgresPooled(t)
	runPostgres(t, admin, runtime)
}

func runPostgres(t *testing.T, adminDSN, runtimeDSN string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	admin := testkit.OpenPostgresBunForTest(t, adminDSN, 1)
	t.Cleanup(func() { require.NoError(t, admin.Close()) })
	require.NoError(t, Migrate(ctx, admin))
	require.NoError(t, Migrate(ctx, admin))
	require.NoError(t, VerifySchema(ctx, admin))
	a, fault := faultDB(t, pgdriver.NewConnector(pgdriver.WithDSN(runtimeDSN)), db.DialectPostgres)
	b := testkit.OpenPostgresBunForTest(t, runtimeDSN, 1)
	t.Cleanup(func() { require.NoError(t, b.Close()) })
	scope := testkit.UniquePostgresStoreID("live-inventory")
	// Own only this run's namespaces. Shared schema is never changed or dropped.
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		_, err := admin.ExecContext(cleanup, "DELETE FROM live_inventory_slots WHERE scope=? OR scope LIKE ?", scope, scope+"-%")
		require.NoError(t, err)
	})
	guard := testkit.NewRuntimeSQLGuard()
	a.AddQueryHook(guard)
	b.AddQueryHook(guard)
	require.NoError(t, VerifySchema(ctx, a))
	require.NoError(t, VerifySchema(ctx, b))
	runContract(t, a, b, scope)
	runAcknowledgementContract(t, a, b, fault, scope+"-ack")
	runSchemaConstraints(t, admin, scope+"-constraints")
	guard.AssertNoViolations(t)
}
