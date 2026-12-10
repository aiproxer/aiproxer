package liveinventory

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/aiproxer/aiproxer/internal/bunmigrate"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect"
	"github.com/uptrace/bun/migrate"
)

const BaselineMigrationName = "20261204000000"

var (
	migrations   = migrate.NewMigrations()
	registerOnce sync.Once
)

// Migrate runs only on SQLite test setup or the existing direct/admin PostgreSQL path.
func Migrate(ctx context.Context, db *bun.DB) error {
	if ctx == nil || db == nil {
		return ErrInvalid
	}
	if db.Dialect().Name() != dialect.SQLite && db.Dialect().Name() != dialect.PG {
		return ErrInvalid
	}
	registerOnce.Do(func() { migrations.MustRegister(baselineUp, func(context.Context, *bun.DB) error { return nil }) })
	return bunmigrate.Migrate(ctx, db, "bun_live_inventory_migrations", migrations)
}

func baselineUp(ctx context.Context, db *bun.DB) error {
	blob, length := "BLOB", "length"
	if db.Dialect().Name() == dialect.PG {
		blob, length = "BYTEA", "octet_length"
	}
	_, err := db.ExecContext(ctx, fmt.Sprintf(`CREATE TABLE IF NOT EXISTS live_inventory_slots (
 scope VARCHAR(128) NOT NULL,
 slot INTEGER NOT NULL CHECK (slot BETWEEN 1 AND 64),
 incarnation VARCHAR(32) NOT NULL,
 revision BIGINT NOT NULL CHECK (revision > 0),
 format_version INTEGER NOT NULL CHECK (format_version > 0),
 heartbeat_ms BIGINT NOT NULL,
 expires_ms BIGINT NOT NULL,
 payload %s NOT NULL CHECK (%s(payload) <= 1048576),
 PRIMARY KEY (scope,slot), UNIQUE (scope,incarnation))`, blob, length))
	return err
}

// VerifySchema is readiness-only. An unknown migration generation fails closed.
func VerifySchema(ctx context.Context, db *bun.DB) error {
	if ctx == nil || db == nil {
		return ErrInvalid
	}
	if db.Dialect().Name() != dialect.SQLite && db.Dialect().Name() != dialect.PG {
		return ErrInvalid
	}
	var names []string
	if err := db.NewRaw("SELECT name FROM bun_live_inventory_migrations ORDER BY name LIMIT 2").Scan(ctx, &names); err != nil {
		return err
	}
	if len(names) != 1 || names[0] != BaselineMigrationName {
		return ErrUnavailable
	}
	if _, err := db.ExecContext(ctx, "SELECT scope,slot,incarnation,revision,format_version,heartbeat_ms,expires_ms,payload FROM live_inventory_slots WHERE 1=0"); err != nil {
		return err
	}
	query := `SELECT group_concat(name,',') FROM (SELECT name FROM pragma_table_info('live_inventory_slots') WHERE pk>0 ORDER BY pk)`
	checks := `SELECT lower(sql) FROM sqlite_master WHERE name='live_inventory_slots' AND type='table'`
	if db.Dialect().Name() == dialect.PG {
		query = `SELECT string_agg(k.column_name,',' ORDER BY k.ordinal_position)
 FROM information_schema.table_constraints c JOIN information_schema.key_column_usage k
 ON c.constraint_catalog=k.constraint_catalog AND c.constraint_schema=k.constraint_schema
 AND c.constraint_name=k.constraint_name AND c.table_name=k.table_name
 WHERE c.table_schema=current_schema() AND c.table_name='live_inventory_slots' AND c.constraint_type='PRIMARY KEY'`
		checks = `SELECT lower(string_agg(pg_get_constraintdef(c.oid),' '))
 FROM pg_constraint c JOIN pg_class t ON t.oid=c.conrelid JOIN pg_namespace n ON n.oid=t.relnamespace
 WHERE n.nspname=current_schema() AND t.relname='live_inventory_slots' AND c.contype IN ('c','u')`
	}
	var key, definitions string
	if err := db.NewRaw(query).Scan(ctx, &key); err != nil {
		return err
	}
	if key != "scope,slot" {
		return ErrUnavailable
	}
	if err := db.NewRaw(checks).Scan(ctx, &definitions); err != nil {
		return err
	}
	definitions = strings.NewReplacer(" ", "", "(", "", ")", "", "\n", "", "\t", "").Replace(definitions)
	for _, fragment := range []string{"revision>0", "format_version>0", "payload<=1048576", "uniquescope,incarnation"} {
		if !strings.Contains(definitions, fragment) {
			return ErrUnavailable
		}
	}
	boundedSlots := strings.Contains(definitions, "slotbetween1and64") || strings.Contains(definitions, "slot>=1") && strings.Contains(definitions, "slot<=64")
	if !boundedSlots {
		return ErrUnavailable
	}
	return nil
}
