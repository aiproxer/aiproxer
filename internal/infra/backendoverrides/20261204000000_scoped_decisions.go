package backendoverrides

import (
	"context"

	"github.com/uptrace/bun"
)

const ScopedMigrationName = "20261204000000"

func registerScopedMigration() {
	migrations.MustRegister(scopedUp, func(context.Context, *bun.DB) error { return nil })
}

func scopedUp(ctx context.Context, db *bun.DB) error {
	_, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS backend_override_scoped_decisions (
 scope TEXT NOT NULL,kind TEXT NOT NULL CHECK (kind IN ('model','factory')),target TEXT NOT NULL,
 model TEXT NOT NULL,decision_revision BIGINT NOT NULL CHECK (decision_revision>=0),
 disabled INTEGER NOT NULL CHECK (disabled IN (0,1)),reason TEXT NOT NULL,
 CHECK ((kind='model' AND model<>'') OR (kind='factory' AND model='')),
 PRIMARY KEY(scope,kind,target,model))`)
	return err
}
