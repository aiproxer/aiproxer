package config

import (
	"fmt"
	"regexp"
)

// AdminBlocksConfig opts into durable blocks in an explicit startup-fixed namespace.
// Nil Config.AdminBlocks preserves process-local behavior.
type AdminBlocksConfig struct {
	Scope string `yaml:"scope"`
}

var adminBlockScope = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

func validateAdminBlocks(cfg *Config) error {
	if cfg.AdminBlocks == nil {
		return nil
	}
	if !adminBlockScope.MatchString(cfg.AdminBlocks.Scope) {
		return fmt.Errorf("admin_blocks.scope: must contain 1–128 ASCII letters, digits, dots, underscores or hyphens")
	}
	switch EffectiveContinuityStore(cfg.Continuity) {
	case ContinuityStoreSQLite, ContinuityStorePostgres:
		return nil
	default:
		return fmt.Errorf("admin_blocks.scope: requires durable continuity (sqlite or postgres)")
	}
}
