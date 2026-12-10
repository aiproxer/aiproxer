package config

import (
	"fmt"
	"regexp"
)

// BackendOverridesConfig identifies the durable sharing scope and stable instance owner.
type BackendOverridesConfig struct {
	Scope      string `yaml:"scope"`
	InstanceID string `yaml:"instance_id"`
}

var backendOverrideIdentity = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

func validateBackendOverrides(cfg *Config) error {
	c := cfg.BackendOverrides
	if c == nil {
		return nil
	}
	if !backendOverrideIdentity.MatchString(c.Scope) {
		return fmt.Errorf("backend_overrides.scope: require 1–128 ASCII letters, digits, or ._-")
	}
	if !backendOverrideIdentity.MatchString(c.InstanceID) {
		return fmt.Errorf("backend_overrides.instance_id: require 1–128 ASCII letters, digits, or ._-")
	}
	if EffectiveContinuityStore(cfg.Continuity) == ContinuityStoreMemory {
		return fmt.Errorf("backend_overrides: requires durable continuity (sqlite or postgres)")
	}
	return nil
}
