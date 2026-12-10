package adminblocks

import (
	"context"
	"fmt"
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

// Migrate prepares SQLite or direct/admin PostgreSQL. Never call it on a pooled runtime handle.
func Migrate(ctx context.Context, db *bun.DB) error {
	registerOnce.Do(func() {
		migrations.MustRegister(baselineUp, func(context.Context, *bun.DB) error { return nil })
		registerQualifiedMigration()
	})
	return bunmigrate.Migrate(ctx, db, "bun_admin_blocks_migrations", migrations)
}

func baselineUp(ctx context.Context, db *bun.DB) error {
	if db.Dialect().Name() != dialect.SQLite && db.Dialect().Name() != dialect.PG {
		return fmt.Errorf("adminblocks: unsupported dialect")
	}
	return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for _, stmt := range []string{
			`CREATE TABLE IF NOT EXISTS admin_block_revisions (
    scope TEXT NOT NULL, kind TEXT NOT NULL, revision BIGINT NOT NULL,
    PRIMARY KEY (scope, kind))`,
			`CREATE TABLE IF NOT EXISTS admin_block_rules (
    scope TEXT NOT NULL, kind TEXT NOT NULL, rule_key TEXT NOT NULL,
    reason TEXT NOT NULL, expires_at BIGINT NOT NULL,
    PRIMARY KEY (scope, kind, rule_key))`,
		} {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}
		return nil
	})
}

// VerifySchema is read-only and fails closed on missing history, columns, column types or serialization keys.
func VerifySchema(ctx context.Context, db *bun.DB) error {
	if ctx == nil || db == nil {
		return fmt.Errorf("adminblocks: nil context or database")
	}
	if db.Dialect().Name() != dialect.SQLite && db.Dialect().Name() != dialect.PG {
		return fmt.Errorf("adminblocks: unsupported dialect")
	}
	for _, query := range []string{
		`SELECT scope,kind,revision FROM admin_block_revisions WHERE 1=0`,
		`SELECT scope,kind,rule_key,owner_tenant,owner_department,reason,expires_at FROM admin_block_rules WHERE 1=0`,
	} {
		if _, err := db.ExecContext(ctx, query); err != nil {
			return fmt.Errorf("adminblocks: schema: %w", err)
		}
	}
	for _, name := range []string{BaselineMigrationName, QualifiedMigrationName} {
		var count int
		if err := db.NewRaw(`SELECT count(*) FROM bun_admin_blocks_migrations WHERE name=?`, name).Scan(ctx, &count); err != nil {
			return fmt.Errorf("adminblocks: history: %w", err)
		}
		if count != 1 {
			return fmt.Errorf("adminblocks: missing migration %s", name)
		}
	}
	for _, col := range []struct{ table, column string }{
		{"admin_block_revisions", "revision"},
		{"admin_block_rules", "expires_at"},
	} {
		query := `SELECT count(*) FROM pragma_table_info(?) WHERE name=? AND upper(type)='BIGINT'`
		if db.Dialect().Name() == dialect.PG {
			query = `SELECT count(*) FROM information_schema.columns WHERE table_schema=current_schema() AND table_name=? AND column_name=? AND data_type='bigint'`
		}
		var count int
		if err := db.NewRaw(query, col.table, col.column).Scan(ctx, &count); err != nil {
			return fmt.Errorf("adminblocks: %s.%s type: %w", col.table, col.column, err)
		}
		if count != 1 {
			return fmt.Errorf("adminblocks: %s.%s type mismatch", col.table, col.column)
		}
	}
	return verifyQualifiedKeys(ctx, db)
}

func verifyQualifiedKeys(ctx context.Context, db *bun.DB) error {
	for _, table := range []struct{ name, key string }{
		{"admin_block_revisions", "scope,kind"},
		{"admin_block_rules", "scope,kind,rule_key,owner_tenant,owner_department"},
	} {
		query := `SELECT group_concat(name,',') FROM (SELECT name FROM pragma_table_info(?) WHERE pk>0 ORDER BY pk)`
		if db.Dialect().Name() == dialect.PG {
			query = `SELECT string_agg(k.column_name,',' ORDER BY k.ordinal_position)
    FROM information_schema.table_constraints c JOIN information_schema.key_column_usage k
    ON c.constraint_catalog=k.constraint_catalog AND c.constraint_schema=k.constraint_schema
    AND c.constraint_name=k.constraint_name AND c.table_name=k.table_name
    WHERE c.table_schema=current_schema() AND c.table_name=? AND c.constraint_type='PRIMARY KEY'`
		}
		var key string
		if err := db.NewRaw(query, table.name).Scan(ctx, &key); err != nil {
			return fmt.Errorf("adminblocks: %s primary key: %w", table.name, err)
		}
		if key != table.key {
			return fmt.Errorf("adminblocks: %s primary key mismatch", table.name)
		}
	}
	query := `SELECT count(*) FROM pragma_table_info('admin_block_rules') WHERE name IN ('owner_tenant','owner_department') AND "notnull"=1`
	if db.Dialect().Name() == dialect.PG {
		query = `SELECT count(*) FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='admin_block_rules' AND column_name IN ('owner_tenant','owner_department') AND is_nullable='NO'`
	}
	var count int
	if err := db.NewRaw(query).Scan(ctx, &count); err != nil {
		return fmt.Errorf("adminblocks: ownership columns: %w", err)
	}
	if count != 2 {
		return fmt.Errorf("adminblocks: missing nonnull ownership columns")
	}
	return nil
}
