package backendoverrides_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	b "github.com/aiproxer/aiproxer/internal/infra/backendoverrides"
	"github.com/aiproxer/aiproxer/internal/infra/db"
	"github.com/aiproxer/aiproxer/internal/infra/dbmigrate"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/stretchr/testify/require"
	"modernc.org/sqlite"
)

// A driver-boundary fault exercises the real adapter's ambiguous Commit return,
// both when SQLite committed and when it rolled back before losing the response.
type ackConnector struct {
	driver.Connector
	armed    atomic.Bool
	rollback bool
}

func (c *ackConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &ackConn{Conn: conn, c: c}, nil
}

type ackConn struct {
	driver.Conn
	c *ackConnector
}

func (c *ackConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *ackConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	beginner, ok := c.Conn.(driver.ConnBeginTx)
	if !ok {
		return nil, errors.New("test driver lacks BeginTx")
	}
	tx, err := beginner.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &ackTx{Tx: tx, c: c.c}, nil
}

type ackTx struct {
	driver.Tx
	c *ackConnector
}

func (tx *ackTx) Commit() error {
	if !tx.c.armed.Swap(false) {
		return tx.Tx.Commit()
	}
	var err error
	if tx.c.rollback {
		err = tx.Rollback()
	} else {
		err = tx.Tx.Commit()
	}
	return errors.Join(err, errors.New("injected lost commit acknowledgement"))
}

func TestInventory_LostAcknowledgementResolvesAfterCompletion(t *testing.T) {
	for _, rollback := range []bool{false, true} {
		name := "committed"
		if rollback {
			name = "rolled back"
		}
		t.Run(name, func(t *testing.T) {
			dsn, err := db.SQLiteFileDSN(filepath.Join(t.TempDir(), "ack.db"))
			require.NoError(t, err)
			conn, err := sqlite.NewConnector(dsn)
			require.NoError(t, err)
			fault := &ackConnector{Connector: conn, rollback: rollback}
			sqldb := sql.OpenDB(fault)
			sqldb.SetMaxOpenConns(1)
			d, err := db.NewBunDB(sqldb, db.DialectSQLite)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, d.Close()) })
			require.NoError(t, b.Migrate(t.Context(), d))
			s := b.New(d)
			a := accept(t, s, claim(t, s, "ack", "a"), "join", "x")
			a = mutate(t, s, a, "x", true, "keep")
			a = scopedMutation(t, s, a, b.ScopedRule{Backend: "x", Model: "m"}, true)
			factory := b.ScopedRule{FactoryKind: "retained"}
			a = scopedMutation(t, s, a, factory, true)
			fault.armed.Store(true)
			mutation, err := s.Mutate(t.Context(), b.Mutation{Fence: a.Fence, Backend: "x", Model: "lost-mutation", Incarnation: 1, Disabled: true})
			require.Error(t, err)
			require.Equal(t, b.Unknown, mutation.Outcome)
			require.Zero(t, mutation.Snapshot, "unknown mutation has no publishable projection")
			a = snapshot(t, s, a)
			if rollback {
				require.Len(t, a.ScopedRules, 2)
			} else {
				require.Len(t, a.ScopedRules, 3)
			}
			fault.armed.Store(true)
			unknown, err := s.AcceptInventory(t.Context(), b.InventoryChange{Fence: a.Fence, OperationID: "remove"})
			require.Error(t, err)
			require.Equal(t, b.Unknown, unknown.Outcome)
			require.Zero(t, unknown.Snapshot, "unknown projection must never be applied")
			// The synchronous call has returned and joined the underlying transaction.
			resolved, err := s.ResolveInventory(t.Context(), a.Fence, "remove")
			require.NoError(t, err)
			if rollback {
				require.Equal(t, b.RolledBack, resolved.Outcome)
				require.Equal(t, a, snapshot(t, s, a))
			} else {
				require.Equal(t, b.Committed, resolved.Outcome)
				require.NotContains(t, resolved.Snapshot.Incarnations, "x")
				require.Empty(t, resolved.Snapshot.Disabled)
				require.Equal(t, []b.ScopedRule{factory}, resolved.Snapshot.ScopedRules)
				require.Equal(t, resolved.Snapshot, snapshot(t, s, resolved.Snapshot))
			}
		})
	}
}

func runSQLiteReopen(t *testing.T) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "reopen.db")
	d, err := db.OpenSQLiteBun(t.Context(), path)
	require.NoError(t, err)
	require.NoError(t, b.Migrate(t.Context(), d))
	s := b.New(d)
	before := claim(t, s, "reopen", "a")
	a := accept(t, s, before, "joined", "x")
	a = mutate(t, s, a, "x", true, "durable")
	a = scopedMutation(t, s, a, b.ScopedRule{Backend: "x", Model: "m"}, true)
	a = scopedMutation(t, s, a, b.ScopedRule{FactoryKind: "retained"}, true)
	acceptedBefore := a
	a = accept(t, s, a, "scoped-accepted", "x")
	require.NoError(t, d.Close())
	reopened := sqliteDB(t, path)
	require.NoError(t, b.VerifySchema(t.Context(), reopened))
	second := b.New(reopened)
	require.Equal(t, a, snapshot(t, second, a))
	receipt, err := second.ResolveInventory(t.Context(), acceptedBefore.Fence, "scoped-accepted")
	require.NoError(t, err)
	require.Equal(t, a, receipt.Snapshot)
	reboot := claim(t, second, "reopen", "a")
	reboot = accept(t, second, reboot, "startup", "x")
	require.Equal(t, a.Incarnations, reboot.Incarnations)
	require.Equal(t, a.Disabled, reboot.Disabled)
	require.Equal(t, a.ScopedRules, reboot.ScopedRules)
}

func TestInventory_ReceiptFailureRollsBackMembershipAndDecision(t *testing.T) {
	d := sqliteDB(t, filepath.Join(t.TempDir(), "rollback.db"))
	require.NoError(t, b.Migrate(t.Context(), d))
	s := b.New(d)
	a := accept(t, s, claim(t, s, "rollback", "a"), "join", "x")
	a = mutate(t, s, a, "x", true, "retain")
	a = scopedMutation(t, s, a, b.ScopedRule{Backend: "x", Model: "m"}, true)
	_, err := d.ExecContext(t.Context(), "CREATE TRIGGER reject_receipt BEFORE UPDATE OF accepted_receipt ON backend_override_instances BEGIN SELECT RAISE(ABORT,'receipt unavailable'); END")
	require.NoError(t, err)
	r, err := s.AcceptInventory(t.Context(), b.InventoryChange{Fence: a.Fence, OperationID: "remove"})
	require.Error(t, err)
	require.Equal(t, b.RolledBack, r.Outcome)
	require.Equal(t, a, snapshot(t, s, a), "scope revision, membership and decision all roll back")
	resolved, err := s.ResolveInventory(t.Context(), a.Fence, "remove")
	require.NoError(t, err)
	require.Equal(t, b.RolledBack, resolved.Outcome)
}

func TestSchema_VerifyNeverRepairsAndFailedMigrationRetries(t *testing.T) {
	d := sqliteDB(t, filepath.Join(t.TempDir(), "schema.db"))
	guard := testkit.NewRuntimeSQLGuard()
	d.AddQueryHook(guard)
	require.Error(t, b.VerifySchema(t.Context(), d))
	guard.AssertNoViolations(t)
	// Force failure late in baseline DDL. Earlier tables must roll back and the
	// history must not mark the failed migration as applied.
	_, err := d.ExecContext(t.Context(), "CREATE VIEW backend_override_memberships AS SELECT 1 AS backend")
	require.NoError(t, err)
	migrate, verify, err := dbmigrate.LookupPostgresComponent("backend-overrides")
	require.NoError(t, err)
	require.Error(t, migrate(t.Context(), d))
	var count int
	require.NoError(t, d.NewRaw("SELECT count(*) FROM bun_backend_overrides_migrations WHERE name=?", b.BaselineMigrationName).Scan(t.Context(), &count))
	require.Zero(t, count)
	require.NoError(t, d.NewRaw("SELECT count(*) FROM sqlite_master WHERE name='backend_override_scopes'").Scan(t.Context(), &count))
	require.Zero(t, count)
	_, err = d.ExecContext(t.Context(), "DROP VIEW backend_override_memberships")
	require.NoError(t, err)
	require.NoError(t, migrate(t.Context(), d))
	guard.Reset()
	require.NoError(t, verify(t.Context(), d))
	guard.AssertNoViolations(t)
	require.NoError(t, d.NewRaw("SELECT count(*) FROM bun_backend_overrides_migrations WHERE name=?", b.BaselineMigrationName).Scan(t.Context(), &count))
	require.Equal(t, 1, count)
	_, err = d.ExecContext(t.Context(), "DROP INDEX backend_override_membership_decision")
	require.NoError(t, err)
	guard.Reset()
	require.Error(t, verify(t.Context(), d))
	guard.AssertNoViolations(t)
}

func TestSchema_ScopedUpgradeAndReadOnlyVerification(t *testing.T) {
	d := sqliteDB(t, filepath.Join(t.TempDir(), "upgrade.db"))
	require.NoError(t, b.Migrate(t.Context(), d))
	s := b.New(d)
	a := accept(t, s, claim(t, s, "upgrade", "a"), "join", "x")
	a = mutate(t, s, a, "x", true, "legacy")
	_, err := d.ExecContext(t.Context(), "DROP TABLE backend_override_scoped_decisions")
	require.NoError(t, err)
	_, err = d.ExecContext(t.Context(), "DELETE FROM bun_backend_overrides_migrations WHERE name=?", b.ScopedMigrationName)
	require.NoError(t, err)
	guard := testkit.NewRuntimeSQLGuard()
	d.AddQueryHook(guard)
	require.Error(t, b.VerifySchema(t.Context(), d), "baseline-only deployment must not claim scoped readiness")
	guard.AssertNoViolations(t)
	require.NoError(t, b.Migrate(t.Context(), d))
	require.NoError(t, b.VerifySchema(t.Context(), d))
	require.Equal(t, a, snapshot(t, s, a), "upgrade must retain existing decisions and inventory")
	_, err = d.ExecContext(t.Context(), "DELETE FROM bun_backend_overrides_migrations WHERE name=?", b.ScopedMigrationName)
	require.NoError(t, err)
	guard.Reset()
	require.Error(t, b.VerifySchema(t.Context(), d), "table alone is not migration readiness")
	guard.AssertNoViolations(t)
	require.NoError(t, b.Migrate(t.Context(), d))
	_, err = d.ExecContext(t.Context(), "DROP TABLE backend_override_scoped_decisions")
	require.NoError(t, err)
	_, err = d.ExecContext(t.Context(), "CREATE TABLE backend_override_scoped_decisions (scope TEXT,kind TEXT,target TEXT,model TEXT,decision_revision BIGINT,disabled INTEGER,reason TEXT,PRIMARY KEY(scope,target,model))")
	require.NoError(t, err)
	guard.Reset()
	require.ErrorContains(t, b.VerifySchema(t.Context(), d), "invalid primary key")
	guard.AssertNoViolations(t)
}

func TestSchema_RejectsIncompatibleColumnTypes(t *testing.T) {
	d := sqliteDB(t, filepath.Join(t.TempDir(), "types.db"))
	require.NoError(t, b.Migrate(t.Context(), d))
	require.NoError(t, b.VerifySchema(t.Context(), d))
	_, err := d.ExecContext(t.Context(), "DROP TABLE backend_override_scopes")
	require.NoError(t, err)
	_, err = d.ExecContext(t.Context(), "CREATE TABLE backend_override_scopes (scope TEXT PRIMARY KEY,revision TEXT NOT NULL CHECK (revision>=0))")
	require.NoError(t, err)
	guard := testkit.NewRuntimeSQLGuard()
	d.AddQueryHook(guard)
	require.ErrorContains(t, b.VerifySchema(t.Context(), d), "invalid type")
	guard.AssertNoViolations(t)
}

func TestMutate_ReasonBoundsAndIdempotentEnable(t *testing.T) {
	d := sqliteDB(t, filepath.Join(t.TempDir(), "bounds.db"))
	require.NoError(t, b.Migrate(t.Context(), d))
	s := b.New(d)
	a := accept(t, s, claim(t, s, "bounds", "a"), "join", "x", "x")
	require.Len(t, a.Incarnations, 1)
	a = mutate(t, s, a, "x", false, "")
	a = mutate(t, s, a, "x", false, "")
	require.Empty(t, a.Disabled)
	reason := strings.Repeat("x", 256)
	a = mutate(t, s, a, "x", true, reason)
	require.Equal(t, map[string]string{"x": reason}, a.Disabled)
	for _, reason := range []string{strings.Repeat("x", 257), "control\n"} {
		result, err := s.Mutate(t.Context(), b.Mutation{Fence: a.Fence, Backend: "x", Incarnation: 1, Disabled: true, Reason: reason})
		require.ErrorIs(t, err, b.ErrInvalid)
		require.Equal(t, b.RolledBack, result.Outcome)
	}
	require.Equal(t, a, snapshot(t, s, a))
}
