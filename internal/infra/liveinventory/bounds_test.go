package liveinventory

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
)

func runSchemaConstraints(t *testing.T, d *bun.DB, scope string) {
	t.Helper()
	store, err := OpenStore(t.Context(), d)
	require.NoError(t, err)
	_, err = store.Publish(t.Context(), scope, ownerA, 1, document)
	require.NoError(t, err)
	for _, set := range []string{"slot=0", "slot=65", "revision=0", "format_version=0"} {
		_, err := d.ExecContext(t.Context(), "UPDATE live_inventory_slots SET "+set+" WHERE scope=?", scope)
		require.Error(t, err)
	}
	_, err = d.ExecContext(t.Context(), "UPDATE live_inventory_slots SET payload=? WHERE scope=?", []byte(strings.Repeat("x", MaxPayload+1)), scope)
	require.Error(t, err)
	got, err := store.Snapshot(t.Context(), scope)
	require.NoError(t, err)
	require.Len(t, got.Sources, 1)
	require.Equal(t, document, got.Sources[0].Payload)
}

func TestStore_SchemaBoundsAndCorruptOversize(t *testing.T) {
	d := sqliteDB(t, filepath.Join(t.TempDir(), "bounds.db"))
	require.NoError(t, Migrate(t.Context(), d))
	runSchemaConstraints(t, d, "bounds")
	// Simulate corruption on this isolated hermetic database only.
	_, err := d.ExecContext(t.Context(), "PRAGMA ignore_check_constraints=ON")
	require.NoError(t, err)
	_, err = d.ExecContext(t.Context(), "UPDATE live_inventory_slots SET payload=? WHERE scope='bounds'", []byte(strings.Repeat("x", MaxPayload*2)))
	require.NoError(t, err)
	store, err := OpenStore(t.Context(), d)
	require.NoError(t, err)
	got, err := store.Snapshot(t.Context(), "bounds")
	require.NoError(t, err)
	require.Equal(t, "invalid", got.Sources[0].Status)
	require.Empty(t, got.Sources[0].Payload)
	_, err = d.ExecContext(t.Context(), "PRAGMA ignore_check_constraints=OFF")
	require.NoError(t, err)
}

func TestStore_CanceledPoolWaitReleasesRowsAndBorrow(t *testing.T) {
	d := sqliteDB(t, filepath.Join(t.TempDir(), "wait.db"))
	require.NoError(t, Migrate(t.Context(), d))
	store, err := OpenStore(t.Context(), d)
	require.NoError(t, err)
	conn, err := d.DB.Conn(t.Context())
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	_, readErr := store.Snapshot(ctx, "wait")
	cancel()
	require.NoError(t, conn.Close())
	require.ErrorIs(t, readErr, ErrUnavailable)
	_, err = store.Publish(t.Context(), "wait", ownerA, 1, document)
	require.NoError(t, err)
	got, err := store.Snapshot(t.Context(), "wait")
	require.NoError(t, err)
	require.Equal(t, document, got.Sources[0].Payload)
	require.NoError(t, d.PingContext(t.Context()))
}
