package proxymemorystore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect"
)

// runInTx runs fn in one transaction on a connection this store owns for the whole
// transaction lifetime, including the commit boundary.
//
// database/sql's transaction handle cannot be relied on at every boundary this
// feature must survive:
//
//   - bun's RunInTx clears its deferred rollback *before* it enters Commit, so a
//     panic raised while committing leaves the transaction open;
//   - a panic raised after BEGIN acquired the transaction but before BeginTx
//     returned leaves no transaction handle to roll back at all, and the acquired
//     connection is never released;
//   - database/sql marks its transaction done *before* it calls the driver's
//     Commit, so a panic inside the driver makes the deferred Rollback return
//     ErrTxDone and leaves the connection unusable.
//
// Holding a dedicated *sql.Conn and issuing BEGIN and COMMIT through it keeps the
// connection that carries the transaction in this store's hands at every step, so
// a panic at any boundary can still be cleaned up on that connection: the
// statement that panicked never marked any handle done, so ROLLBACK is still
// available. A connection whose rollback cannot confirm cleanup is discarded
// so it can never reenter the pool in an unknown transaction state.
//
// A transaction that committed is never rolled back, and a body failure rolls back
// through the same connection so it stays reusable. Every cleanup step runs under
// its own boundary, so a panicking cleanup can never replace the outcome that
// triggered it. operation is static at each call site, so the classification never
// carries owner, project, A-leg or memory content.
func runInTx(ctx context.Context, db *bun.DB, opts *sql.TxOptions, operation string, fn func(context.Context, bun.Conn) error) (err error) {
	if db == nil {
		return errors.New("proxymemorystore: nil transaction database")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	// begun is true once BEGIN returned; committed is true once COMMIT returned.
	// Anything else means the caller must not reuse the connection without rolling
	// it back first.
	begun, committed := false, false
	defer func() {
		recovered := recover()
		switch {
		case committed:
			_ = safety.Call(safety.BoundaryWorker, operation+"_close", conn.Close)
		case begun:
			if rollbackErr := rollbackTransactionConn(ctx, operation, conn); rollbackErr != nil {
				discardTransactionConn(operation, conn)
			} else {
				_ = safety.Call(safety.BoundaryWorker, operation+"_close", conn.Close)
			}
		default:
			_ = safety.Call(safety.BoundaryWorker, operation+"_close", conn.Close)
		}
		if recovered != nil {
			err = safety.Capture(safety.BoundaryWorker, operation, recovered)
		}
	}()

	beginErr := safety.Call(safety.BoundaryWorker, operation+"_begin", func() error {
		_, execErr := conn.ExecContext(ctx, beginStatement(db.Dialect().Name(), opts))
		return execErr
	})
	if beginErr != nil {
		if isIsolatedPanicErr(beginErr) {
			// A panic raised around BEGIN may sit either side of the driver's own
			// BEGIN, so the connection is treated as possibly inside a transaction
			// and the cleanup rolls it back before returning it to the pool.
			begun = true
		}
		return beginErr
	}
	begun = true

	if bodyErr := safety.Call(safety.BoundaryWorker, operation+"_body", func() error {
		return fn(ctx, conn)
	}); bodyErr != nil {
		return bodyErr
	}
	if commitErr := safety.Call(safety.BoundaryWorker, operation+"_commit", func() error {
		_, execErr := conn.ExecContext(ctx, "COMMIT")
		return execErr
	}); commitErr != nil {
		return commitErr
	}
	committed = true
	return nil
}

// isIsolatedPanicErr reports whether err is one recovered panic classification.
func isIsolatedPanicErr(err error) bool {
	_, ok := errors.AsType[*safety.PanicError](err)
	return ok
}

func rollbackTransactionConn(ctx context.Context, operation string, conn bun.Conn) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	return safety.Call(safety.BoundaryWorker, operation+"_rollback", func() error {
		_, err := conn.ExecContext(cleanup, "ROLLBACK")
		return err
	})
}

// discardTransactionConn closes the physical connection behind conn so a
// connection in an unknown transaction state can never return to the pool. The
// discard runs under its own boundary and treats an already-discarded connection
// as the intended state.
func discardTransactionConn(operation string, conn bun.Conn) {
	_ = safety.Call(safety.BoundaryWorker, operation+"_discard", func() error {
		if err := conn.Raw(func(any) error { return driver.ErrBadConn }); err != nil {
			return nil
		}
		return conn.Close()
	})
}

// beginStatement renders the BEGIN statement of one dialect. SQLite's driver maps
// BEGIN to its configured lock mode and cannot express an isolation level or a
// read-only transaction as BEGIN modifiers, so it always receives plain BEGIN;
// PostgreSQL receives the requested isolation level and read-only marker.
func beginStatement(name dialect.Name, opts *sql.TxOptions) string {
	if name != dialect.PG || opts == nil {
		return "BEGIN"
	}
	var b strings.Builder
	b.WriteString("BEGIN")
	switch opts.Isolation {
	case sql.LevelReadUncommitted:
		b.WriteString(" ISOLATION LEVEL READ UNCOMMITTED")
	case sql.LevelReadCommitted:
		b.WriteString(" ISOLATION LEVEL READ COMMITTED")
	case sql.LevelRepeatableRead:
		b.WriteString(" ISOLATION LEVEL REPEATABLE READ")
	case sql.LevelSerializable:
		b.WriteString(" ISOLATION LEVEL SERIALIZABLE")
	}
	if opts.ReadOnly {
		b.WriteString(" READ ONLY")
	}
	return b.String()
}
