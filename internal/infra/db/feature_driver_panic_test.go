package db

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/infra/proxymemorystore"
	"github.com/aiproxer/aiproxer/internal/plugins/features/proxymemory"
	"github.com/stretchr/testify/require"
	"modernc.org/sqlite"
)

func TestFeaturePoolPublicationDriverPanic(t *testing.T) {
	for _, point := range []string{"query", "columns", "iteration", "rows_close", "rows_close_before_finalize", "statement_close_before_finalize", "rollback_error"} {
		t.Run(point, func(t *testing.T) {
			ctx := t.Context()
			dsn := fmt.Sprintf("file:publication-driver-panic-%s?mode=memory&cache=shared", rand.Text())
			var dbPath string
			attempts := 1
			if point == "statement_close_before_finalize" && runtime.GOOS == "linux" {
				dir, err := filepath.EvalSymlinks(t.TempDir())
				require.NoError(t, err)
				dbPath = filepath.Join(dir, "memory.db")
				dsn = dbPath
				attempts = 32
			}
			base, err := sqlite.NewConnector(dsn)
			require.NoError(t, err)
			if dbPath == "" {
				// Keep the in-memory database alive across physical connection replacement.
				keeper := sql.OpenDB(base)
				t.Cleanup(func() { require.NoError(t, keeper.Close()) })
				require.NoError(t, keeper.PingContext(ctx))
			}
			fault := &publicationFaultConnector{Connector: base, point: point}
			pool := sql.OpenDB(featureDriverConnector{Connector: fault, prepareQueries: true})
			pool.SetMaxOpenConns(1)
			db, err := NewBunDB(pool, DialectSQLite)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			require.NoError(t, proxymemorystore.EnsureSchema(ctx, db))
			store := proxymemorystore.New(db, nil)

			alice := proxymemory.Owner{TenantID: "tenant", PrincipalID: "alice", ProjectKey: "project"}
			bob := proxymemory.Owner{TenantID: "tenant", PrincipalID: "bob", ProjectKey: "project"}
			for _, owner := range []proxymemory.Owner{alice, bob} {
				_, err := db.NewRaw(`INSERT INTO proxy_memory_banks
					(tenant_id, principal_id, project_key, project_label)
					VALUES (?, ?, ?, 'label')`, owner.TenantID, owner.PrincipalID, owner.ProjectKey).Exec(ctx)
				require.NoError(t, err)
			}
			require.NoError(t, store.AddNote(ctx, alice, proxymemory.Note{NoteID: "alice-note", Text: "pending"}))
			banks, err := store.ClaimBanks(ctx, proxymemory.ClaimQuery{NowMS: 10, LeaseUntilMS: 100, LeaseOwner: "worker", Limit: 1})
			require.NoError(t, err)
			require.Len(t, banks, 1)
			fault.armed = true
			for attempt := 1; attempt <= attempts; attempt++ {
				bounded, cancel := context.WithTimeout(ctx, 3*time.Second)
				result := make(chan error, 1)
				go func() {
					result <- store.PublishBank(bounded, banks[0], proxymemory.Publication{
						MemorySummary: "do not publish", ConsumedNoteIDs: []string{"alice-note"},
					})
				}()
				select {
				case err = <-result:
					cancel()
				case <-bounded.Done():
					cancel()
					t.Fatal("publication stranded the single checked-out database connection")
				}
				require.Error(t, err)
				require.True(t, fault.hit, "the driver fault must have fired")
				require.NotContains(t, err.Error(), driverPanicPayload)
				if point == "statement_close_before_finalize" {
					require.Equal(t, attempt, fault.statementClosePanics, "the statement must still be unfinalized")
				}
				if point == "rollback_error" {
					require.ErrorIs(t, err, errPublishRead)
					require.True(t, fault.rollbackFailed, "ROLLBACK was refused before it reached SQLite")
				} else {
					var isolated *safety.PanicError
					require.ErrorAs(t, err, &isolated)
					if point == "statement_close_before_finalize" {
						require.Equal(t, "feature_db_statement_close", isolated.Operation())
					}
				}
				require.Equal(t, attempt, fault.reads, "the failed driver operation must not be replayed")
			}

			next, stop := context.WithTimeout(ctx, 3*time.Second)
			defer stop()
			require.NoError(t, store.AddNote(next, bob, proxymemory.Note{NoteID: "bob-note", Text: "healthy"}))
			require.Equal(t, attempts+1, fault.connections, "the poisoned connection cannot serve Bob even after rollback")
			var version int64
			var lease string
			require.NoError(t, db.NewRaw(`SELECT version, lease_owner FROM proxy_memory_banks WHERE principal_id = 'alice'`).Scan(next, &version, &lease))
			require.Equal(t, banks[0].Version, version)
			require.Equal(t, "worker", lease)
			var notes int
			require.NoError(t, db.NewRaw(`SELECT count(*) FROM proxy_memory_notes WHERE note_id IN ('alice-note', 'bob-note')`).Scan(next, &notes))
			require.Equal(t, 2, notes, "the failed publication must preserve Alice's note and Bob's later write")
			if dbPath != "" {
				require.NoError(t, db.Close())
				require.Zero(t, countDatabaseDescriptors(t, dbPath), "database descriptors retained after %d pre-finalization panics", attempts)
			}
		})
	}
}

func countDatabaseDescriptors(t *testing.T, dbPath string) int {
	t.Helper()
	const procFD = "/proc/self/fd"
	entries, err := os.ReadDir(procFD)
	require.NoError(t, err)
	count := 0
	for _, entry := range entries {
		target, err := os.Readlink(filepath.Join(procFD, entry.Name()))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		require.NoError(t, err)
		if target == dbPath {
			count++
		}
	}
	return count
}

const driverPanicPayload = "secret-driver-panic-value"

var (
	errPublishRead = errors.New("test: publication read failed")
	errRollback    = errors.New("test: rollback did not reach SQLite")
)

type publicationFaultConnector struct {
	driver.Connector
	point                      string
	armed, hit, rollbackFailed bool
	statementClosePanics       int
	reads, connections         int
}

func (f *publicationFaultConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := f.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	f.connections++
	return &publicationFaultConn{Conn: conn, fault: f}, nil
}

type publicationFaultConn struct {
	driver.Conn
	fault *publicationFaultConnector
}

func (c *publicationFaultConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	beginner, ok := c.Conn.(driver.ConnBeginTx)
	if !ok {
		return nil, errors.ErrUnsupported
	}
	return beginner.BeginTx(ctx, opts)
}

func (c *publicationFaultConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	q, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	return c.fault.query(query, func() (driver.Rows, error) { return q.QueryContext(ctx, query, args) })
}

func (c *publicationFaultConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	p, ok := c.Conn.(driver.ConnPrepareContext)
	if !ok {
		return nil, errors.ErrUnsupported
	}
	stmt, err := p.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	return publicationFaultStmt{Stmt: stmt, fault: c.fault, query: query}, nil
}

type publicationFaultStmt struct {
	driver.Stmt
	fault *publicationFaultConnector
	query string
}

func (s publicationFaultStmt) Close() error {
	if s.fault.armed && s.fault.point == "statement_close_before_finalize" &&
		strings.Contains(s.query, "SELECT count(*) FROM proxy_memory_extractions") {
		s.fault.statementClosePanics++
		panic(driverPanicPayload)
	}
	return s.Stmt.Close()
}

func (s publicationFaultStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	q, ok := s.Stmt.(driver.StmtQueryContext)
	if !ok {
		return nil, errors.ErrUnsupported
	}
	return s.fault.query(s.query, func() (driver.Rows, error) { return q.QueryContext(ctx, args) })
}

func (f *publicationFaultConnector) query(query string, run func() (driver.Rows, error)) (driver.Rows, error) {
	if !f.armed || !strings.Contains(query, "SELECT count(*) FROM proxy_memory_extractions") {
		return run()
	}
	f.reads++
	f.hit = true
	switch f.point {
	case "query":
		panic(driverPanicPayload)
	case "rollback_error":
		return nil, errPublishRead
	default:
		rows, err := run()
		if err != nil {
			return nil, err
		}
		return publicationFaultRows{Rows: rows, point: f.point}, nil
	}
}

func (c *publicationFaultConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	f := c.fault
	if f.armed && f.hit && f.point == "rollback_error" && query == "ROLLBACK" {
		f.rollbackFailed = true
		return nil, errRollback
	}
	e, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	return e.ExecContext(ctx, query, args)
}

type publicationFaultRows struct {
	driver.Rows
	point string
}

func (r publicationFaultRows) Columns() []string {
	if r.point == "columns" {
		panic(driverPanicPayload)
	}
	return r.Rows.Columns()
}

func (r publicationFaultRows) Next(dest []driver.Value) error {
	if r.point == "iteration" {
		panic(driverPanicPayload)
	}
	return r.Rows.Next(dest)
}

func (r publicationFaultRows) Close() error {
	if r.point == "rows_close_before_finalize" {
		panic(driverPanicPayload)
	}
	err := r.Rows.Close()
	if r.point == "rows_close" {
		panic(driverPanicPayload)
	}
	return err
}
