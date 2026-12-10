package adminblocks

import (
	"context"
	"fmt"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect"
)

const QualifiedMigrationName = "20261204000000"

func registerQualifiedMigration() {
	migrations.MustRegister(qualifiedUp, func(context.Context, *bun.DB) error { return nil })
}

func qualifiedUp(ctx context.Context, db *bun.DB) error {
	query := `SELECT count(*) FROM pragma_table_info('admin_block_rules') WHERE name IN ('owner_tenant','owner_department')`
	switch db.Dialect().Name() {
	case dialect.SQLite:
	case dialect.PG:
		query = `SELECT count(*) FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='admin_block_rules' AND column_name IN ('owner_tenant','owner_department')`
	default:
		return fmt.Errorf("adminblocks: unsupported dialect")
	}
	var count int
	if err := db.NewRaw(query).Scan(ctx, &count); err != nil {
		return err
	}
	// The schema transaction can commit before Bun records successful history.
	if count != 0 {
		return verifyQualifiedKeys(ctx, db)
	}
	return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if db.Dialect().Name() == dialect.PG {
			if _, err := tx.ExecContext(ctx, `LOCK TABLE admin_block_rules IN ACCESS EXCLUSIVE MODE`); err != nil {
				return err
			}
		}
		for _, stmt := range []string{
			`CREATE TABLE admin_block_rules_qualified (
    scope TEXT NOT NULL, kind TEXT NOT NULL, rule_key TEXT NOT NULL,
    reason TEXT NOT NULL, expires_at BIGINT NOT NULL,
    owner_tenant TEXT NOT NULL DEFAULT '', owner_department TEXT NOT NULL DEFAULT '',
    CHECK (owner_department='' OR owner_tenant<>''),
    PRIMARY KEY (scope,kind,rule_key,owner_tenant,owner_department))`,
			`INSERT INTO admin_block_rules_qualified(scope,kind,rule_key,reason,expires_at)
    SELECT scope,kind,rule_key,reason,expires_at FROM admin_block_rules`,
			`DROP TABLE admin_block_rules`,
			`ALTER TABLE admin_block_rules_qualified RENAME TO admin_block_rules`,
		} {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}
		return nil
	})
}
