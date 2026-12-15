package acp

import "time"

// BoundedPoolConfig derives the [RuntimePoolConfig] shared by the ACP CLI
// subprocess connectors: at most 4 live runtimes with a 5s claim wait by
// default, so client-session churn cannot accumulate unbounded child
// processes. This mirrors the policy codebuddycliacp already applied
// locally. An operator may raise or lower the bound and the claim wait via
// [ConnectorConfig.MaxRuntimes] and [ConnectorConfig.ClaimWait];
// non-positive values select the defaults (there is no unbounded setting
// at this layer).
//
// StaleKillDelay derivation: [ConnectorConfig.StaleKillDisabled] wins and
// disables stale kills (zero in the raw [RuntimePoolConfig] contract);
// else an explicit positive StaleKillDelay wins; else IdleTimeout; else
// 5 minutes. At this Go layer a non-positive StaleKillDelay duration means
// unset — the service YAML layer translates an explicitly non-positive
// stale_kill_delay_seconds into StaleKillDisabled (see [PoolSettings]), so
// operator intent survives. A negative IdleTimeout is clamped to zero
// (idle reaping disabled), matching the [RuntimePoolConfig] contract that
// only defines zero as disabled.
func BoundedPoolConfig(cfg ConnectorConfig) RuntimePoolConfig {
	idleTimeout := cfg.IdleTimeout
	if idleTimeout < 0 {
		idleTimeout = 0
	}
	staleKillDelay := cfg.StaleKillDelay
	if cfg.StaleKillDisabled {
		staleKillDelay = 0
	} else if staleKillDelay <= 0 {
		staleKillDelay = idleTimeout
		if staleKillDelay <= 0 {
			staleKillDelay = 5 * time.Minute
		}
	}
	maxRuntimes := cfg.MaxRuntimes
	if maxRuntimes <= 0 {
		maxRuntimes = 4
	}
	claimWait := cfg.ClaimWait
	if claimWait <= 0 {
		claimWait = 5 * time.Second
	}
	return RuntimePoolConfig{
		IdleTimeout:    idleTimeout,
		StaleKillDelay: staleKillDelay,
		MaxRuntimes:    maxRuntimes,
		ClaimWait:      claimWait,
	}
}
