package config

import "fmt"

// LiveVisibilityConfig opts into advisory aggregation in a startup-fixed namespace.
type LiveVisibilityConfig struct {
	ClusterScope string `yaml:"cluster_scope"`
}

func (cfg *Config) LiveVisibilityScope() string {
	if cfg == nil || cfg.LiveVisibility == nil {
		return ""
	}
	return cfg.LiveVisibility.ClusterScope
}

// ValidateLiveVisibility checks the startup-only visibility namespace and storage requirement.
func (cfg *Config) ValidateLiveVisibility() error {
	scope := cfg.LiveVisibilityScope()
	if scope == "" {
		return nil
	}
	if !adminBlockScope.MatchString(scope) {
		return fmt.Errorf("live_visibility.cluster_scope: invalid namespace")
	}
	if EffectiveContinuityStore(cfg.Continuity) != ContinuityStorePostgres {
		return fmt.Errorf("live_visibility.cluster_scope: requires postgres continuity")
	}
	return nil
}
