package liveinventory

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/infra/db"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/internal/testkit/sqlitefixture"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	_ "modernc.org/sqlite"
)

const (
	ownerA = "0000000000000000000000000000000a"
	ownerB = "0000000000000000000000000000000b"
)

var document = []byte("{\"observations\":[]}")

func sqliteDB(t *testing.T, path string) *bun.DB {
	t.Helper()
	dsn, err := sqlitefixture.FileDSN(path)
	require.NoError(t, err)
	raw, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	raw.SetMaxOpenConns(1)
	d, err := db.NewBunDB(raw, db.DialectSQLite)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	return d
}

func TestRuntimeReadiness_NoDDLAndUnknownVersion(t *testing.T) {
	d := sqliteDB(t, filepath.Join(t.TempDir(), "store.db"))
	guard := testkit.NewRuntimeSQLGuard()
	d.AddQueryHook(guard)
	_, err := OpenStore(t.Context(), d)
	require.ErrorIs(t, err, ErrUnavailable)
	var n int
	require.NoError(t, d.NewRaw("SELECT count(*) FROM sqlite_master WHERE name='live_inventory_slots'").Scan(t.Context(), &n))
	require.Zero(t, n)
	guard.AssertNoViolations(t)
	require.NoError(t, Migrate(t.Context(), d))
	require.NoError(t, Migrate(t.Context(), d))
	// A guard observing migrations is intentionally not reused for the runtime checks.
	runtime := sqliteDB(t, filepath.Join(t.TempDir(), "empty.db"))
	require.NoError(t, Migrate(t.Context(), runtime))
	require.NoError(t, VerifySchema(t.Context(), runtime))
	_, err = runtime.ExecContext(t.Context(), "UPDATE bun_live_inventory_migrations SET name='99999999999999'")
	require.NoError(t, err)
	_, err = OpenStore(t.Context(), runtime)
	require.ErrorIs(t, err, ErrUnavailable)
}

func TestDBParity_SQLite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	a, b := sqliteDB(t, path), sqliteDB(t, path)
	require.NoError(t, Migrate(t.Context(), a))
	runContract(t, a, b, "logical")
}

func runContract(t *testing.T, a, b *bun.DB, scope string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	guard := testkit.NewRuntimeSQLGuard()
	a.AddQueryHook(guard)
	b.AddQueryHook(guard)
	var first, second Repository
	var err error
	first, err = OpenStore(ctx, a)
	require.NoError(t, err)
	second, err = OpenStore(ctx, b)
	require.NoError(t, err)
	t.Run("AtomicCASNamespaceAndCleanup", func(t *testing.T) {
		p, err := first.Publish(ctx, scope, ownerA, 1, document)
		require.NoError(t, err)
		require.Equal(t, 1, p.Slot)
		require.Equal(t, int64(1), p.Revision)
		snap, err := second.Snapshot(ctx, scope)
		require.NoError(t, err)
		require.Len(t, snap.Sources, 1)
		require.Equal(t, document, snap.Sources[0].Payload)
		require.Equal(t, "fresh", snap.Sources[0].Status)
		require.InDelta(t, 15000, snap.Sources[0].Remaining.Milliseconds(), 1000)
		var databaseNow int64
		require.NoError(t, b.NewRaw("SELECT "+clockSQL(b)).Scan(ctx, &databaseNow))
		require.WithinDuration(t, time.UnixMilli(databaseNow), snap.ReadAt, WorkBudget)
		snap.Sources[0].Payload[0] = 'x'
		_, err = second.Publish(ctx, scope, ownerA, 1, []byte("{}"))
		require.ErrorIs(t, err, ErrConflict)
		_, err = second.Publish(ctx, scope, ownerA, 2, []byte("{}"))
		require.NoError(t, err)
		other, err := second.Snapshot(ctx, scope+"-other")
		require.NoError(t, err)
		require.Empty(t, other.Sources)
		require.NoError(t, first.Expire(ctx, scope, ownerA))
		expired, err := second.Snapshot(ctx, scope)
		require.NoError(t, err)
		require.Equal(t, "expired", expired.Sources[0].Status)
		require.Empty(t, expired.Sources[0].Payload)
		q, err := second.Publish(ctx, scope, ownerB, 1, document)
		require.NoError(t, err)
		require.Equal(t, p.Slot, q.Slot)
		require.NoError(t, first.Expire(ctx, scope, ownerA))
		got, err := first.Snapshot(ctx, scope)
		require.NoError(t, err)
		require.Len(t, got.Sources, 1)
		require.Equal(t, ownerB, got.Sources[0].Incarnation)
		require.Equal(t, "fresh", got.Sources[0].Status)
	})
	t.Run("ExpiryAndCorruption", func(t *testing.T) {
		ns := scope + "-expiry"
		_, err := first.Publish(ctx, ns, ownerA, 4, document)
		require.NoError(t, err)
		for _, tc := range []struct {
			age     int
			status  string
			payload bool
			count   int
		}{
			{5900, "fresh", true, 1}, {6100, "stale", true, 1}, {15000, "expired", false, 1}, {60000, "", false, 0},
		} {
			_, err := a.ExecContext(ctx, "UPDATE live_inventory_slots SET heartbeat_ms="+clockSQL(a)+"-?, expires_ms="+clockSQL(a)+"+15000 WHERE scope=?", tc.age, ns)
			require.NoError(t, err)
			got, err := second.Snapshot(ctx, ns)
			require.NoError(t, err)
			require.Len(t, got.Sources, tc.count)
			if tc.count > 0 {
				require.Equal(t, tc.status, got.Sources[0].Status)
				require.Equal(t, tc.payload, len(got.Sources[0].Payload) > 0)
			}
		}
		for _, set := range []string{"format_version=2", "format_version=1,payload=?"} {
			args := []any{ns}
			if strings.Contains(set, "?") {
				args = []any{[]byte("{broken"), ns}
			}
			_, err := a.ExecContext(ctx, "UPDATE live_inventory_slots SET heartbeat_ms="+clockSQL(a)+",expires_ms="+clockSQL(a)+"+15000,"+set+" WHERE scope=?", args...)
			require.NoError(t, err)
			got, err := second.Snapshot(ctx, ns)
			require.NoError(t, err)
			require.Equal(t, "invalid", got.Sources[0].Status)
			require.Empty(t, got.Sources[0].Payload)
		}
	})
	t.Run("CapacityAndReclaim", func(t *testing.T) {
		ns := scope + "-capacity"
		for i := 1; i <= 64; i++ {
			_, err := first.Publish(ctx, ns, fmt.Sprintf("%032x", i), 1, document)
			require.NoError(t, err)
		}
		_, err := second.Publish(ctx, ns, fmt.Sprintf("%032x", 65), 1, document)
		require.ErrorIs(t, err, ErrCapacity)
		other, err := second.Publish(ctx, ns+"-other", ownerA, 1, document)
		require.NoError(t, err)
		require.Equal(t, 1, other.Slot)
		_, err = a.ExecContext(ctx, "UPDATE live_inventory_slots SET expires_ms="+clockSQL(a)+"-1 WHERE scope=? AND slot=1", ns)
		require.NoError(t, err)
		p, err := second.Publish(ctx, ns, fmt.Sprintf("%032x", 65), 1, document)
		require.NoError(t, err)
		require.Equal(t, 1, p.Slot)
		require.NoError(t, first.Expire(ctx, ns, fmt.Sprintf("%032x", 1)))
		got, err := second.Snapshot(ctx, ns)
		require.NoError(t, err)
		require.Len(t, got.Sources, 64)
		require.Equal(t, fmt.Sprintf("%032x", 65), got.Sources[0].Incarnation)
		require.Equal(t, "fresh", got.Sources[0].Status)
	})
	t.Run("BoundsAndBorrowing", func(t *testing.T) {
		for _, tc := range []struct {
			scope, owner string
			rev          int64
			payload      []byte
		}{
			{"", ownerA, 1, document},
			{strings.Repeat("x", 129), ownerA, 1, document},
			{scope + "%", ownerA, 1, document},
			{scope, "not-an-incarnation", 1, document},
			{scope, ownerA, 0, document},
			{scope, ownerA, 1, []byte("{")},
			{scope, ownerA, 1, []byte("null")},
			{scope, ownerA, 1, bytes.Repeat([]byte(" "), MaxPayload+1)},
		} {
			_, err := first.Publish(ctx, tc.scope, tc.owner, tc.rev, tc.payload)
			require.ErrorIs(t, err, ErrInvalid)
		}
		max := []byte("{\"v\":\"" + strings.Repeat("a", MaxPayload-8) + "\"}")
		require.Len(t, max, MaxPayload)
		_, err := first.Publish(ctx, scope+"-max", ownerA, 1, max)
		require.NoError(t, err)
		got, err := second.Snapshot(ctx, scope+"-max")
		require.NoError(t, err)
		require.Equal(t, max, got.Sources[0].Payload)
		canceled, stop := context.WithCancel(ctx)
		stop()
		_, err = first.Publish(canceled, scope, ownerA, 100, document)
		require.ErrorIs(t, err, ErrUnavailable)
		require.NoError(t, a.PingContext(ctx))
		require.NoError(t, b.PingContext(ctx))
	})
	runCASContract(t, a, b, scope+"-cas")
	guard.AssertNoViolations(t)
}
