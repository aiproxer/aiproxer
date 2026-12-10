package backendoverrides

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/aiproxer/aiproxer/internal/bunmigrate"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect"
	"github.com/uptrace/bun/migrate"
)

const BaselineMigrationName = "20261203000000"

var (
	migrations   = migrate.NewMigrations()
	registerOnce sync.Once
)

// Migrate is for a borrowed SQLite or direct/admin PostgreSQL handle, never a
// transaction-pooled runtime handle. Failed DDL is transactional and retryable.
func Migrate(ctx context.Context, db *bun.DB) error {
	registerOnce.Do(func() {
		migrations.MustRegister(baselineUp, func(context.Context, *bun.DB) error { return nil })
		registerScopedMigration()
	})
	return bunmigrate.Migrate(ctx, db, "bun_backend_overrides_migrations", migrations)
}

func baselineUp(ctx context.Context, db *bun.DB) error {
	return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for _, stmt := range []string{
			"CREATE TABLE IF NOT EXISTS backend_override_scopes (scope TEXT PRIMARY KEY,revision BIGINT NOT NULL CHECK (revision>=0))",
			"CREATE TABLE IF NOT EXISTS backend_override_decisions (scope TEXT NOT NULL,backend TEXT NOT NULL,decision_revision BIGINT NOT NULL CHECK (decision_revision>=0),disabled INTEGER NOT NULL CHECK (disabled IN (0,1)),reason TEXT NOT NULL,PRIMARY KEY(scope,backend))",
			"CREATE TABLE IF NOT EXISTS backend_override_instances (scope TEXT NOT NULL,instance TEXT NOT NULL,writer_epoch BIGINT NOT NULL CHECK (writer_epoch>0),accepted_inventory_revision BIGINT NOT NULL CHECK (accepted_inventory_revision>=0),accepted_operation_id TEXT NOT NULL,accepted_receipt TEXT NOT NULL,PRIMARY KEY(scope,instance))",
			"CREATE TABLE IF NOT EXISTS backend_override_memberships (scope TEXT NOT NULL,instance TEXT NOT NULL,backend TEXT NOT NULL,incarnation BIGINT NOT NULL CHECK (incarnation>0),present INTEGER NOT NULL CHECK (present IN (0,1)),floor_revision BIGINT NOT NULL CHECK (floor_revision>=0),PRIMARY KEY(scope,instance,backend))",
			"CREATE INDEX IF NOT EXISTS backend_override_membership_decision ON backend_override_memberships(scope,backend,present,floor_revision)",
		} {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}
		return nil
	})
}

// VerifySchema is read-only, suitable for transaction-pooled or verify-only
// startup. Readiness never repairs a missing schema on the runtime connection.
func VerifySchema(ctx context.Context, db *bun.DB) error {
	if ctx == nil || db == nil {
		return ErrInvalid
	}
	for _, probe := range []string{
		"SELECT scope,revision FROM backend_override_scopes WHERE 1=0",
		"SELECT scope,backend,decision_revision,disabled,reason FROM backend_override_decisions WHERE 1=0",
		"SELECT scope,kind,target,model,decision_revision,disabled,reason FROM backend_override_scoped_decisions WHERE 1=0",
		"SELECT scope,instance,writer_epoch,accepted_inventory_revision,accepted_operation_id,accepted_receipt FROM backend_override_instances WHERE 1=0",
		"SELECT scope,instance,backend,incarnation,present,floor_revision FROM backend_override_memberships WHERE 1=0",
	} {
		if _, err := db.ExecContext(ctx, probe); err != nil {
			return err
		}
	}
	for _, key := range []struct{ table, columns string }{
		{"backend_override_scopes", "scope"},
		{"backend_override_decisions", "scope,backend"},
		{"backend_override_scoped_decisions", "scope,kind,target,model"},
		{"backend_override_instances", "scope,instance"},
		{"backend_override_memberships", "scope,instance,backend"},
	} {
		var actual string
		query := "SELECT group_concat(name,',') FROM (SELECT name FROM pragma_table_info(?) WHERE pk>0 ORDER BY pk)"
		want := key.columns
		if db.Dialect().Name() == dialect.PG {
			query = "SELECT lower(pg_get_constraintdef(c.oid)) FROM pg_constraint c JOIN pg_class t ON t.oid=c.conrelid JOIN pg_namespace n ON n.oid=t.relnamespace WHERE n.nspname=current_schema() AND t.relname=? AND c.contype='p'"
			want = "primary key (" + strings.ReplaceAll(key.columns, ",", ", ") + ")"
		}
		if err := db.NewRaw(query, key.table).Scan(ctx, &actual); err != nil {
			return err
		}
		if actual != want {
			return errors.New("backendoverrides: invalid primary key for " + key.table)
		}
	}
	indexQuery := "SELECT sql FROM sqlite_master WHERE type='index' AND name=?"
	if db.Dialect().Name() == dialect.PG {
		indexQuery = "SELECT indexdef FROM pg_indexes WHERE schemaname=current_schema() AND indexname=?"
	}
	var index string
	if err := db.NewRaw(indexQuery, "backend_override_membership_decision").Scan(ctx, &index); err != nil {
		return err
	}
	if !strings.Contains(strings.ReplaceAll(strings.ToLower(index), " ", ""), "(scope,backend,present,floor_revision)") {
		return errors.New("backendoverrides: invalid membership decision index")
	}
	for _, col := range []struct{ table, column string }{
		{"backend_override_scopes", "revision"},
		{"backend_override_decisions", "decision_revision"},
		{"backend_override_scoped_decisions", "decision_revision"},
		{"backend_override_instances", "writer_epoch"},
		{"backend_override_instances", "accepted_inventory_revision"},
		{"backend_override_memberships", "incarnation"},
		{"backend_override_memberships", "floor_revision"},
	} {
		query := "SELECT count(*) FROM pragma_table_info(?) WHERE name=? AND upper(type)='BIGINT'"
		if db.Dialect().Name() == dialect.PG {
			query = "SELECT count(*) FROM information_schema.columns WHERE table_schema=current_schema() AND table_name=? AND column_name=? AND data_type='bigint'"
		}
		var count int
		if err := db.NewRaw(query, col.table, col.column).Scan(ctx, &count); err != nil {
			return err
		}
		if count != 1 {
			return errors.New("backendoverrides: invalid type for " + col.table + "." + col.column)
		}
	}
	for _, name := range []string{BaselineMigrationName, ScopedMigrationName} {
		var count int
		if err := db.NewRaw("SELECT count(*) FROM bun_backend_overrides_migrations WHERE name=?", name).Scan(ctx, &count); err != nil {
			return err
		}
		if count != 1 {
			return errors.New("backendoverrides: missing migration " + name)
		}
	}
	return nil
}
