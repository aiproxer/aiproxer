package liveinventory

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/infra/db"
	"github.com/aiproxer/aiproxer/internal/testkit/sqlitefixture"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"modernc.org/sqlite"
)

// A driver-boundary lost acknowledgement must not be confused with a rejected write.
type ackFault struct {
	mode  atomic.Int32
	after func() error
}
type ackConnector struct {
	driver.Connector
	fault *ackFault
}

func (c ackConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return ackConn{Conn: conn, fault: c.fault}, nil
}

type ackConn struct {
	driver.Conn
	fault *ackFault
}

func (c ackConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	exec, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	mode := int32(0)
	if strings.HasPrefix(q, "INSERT INTO live_inventory_slots") {
		mode = c.fault.mode.Swap(0)
	}
	if mode == 2 {
		return nil, errors.New("injected pre-write rejection")
	}
	result, err := exec.ExecContext(ctx, q, args)
	if err != nil || mode == 0 {
		return result, err
	}
	if c.fault.after != nil {
		if err := c.fault.after(); err != nil {
			return nil, err
		}
	}
	if mode == 3 {
		return failedRowsAffected{Result: result}, nil
	}
	return nil, errors.New("injected lost commit acknowledgement")
}

func (c ackConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	query, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	return query.QueryContext(ctx, q, args)
}

type failedRowsAffected struct{ driver.Result }

func (failedRowsAffected) RowsAffected() (int64, error) {
	return 0, errors.New("injected result uncertainty")
}

type sqliteConnector struct{ dsn string }

func (c sqliteConnector) Driver() driver.Driver                        { return &sqlite.Driver{} }
func (c sqliteConnector) Connect(context.Context) (driver.Conn, error) { return c.Driver().Open(c.dsn) }

func faultDB(t *testing.T, connector driver.Connector, dialectName db.Dialect) (*bun.DB, *ackFault) {
	t.Helper()
	fault := &ackFault{}
	raw := sql.OpenDB(ackConnector{Connector: connector, fault: fault})
	raw.SetMaxOpenConns(1)
	d, err := db.NewBunDB(raw, dialectName)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	return d, fault
}

func TestPublication_UnknownAcknowledgement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ack.db")
	dsn, err := sqlitefixture.FileDSN(path)
	require.NoError(t, err)
	a, fault := faultDB(t, sqliteConnector{dsn: dsn}, db.DialectSQLite)
	b := sqliteDB(t, path)
	require.NoError(t, Migrate(t.Context(), a))
	runAcknowledgementContract(t, a, b, fault, "ack")
}

func runAcknowledgementContract(t *testing.T, a, b *bun.DB, fault *ackFault, scope string) {
	t.Helper()
	store, err := OpenStore(t.Context(), a)
	require.NoError(t, err)
	for _, tc := range []struct {
		name string
		mode int32
		set  string
		want error
	}{
		{"committed", 1, "", nil},
		{"rejected", 2, "", ErrUnavailable},
		{"result-uncertain", 3, "", nil},
		{"different-owner", 1, "incarnation='" + ownerB + "'", ErrUnavailable},
		{"different-revision", 1, "revision=2", ErrUnavailable},
		{"different-payload", 1, "payload=?", ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := scope + "-" + tc.name
			var callbackErr error
			fault.after = func() error {
				if tc.set == "" {
					return nil
				}
				args := []any{ns}
				if tc.set == "payload=?" {
					args = []any{[]byte("{}"), ns}
				}
				_, callbackErr = b.ExecContext(t.Context(), "UPDATE live_inventory_slots SET "+tc.set+" WHERE scope=?", args...)
				return callbackErr
			}
			fault.mode.Store(tc.mode)
			p, err := store.Publish(t.Context(), ns, ownerA, 1, document)
			require.ErrorIs(t, err, tc.want)
			require.NoError(t, callbackErr)
			require.Zero(t, fault.mode.Load(), "the fault must run at the real driver write boundary")
			if tc.want != nil {
				require.Zero(t, p)
				return
			}
			require.Equal(t, int64(1), p.Revision)
			again, err := store.Publish(t.Context(), ns, ownerA, 1, document)
			require.NoError(t, err)
			require.Equal(t, p.Slot, again.Slot)
			_, err = store.Publish(t.Context(), ns, ownerA, 1, []byte("{}"))
			require.ErrorIs(t, err, ErrConflict)
			require.NoError(t, store.Expire(t.Context(), ns, ownerA))
			_, err = store.Publish(t.Context(), ns, ownerA, 1, document)
			require.ErrorIs(t, err, ErrConflict)
			renewed, err := store.Publish(t.Context(), ns, ownerA, 2, document)
			require.NoError(t, err)
			require.Equal(t, p.Slot, renewed.Slot)
		})
	}
	fault.after = nil
}
