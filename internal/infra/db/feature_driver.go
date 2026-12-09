package db

import (
	"context"
	"database/sql/driver"
	"errors"

	"github.com/aiproxer/aiproxer/internal/core/safety"
)

type featureDriverConnector struct {
	driver.Connector
	prepareQueries bool
}

func (c featureDriverConnector) Connect(ctx context.Context) (driver.Conn, error) {
	return featureDriverCall(nil, "feature_db_connect", func() (driver.Conn, error) {
		conn, err := c.Connector.Connect(ctx)
		if err != nil {
			return nil, err
		}
		return &featureDriverConn{Conn: conn, prepareQueries: c.prepareQueries}, nil
	})
}

// Keep driver panics below database/sql, where a returned error unwinds pool
// bookkeeping that a panic would bypass. A panic is not ErrBadConn: its
// operation may have taken effect, so discard is separate from retry.
type featureDriverConn struct {
	driver.Conn
	prepareQueries bool
	poison         error
}

func featureDriverCall[T any](c *featureDriverConn, op string, call func() (T, error)) (T, error) {
	if c != nil && c.poison != nil {
		var zero T
		return zero, c.poison
	}
	result, err := safety.CallValue(safety.BoundaryWorker, op, call)
	if c != nil {
		c.invalidateOnPanic(err)
	}
	return result, err
}

func (c *featureDriverConn) invalidateOnPanic(err error) {
	if _, ok := errors.AsType[*safety.PanicError](err); ok && c.poison == nil {
		c.poison = err
	}
}

func (c *featureDriverConn) cleanup(op string, call func() error) error {
	err := safety.Call(safety.BoundaryWorker, op, call)
	c.invalidateOnPanic(err)
	return err
}

func (c *featureDriverConn) IsValid() bool {
	valid, _ := featureDriverCall(c, "feature_db_validate", func() (bool, error) {
		v, ok := c.Conn.(driver.Validator)
		return !ok || v.IsValid(), nil
	})
	return valid
}

func (c *featureDriverConn) ResetSession(ctx context.Context) error {
	// Session reset runs before a new operation, so an invalid slot can be
	// replaced without replaying any statement.
	if r, ok := c.Conn.(driver.SessionResetter); ok {
		if err := c.cleanup("feature_db_reset_session", func() error { return r.ResetSession(ctx) }); c.poison == nil {
			return err
		}
	}
	if c.poison != nil {
		return driver.ErrBadConn
	}
	return nil
}

func (c *featureDriverConn) Close() error {
	return c.cleanup("feature_db_close", c.Conn.Close)
}

func (c *featureDriverConn) Ping(ctx context.Context) error {
	p, ok := c.Conn.(driver.Pinger)
	if !ok {
		return nil
	}
	_, err := featureDriverCall(c, "feature_db_ping", func() (struct{}, error) {
		return struct{}{}, p.Ping(ctx)
	})
	return err
}

func (c *featureDriverConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	// The SQLite driver gives a prepared single statement its own finalizer.
	// Let database/sql own it separately from Rows so a Rows.Close panic
	// cannot orphan the active statement behind sqlite3_close_v2.
	if c.prepareQueries {
		return nil, driver.ErrSkip
	}
	q, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	return c.query(func() (driver.Rows, error) { return q.QueryContext(ctx, query, args) })
}

func (c *featureDriverConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	e, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	if c.poison != nil && query == "ROLLBACK" && len(args) == 0 {
		// Only the explicit transaction owner's rollback may cross poison.
		// SQLite close_v2 can defer rollback while a statement still exists.
		// Keep the poison so cleanup never puts this connection back in use.
		return featureDriverCall(nil, "feature_db_rollback", func() (driver.Result, error) {
			return e.ExecContext(ctx, query, args)
		})
	}
	return featureDriverCall(c, "feature_db_exec", func() (driver.Result, error) {
		return e.ExecContext(ctx, query, args)
	})
}

func (c *featureDriverConn) query(call func() (driver.Rows, error)) (driver.Rows, error) {
	return featureDriverCall(c, "feature_db_query", func() (driver.Rows, error) {
		rows, err := call()
		if err != nil {
			return nil, err
		}
		// Columns has no error return. Read it before handing rows to sql so
		// a panic can be reported as a query error.
		handedOff := false
		defer func() {
			if !handedOff {
				_ = c.cleanup("feature_db_rows_close", rows.Close)
			}
		}()
		out := &featureDriverRows{Rows: rows, conn: c, columns: rows.Columns()}
		handedOff = true
		return out, nil
	})
}

type featureDriverRows struct {
	driver.Rows
	conn    *featureDriverConn
	columns []string
}

func (r *featureDriverRows) Columns() []string { return r.columns }

func (r *featureDriverRows) Next(dest []driver.Value) error {
	_, err := featureDriverCall(r.conn, "feature_db_rows_next", func() (struct{}, error) {
		return struct{}{}, r.Rows.Next(dest)
	})
	return err
}

func (r *featureDriverRows) Close() error {
	return r.conn.cleanup("feature_db_rows_close", r.Rows.Close)
}

func (c *featureDriverConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *featureDriverConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return featureDriverCall(c, "feature_db_begin", func() (driver.Tx, error) {
		beginner, ok := c.Conn.(driver.ConnBeginTx)
		if !ok {
			return nil, errors.ErrUnsupported
		}
		tx, err := beginner.BeginTx(ctx, opts)
		if err != nil {
			return nil, err
		}
		return featureDriverTx{Tx: tx, conn: c}, nil
	})
}

type featureDriverTx struct {
	driver.Tx
	conn *featureDriverConn
}

func (tx featureDriverTx) Commit() error   { return tx.finish("feature_db_commit", tx.Tx.Commit) }
func (tx featureDriverTx) Rollback() error { return tx.finish("feature_db_rollback", tx.Tx.Rollback) }

func (tx featureDriverTx) finish(op string, call func() error) error {
	if tx.conn.poison != nil {
		return tx.conn.poison
	}
	err := tx.conn.cleanup(op, call)
	if err != nil {
		tx.conn.poison = err
	}
	return err
}

func (c *featureDriverConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *featureDriverConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	return featureDriverCall(c, "feature_db_prepare", func() (driver.Stmt, error) {
		var stmt driver.Stmt
		var err error
		if p, ok := c.Conn.(driver.ConnPrepareContext); ok {
			stmt, err = p.PrepareContext(ctx, query)
		} else {
			stmt, err = c.Conn.Prepare(query)
		}
		if err != nil {
			return nil, err
		}
		return &featureDriverStmt{Stmt: stmt, conn: c, inputs: stmt.NumInput()}, nil
	})
}

type featureDriverStmt struct {
	driver.Stmt
	conn   *featureDriverConn
	inputs int
}

func (s *featureDriverStmt) NumInput() int { return s.inputs }

func (s *featureDriverStmt) Close() error {
	return s.conn.cleanup("feature_db_statement_close", s.Stmt.Close)
}

func (s *featureDriverStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.ExecContext(context.Background(), featureDriverArgs(args))
}

func (s *featureDriverStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.QueryContext(context.Background(), featureDriverArgs(args))
}

func (s *featureDriverStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	e, ok := s.Stmt.(driver.StmtExecContext)
	if !ok {
		return nil, errors.ErrUnsupported
	}
	return featureDriverCall(s.conn, "feature_db_statement_exec", func() (driver.Result, error) {
		return e.ExecContext(ctx, args)
	})
}

func (s *featureDriverStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	q, ok := s.Stmt.(driver.StmtQueryContext)
	if !ok {
		return nil, errors.ErrUnsupported
	}
	return s.conn.query(func() (driver.Rows, error) { return q.QueryContext(ctx, args) })
}

func featureDriverArgs(values []driver.Value) []driver.NamedValue {
	args := make([]driver.NamedValue, len(values))
	for i, value := range values {
		args[i] = driver.NamedValue{Ordinal: i + 1, Value: value}
	}
	return args
}
